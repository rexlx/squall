package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rexlx/squall/internal"
	pb "github.com/rexlx/squall/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type clientStream struct {
	stream pb.ChatService_StreamServer
	out    chan *pb.ChatMessage
}

type GrpcServer struct {
	pb.UnimplementedChatServiceServer
	appServer *Server
	streams   map[string]map[string]*clientStream
	streamMu  sync.RWMutex
}

func NewGrpcServer(app *Server) *GrpcServer {
	return &GrpcServer{
		appServer: app,
		streams:   make(map[string]map[string]*clientStream),
	}
}

func (s *GrpcServer) Login(ctx context.Context, req *pb.LoginRequest) (*pb.LoginResponse, error) {
	// 1. Validate input
	if req.Email == "" {
		return nil, status.Error(codes.InvalidArgument, "email and password are required")
	}

	// 2. Attempt to fetch user from DB
	user, err := s.appServer.DB.GetUserByEmail(req.Email)
	if err != nil {
		// 3. If user is missing, check the global whitelist
		WhitelistMu.RLock()
		_, whitelisted := Whitelist[req.Email]
		WhitelistMu.RUnlock()

		if whitelisted {
			// Return a specific signal for the client to prompt for a password
			return nil, status.Error(codes.AlreadyExists, "WHITELIST_PENDING_PASSWORD")
		}

		return nil, status.Error(codes.Unauthenticated, "invalid credentials")
	}

	// 4. Verify password if user exists
	ok, err := user.PasswordMatches(req.Password)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal auth error")
	}
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "invalid credentials")
	}

	// 5. Generate session token
	token, err := GenerateJWT(user.ID, user.Role, user.Email, s.appServer.Key)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to generate token")
	}

	return &pb.LoginResponse{
		User: &pb.User{
			Id:        user.ID,
			Email:     user.Email,
			FirstName: user.Name,
			Rooms:     user.Rooms,
			History:   user.History,
		},
		Token: token,
	}, nil
}

func (s *GrpcServer) CreateUser(ctx context.Context, req *pb.CreateUserRequest) (*pb.CreateUserResponse, error) {
	caller, err := GetUserFromContext(ctx)
	if err != nil {
		return nil, err
	}

	if caller.Role != "admin" {
		return nil, status.Error(codes.PermissionDenied, "only admins can create users")
	}

	// If user already exists by email, update their info rather than failing the UNIQUE constraint
	existingUser, err := s.appServer.DB.GetUserByEmail(req.Email)
	var newID string
	if err == nil && existingUser.ID != "" {
		newID = existingUser.ID
	} else {
		randBytes := make([]byte, 16)
		rand.Read(randBytes)
		newID = hex.EncodeToString(randBytes)
	}

	newUser := User{
		ID:      newID,
		Email:   req.Email,
		Name:    req.FirstName,
		Role:    req.Role,
		Created: time.Now(),
		Updated: time.Now(),
	}

	if err := newUser.SetPassword(req.Password); err != nil {
		return nil, status.Error(codes.Internal, "failed to hash password")
	}

	if err := s.appServer.DB.StoreUser(newUser); err != nil {
		return nil, status.Error(codes.Internal, "failed to store user")
	}

	return &pb.CreateUserResponse{Success: true, UserId: newID}, nil
}

// cmd/server/grpc_impl.go updates

// cmd/server/grpc_impl.go

