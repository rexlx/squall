package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"time"

	pb "github.com/rexlx/squall/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

func main() {
	// CLI Flags
	adminEmail := flag.String("admin", "", "Existing Admin email")
	adminPass := flag.String("pass", "", "Existing Admin password")
	newEmail := flag.String("new-email", "", "New user email (or prefix for batch)")
	newPass := flag.String("new-pass", "", "New user password")
	newName := flag.String("new-name", "", "New user name")
	newRole := flag.String("new-role", "user", "New user role (user|admin)")
	host := flag.String("host", "localhost:8080", "Server host:port")
	batchCount := flag.Int("count", 0, "If > 0, creates <count> bench bots: bench_0@test.com ... bench_<count-1>@test.com")

	flag.Parse()

	if *adminEmail == "" || *adminPass == "" || (*newEmail == "" && *batchCount <= 0) || *newPass == "" {
		log.Fatal("Usage: go run cmd/admin-cli/cli.go -admin <email> -pass <pass> -new-email <target> -new-pass <pass> [-count N]")
	}

	// 1. Load Client Certificates (mTLS)
	// We must present a certificate to the server, or it will reject the connection.
	cert, err := tls.LoadX509KeyPair("data/client-cert.pem", "data/client-key.pem")
	if err != nil {
		log.Fatalf("Failed to load client certs: %v", err)
	}

	// 2. Configure TLS
	tlsConfig := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // Still needed for self-signed server certs
	}
	creds := credentials.NewTLS(tlsConfig)

	// 3. Connect to Server
	conn, err := grpc.Dial(*host, grpc.WithTransportCredentials(creds))
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer conn.Close()

	client := pb.NewChatServiceClient(conn)

	// 4. Login as Admin once
	fmt.Printf("Logging in as %s...\n", *adminEmail)
	loginCtx, loginCancel := context.WithTimeout(context.Background(), 10*time.Second)
	loginResp, err := client.Login(loginCtx, &pb.LoginRequest{
		Email:    *adminEmail,
		Password: *adminPass,
	})
	loginCancel()
	if err != nil {
		log.Fatalf("Login RPC failed: %v", err)
	}
	if loginResp.Error {
		log.Fatalf("Login refused: %s", loginResp.Message)
	}

	fmt.Println("Login successful.")

	// 5. Create User(s)
	authCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", loginResp.Token))

	if *batchCount > 0 {
		fmt.Printf("Creating %d users in batch mode...\n", *batchCount)
		for i := 0; i < *batchCount; i++ {
			email := fmt.Sprintf("bench_%d@test.com", i)
			name := fmt.Sprintf("Bot-%d", i)

			ctx, cancel := context.WithTimeout(authCtx, 5*time.Second)
			createResp, err := client.CreateUser(ctx, &pb.CreateUserRequest{
				Email:     email,
				Password:  *newPass,
				FirstName: name,
				Role:      *newRole,
			})
			cancel()

			if err != nil {
				fmt.Printf("[%d/%d] FAILED '%s': %v\n", i+1, *batchCount, email, err)
			} else if createResp.Success {
				fmt.Printf("[%d/%d] SUCCESS: '%s' (ID: %s)\n", i+1, *batchCount, email, createResp.UserId)
			} else {
				fmt.Printf("[%d/%d] REFUSED: %s\n", i+1, *batchCount, createResp.Message)
			}

			// Pace requests (4 requests/sec) to stay comfortably within rate limiter (5 req/sec burst 10)
			time.Sleep(250 * time.Millisecond)
		}
		return
	}

	// Single user mode
	singleCtx, singleCancel := context.WithTimeout(authCtx, 5*time.Second)
	defer singleCancel()
	createResp, err := client.CreateUser(singleCtx, &pb.CreateUserRequest{
		Email:     *newEmail,
		Password:  *newPass,
		FirstName: *newName,
		Role:      *newRole,
	})
	if err != nil {
		log.Fatalf("CreateUser RPC failed: %v", err)
	}

	if createResp.Success {
		fmt.Printf("SUCCESS: User '%s' created (ID: %s)\n", *newEmail, createResp.UserId)
	} else {
		fmt.Printf("FAILED: Server returned error: %s\n", createResp.Message)
	}
}