func (s *GrpcServer) UpdatePassword(ctx context.Context, req *pb.UpdatePasswordRequest) (*pb.UpdatePasswordResponse, error) {
	// 1. Check for Whitelist Redemption first (Unauthenticated Path)
	WhitelistMu.RLock()
	_, isWhitelisted := Whitelist[req.Email]
	WhitelistMu.RUnlock()

	if isWhitelisted {
		user, err := s.appServer.DB.GetUserByEmail(req.Email)

		// Redeem if user record is missing OR their password is currently empty
		if err != nil || user.Password == "" {
			if err != nil {
				// Initialize new user record if they don't exist in DB yet
				randBytes := make([]byte, 16)
				rand.Read(randBytes)
				user = User{
					ID:      hex.EncodeToString(randBytes),
					Email:   req.Email,
					Role:    "user",
					Created: time.Now(),
					Updated: time.Now(),
				}
			}

			// Set new password and save
			if err := user.SetPassword(req.NewPassword); err != nil {
				return nil, status.Error(codes.Internal, "failed to hash password")
			}
			if err := s.appServer.DB.StoreUser(user); err != nil {
				return nil, status.Error(codes.Internal, "failed to store whitelisted user")
			}

			// Remove from whitelist after successful activation
			WhitelistMu.Lock()
			delete(Whitelist, req.Email)
			WhitelistMu.Unlock()

			return &pb.UpdatePasswordResponse{
				Success: true,
				Message: "Account activated successfully. You may now log in.",
			}, nil
		}
	}

	// 2. Standard Password Update Logic (Authenticated Path)
	// If the user isn't whitelisted, they MUST have a valid token (provided by the interceptor)
	caller, err := GetUserFromContext(ctx)
	if err != nil {
		// This triggers if no token was provided AND the email wasn't whitelisted
		return nil, status.Error(codes.Unauthenticated, "authentication required for this operation")
	}

	// Security: Only allow self-updates or Admin overrides
	if caller.Email != req.Email && caller.Role != "admin" {
		return nil, status.Error(codes.PermissionDenied, "unauthorized password update")
	}

	user, err := s.appServer.DB.GetUserByEmail(req.Email)
	if err != nil {
		return nil, status.Error(codes.NotFound, "user not found")
	}

	// Verify old password (Admins skip this check)
	if caller.Role != "admin" {
		ok, _ := user.PasswordMatches(req.OldPassword)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "incorrect old password")
		}
	}

	if err := user.SetPassword(req.NewPassword); err != nil {
		return nil, status.Error(codes.Internal, "failed to hash password")
	}

	if err := s.appServer.DB.StoreUser(user); err != nil {
		return nil, status.Error(codes.Internal, "failed to update user")
	}

	return &pb.UpdatePasswordResponse{
		Success: true,
		Message: "Password updated successfully",
	}, nil
}

func (s *GrpcServer) UpdateUser(ctx context.Context, req *pb.UpdateUserRequest) (*pb.UpdateUserResponse, error) {
	// Get authenticated user from context
	caller, err := GetUserFromContext(ctx)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "authentication required")
	}

	// Security: Only allow self-updates or Admin overrides
	if caller.Email != req.User.Email && caller.Role != "admin" {
		return nil, status.Error(codes.PermissionDenied, "unauthorized user update")
	}

	// Fetch the user from database
	user, err := s.appServer.DB.GetUserByEmail(req.User.Email)
	if err != nil {
		return nil, status.Error(codes.NotFound, "user not found")
	}

	// Update the rooms and history fields
	user.Rooms = req.User.Rooms
	user.History = req.User.History
	user.Updated = time.Now()

	// Store updated user
	if err := s.appServer.DB.StoreUser(user); err != nil {
		return nil, status.Error(codes.Internal, "failed to update user")
	}

	return &pb.UpdateUserResponse{
		Success: true,
		Message: "User updated successfully",
	}, nil
}

func (s *GrpcServer) JoinRoom(ctx context.Context, req *pb.JoinRoomRequest) (*pb.RoomResponse, error) {
	roomName := req.RoomName
	room, err := s.appServer.DB.GetRoom(roomName)

	if err != nil {
		room = Room{ID: roomName, Name: roomName, MaxMessages: 1000}
		s.appServer.DB.StoreRoom(room)
	}

	// --- FIX: Persist History and Saved Rooms ---
	caller, err := GetUserFromContext(ctx)
	if err == nil {
		fmt.Println("no user in context:", err)
		dbUser, _ := s.appServer.DB.GetUserByEmail(caller.Email)

		// 1. Update Saved Rooms (Unique list)
		found := false
		for _, r := range dbUser.Rooms {
			if r == roomName {
				found = true
				break
			}
		}
		if !found {
			dbUser.Rooms = append(dbUser.Rooms, roomName)
		}

		// 2. Update History (Move current room to the front, limit to 10)
		newHistory := []string{roomName}
		for _, r := range dbUser.History {
			if r != roomName {
				newHistory = append(newHistory, r)
			}
		}
		if len(newHistory) > 10 {
			newHistory = newHistory[:10]
		}
		dbUser.History = newHistory

		// Persist changes to database
		s.appServer.DB.StoreUser(dbUser)
	}

	var history []*pb.ChatMessage
	for _, m := range room.Messages {
		history = append(history, ToProto(m))
	}

	return &pb.RoomResponse{
		RoomId:  room.ID,
		Name:    room.Name,
		Success: true,
		History: history,
	}, nil
}

func (s *GrpcServer) Stream(stream pb.ChatService_StreamServer) error {
	user, err := GetUserFromContext(stream.Context())
	if err != nil {
		return err
	}

	firstMsg, err := stream.Recv()
	if err != nil {
		return err
	}

	roomID := firstMsg.RoomId
	userID := user.ID

	client := s.registerStream(roomID, userID, stream)
	defer s.deregisterStream(roomID, userID)

	// Context to cancel the outbound writer when stream handler exits
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	// Dedicated outbound sender goroutine prevents slow client network writes
	// from blocking the server or other room participants.
	errChan := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-client.out:
				if !ok {
					return
				}
				if err := stream.Send(msg); err != nil {
					errChan <- err
					return
				}
			}
		}
	}()

	// Use GetMessageContent() accessor for the oneof field
	if firstMsg.GetMessageContent() != "" {
		s.processMessage(user, firstMsg)
	}

	for {
		select {
		case err := <-errChan:
			return err
		default:
		}

		msg, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		s.processMessage(user, msg)
	}
}

func (s *GrpcServer) processMessage(user User, msg *pb.ChatMessage) {
	msg.Timestamp = time.Now().Unix()
	s.Broadcast(msg)

	// Don't save binary chunks to the DB
	if msg.Type == pb.ChatMessage_FILE_CHUNK {
		return
	}

	var dbContent string
	switch msg.Type {
	case pb.ChatMessage_TEXT:
		dbContent = msg.GetMessageContent()
	case pb.ChatMessage_FILE_CONTROL:
		if meta := msg.GetFileMeta(); meta != nil {
			dbContent = fmt.Sprintf("FILE:%s|HASH:%s|ACTION:%s", meta.FileName, meta.FileHash, meta.Action)
		}
	}

	internalMsg := internal.Message{
		RoomID:        msg.RoomId,
		UserID:        user.ID,
		Email:         user.Email,
		Message:       dbContent,
		InitialVector: msg.Iv,
		HotSauce:      msg.HotSauce,
		Time:          fmt.Sprintf("%d", msg.Timestamp),
	}

	select {
	case s.appServer.Queue <- SaveRequest{RoomID: msg.RoomId, Message: internalMsg}:
	default:
		s.appServer.Logger.Println("DB Queue full, dropping persistence.")
	}
}

func (s *GrpcServer) Broadcast(msg *pb.ChatMessage) {
	s.streamMu.RLock()
	roomStreams, exists := s.streams[msg.RoomId]
	if !exists || len(roomStreams) == 0 {
		s.streamMu.RUnlock()
		return
	}

	activeClients := make([]*clientStream, 0, len(roomStreams))
	for _, cs := range roomStreams {
		activeClients = append(activeClients, cs)
	}
	s.streamMu.RUnlock()

	// Non-blocking fan-out: push to per-client buffer.
	// If a client's buffer is full (e.g. stalled TCP connection), drop the packet
	// for that client only instead of stalling everyone in the room.
	for _, cs := range activeClients {
		select {
		case cs.out <- msg:
		default:
			s.appServer.Logger.Printf("Dropping message for slow client in room %s", msg.RoomId)
		}
	}
}

func (s *GrpcServer) registerStream(roomID, userID string, stream pb.ChatService_StreamServer) *clientStream {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if _, ok := s.streams[roomID]; !ok {
		s.streams[roomID] = make(map[string]*clientStream)
	}
	// Buffer of 128 messages protects against brief network fluctuations
	cs := &clientStream{
		stream: stream,
		out:    make(chan *pb.ChatMessage, 128),
	}
	s.streams[roomID][userID] = cs
	return cs
}

func (s *GrpcServer) deregisterStream(roomID, userID string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if roomMap, ok := s.streams[roomID]; ok {
		if cs, exists := roomMap[userID]; exists {
			close(cs.out)
			delete(roomMap, userID)
		}
		if len(roomMap) == 0 {
			delete(s.streams, roomID)
		}
	}
}
