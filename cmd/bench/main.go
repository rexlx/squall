package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	pb "github.com/rexlx/squall/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// Config
var (
	host        = flag.String("host", "fairlady.nullferatu.com:8080", "Server address")
	adminEmail  = flag.String("admin", "rex@aol.com", "Admin email")
	adminPass   = flag.String("pass", "admin", "Admin password")
	duration    = flag.Duration("duration", 30*time.Second, "Test run duration (e.g. 30s, 1m, 2m). Set to 0 to run indefinitely until Ctrl+C")
	numUsers    = flag.Int("users", 50, "Concurrent users")
	numRooms    = flag.Int("rooms", 10, "Rooms per user")
	msgRate     = flag.Int("rate", 1000, "Interval (ms) between messages per user")
	createUsers = flag.Bool("create-users", false, "Create user accounts before starting benchmark (already done by add_bench_users.sh)")

	// Feature flags
	ensurePrune = flag.Bool("prune-heavy", false, "Overrides rates/users to GUARANTEE hitting prune limits")
)

// Stats Collection
type Stats struct {
	Sent       uint64
	Recv       uint64
	Errors     uint64
	SendLat    int64 // Microseconds (local stream.Send time)
	SendMaxLat int64 // Microseconds
	RttCount   uint64
	RttTotal   int64 // Microseconds (send -> broadcast echo round trip)
	RttMax     int64 // Microseconds

	// Cumulative overall metrics for final summary
	CumSent     uint64
	CumRecv     uint64
	CumErrors   uint64
	CumSendLat  int64
	CumSendMax  int64
	CumRttCount uint64
	CumRttTotal int64
	CumRttMax   int64
}

var globalStats Stats

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	if *ensurePrune {
		log.Println("!!! PRUNE HEAVY MODE ENABLED !!!")
		*numUsers = 50
		*msgRate = 100
		log.Printf("Adjusted configuration: %d Users @ %dms interval", *numUsers, *msgRate)
	}

	cert, err := tls.LoadX509KeyPair("data/client-cert.pem", "data/client-key.pem")
	if err != nil {
		log.Fatalf("Cert load failed: %v", err)
	}
	creds := credentials.NewTLS(&tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true,
	})

	if *createUsers {
		log.Println("Setting up bot accounts...")
		setupEnv(creds)
	}

	// Setup context cancelled by duration timer or SIGINT/SIGTERM
	ctx, cancel := context.WithCancel(context.Background())
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		select {
		case <-sigChan:
			log.Println("\nReceived interrupt signal, stopping benchmark...")
			cancel()
		case <-ctx.Done():
		}
	}()

	if *duration > 0 {
		log.Printf("Benchmark will run for %s (use -duration to change)", *duration)
		time.AfterFunc(*duration, func() {
			log.Printf("\nBenchmark duration (%s) completed.", *duration)
			cancel()
		})
	} else {
		log.Println("Benchmark running indefinitely (Ctrl+C to stop)...")
	}

	reporterDone := make(chan struct{})
	go runReporter(ctx, reporterDone)

	log.Printf("Launching %d bots...", *numUsers)
	var wg sync.WaitGroup
	wg.Add(*numUsers)

	testStartTime := time.Now()

	for i := 0; i < *numUsers; i++ {
		go func(id int) {
			defer wg.Done()
			runBot(ctx, id, creds)
		}(i)
		// Stagger bot starts so requests ramp up smoothly
		select {
		case <-ctx.Done():
			break
		case <-time.After(100 * time.Millisecond):
		}
	}

	<-ctx.Done()
	wg.Wait()
	<-reporterDone

	elapsed := time.Since(testStartTime)
	printSummary(elapsed)
}

func printSummary(elapsed time.Duration) {
	fmt.Println("\n=======================================================")
	fmt.Println("                 BENCHMARK SUMMARY                    ")
	fmt.Println("=======================================================")
	fmt.Printf("Duration:               %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("Concurrent Bots:        %d\n", *numUsers)
	fmt.Printf("Rooms per Bot:          %d\n", *numRooms)
	fmt.Printf("Message Interval:       %d ms\n", *msgRate)
	fmt.Println("-------------------------------------------------------")
	fmt.Printf("Total Messages Sent:    %d\n", globalStats.CumSent)
	fmt.Printf("Total Messages Recv:    %d\n", globalStats.CumRecv)
	fmt.Printf("Total Errors:           %d\n", globalStats.CumErrors)

	if elapsed.Seconds() > 0 {
		fmt.Printf("Throughput (Sent/sec):  %.2f msgs/sec\n", float64(globalStats.CumSent)/elapsed.Seconds())
		fmt.Printf("Throughput (Recv/sec):  %.2f msgs/sec\n", float64(globalStats.CumRecv)/elapsed.Seconds())
	}

	fmt.Println("-------------------------------------------------------")
	var avgSendMs float64
	if globalStats.CumSent > 0 {
		avgSendMs = float64(globalStats.CumSendLat) / float64(globalStats.CumSent) / 1000.0
	}
	sendMaxMs := float64(globalStats.CumSendMax) / 1000.0
	fmt.Printf("Local Send Latency:     Avg %.2f ms | Max %.2f ms\n", avgSendMs, sendMaxMs)

	var avgRttMs float64
	if globalStats.CumRttCount > 0 {
		avgRttMs = float64(globalStats.CumRttTotal) / float64(globalStats.CumRttCount) / 1000.0
	}
	rttMaxMs := float64(globalStats.CumRttMax) / 1000.0
	fmt.Printf("End-to-End Delivery RTT: Avg %.2f ms | Max %.2f ms (%d samples)\n", avgRttMs, rttMaxMs, globalStats.CumRttCount)
	fmt.Println("=======================================================")
}

func runReporter(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sent := atomic.SwapUint64(&globalStats.Sent, 0)
			recv := atomic.SwapUint64(&globalStats.Recv, 0)
			sendLat := atomic.SwapInt64(&globalStats.SendLat, 0)
			sendMax := atomic.SwapInt64(&globalStats.SendMaxLat, 0)
			rttCount := atomic.SwapUint64(&globalStats.RttCount, 0)
			rttTot := atomic.SwapInt64(&globalStats.RttTotal, 0)
			rttMax := atomic.SwapInt64(&globalStats.RttMax, 0)

			// Accumulate into cumulative stats
			atomic.AddUint64(&globalStats.CumSent, sent)
			atomic.AddUint64(&globalStats.CumRecv, recv)
			atomic.AddInt64(&globalStats.CumSendLat, sendLat)
			atomic.AddUint64(&globalStats.CumRttCount, rttCount)
			atomic.AddInt64(&globalStats.CumRttTotal, rttTot)

			for {
				curr := atomic.LoadInt64(&globalStats.CumSendMax)
				if sendMax <= curr || atomic.CompareAndSwapInt64(&globalStats.CumSendMax, curr, sendMax) {
					break
				}
			}
			for {
				curr := atomic.LoadInt64(&globalStats.CumRttMax)
				if rttMax <= curr || atomic.CompareAndSwapInt64(&globalStats.CumRttMax, curr, rttMax) {
					break
				}
			}

			var avgSendMs float64
			if sent > 0 {
				avgSendMs = float64(sendLat) / float64(sent) / 1000.0
			}
			sendMaxMs := float64(sendMax) / 1000.0

			var avgRttMs float64
			if rttCount > 0 {
				avgRttMs = float64(rttTot) / float64(rttCount) / 1000.0
			}
			rttMaxMs := float64(rttMax) / 1000.0

			log.Printf("STATS [1s]: Sent: %d | Recv: %d | Send: Avg %.2fms/Max %.2fms | RTT (Echo): %d samples, Avg %.2fms/Max %.2fms",
				sent, recv, avgSendMs, sendMaxMs, rttCount, avgRttMs, rttMaxMs)
		}
	}
}

func setupEnv(creds credentials.TransportCredentials) string {
	conn, err := grpc.Dial(*host, grpc.WithTransportCredentials(creds))
	if err != nil {
		log.Fatalf("Failed to dial: %v", err)
	}
	defer conn.Close()
	client := pb.NewChatServiceClient(conn)

	resp, err := client.Login(context.Background(), &pb.LoginRequest{
		Email: *adminEmail, Password: *adminPass,
	})
	if err != nil {
		log.Fatalf("Admin login failed: %v", err)
	}

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", resp.Token))
	for i := 0; i < *numUsers; i++ {
		// Ignore errors here in case users already exist
		_, _ = client.CreateUser(ctx, &pb.CreateUserRequest{
			Email:     fmt.Sprintf("bench_%d@test.com", i),
			Password:  "password",
			FirstName: fmt.Sprintf("Bot-%d", i),
			Role:      "user",
		})
	}
	return resp.Token
}

func runBot(ctx context.Context, id int, creds credentials.TransportCredentials) {
	conn, err := grpc.Dial(*host, grpc.WithTransportCredentials(creds))
	if err != nil {
		log.Printf("Bot %d dial failed: %v", id, err)
		return
	}
	defer conn.Close()
	client := pb.NewChatServiceClient(conn)

	email := fmt.Sprintf("bench_%d@test.com", id)

	// Attempt login with retries to handle rate limits during mass bot launch
	var lResp *pb.LoginResponse
	for attempt := 0; attempt < 15; attempt++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		lCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		lResp, err = client.Login(lCtx, &pb.LoginRequest{Email: email, Password: "password"})
		cancel()
		if err == nil && lResp != nil && !lResp.Error && lResp.User != nil {
			break
		}
		// Backoff with jitter
		time.Sleep(time.Duration(200*(attempt+1)+rand.Intn(150)) * time.Millisecond)
	}

	if err != nil || lResp == nil || lResp.User == nil {
		log.Printf("Bot %d login failed (%s): %v", id, email, err)
		atomic.AddUint64(&globalStats.CumErrors, 1)
		return
	}

	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", lResp.Token))

	for r := 0; r < *numRooms; r++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		roomName := fmt.Sprintf("stress_room_%d", r)

		for jAttempt := 0; jAttempt < 10; jAttempt++ {
			jCtx, jCancel := context.WithTimeout(authCtx, 5*time.Second)
			_, jErr := client.JoinRoom(jCtx, &pb.JoinRoomRequest{Email: email, RoomName: roomName})
			jCancel()
			if jErr == nil {
				break
			}
			time.Sleep(time.Duration(150*(jAttempt+1)+rand.Intn(100)) * time.Millisecond)
		}

		go startStream(authCtx, client, lResp.User.Id, roomName)
		time.Sleep(20 * time.Millisecond)
	}
	<-ctx.Done()
}

func startStream(ctx context.Context, client pb.ChatServiceClient, userID, roomID string) {
	var stream pb.ChatService_StreamClient
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		select {
		case <-ctx.Done():
			return
		default:
		}
		stream, err = client.Stream(ctx)
		if err == nil {
			break
		}
		time.Sleep(time.Duration(150*(attempt+1)+rand.Intn(100)) * time.Millisecond)
	}
	if err != nil || stream == nil {
		atomic.AddUint64(&globalStats.CumErrors, 1)
		return
	}

	// Handshake: Send empty message with RoomID/UserID to register stream
	_ = stream.Send(&pb.ChatMessage{UserId: userID, RoomId: roomID})

	go func() {
		for {
			incoming, err := stream.Recv()
			if err != nil {
				return
			}
			atomic.AddUint64(&globalStats.Recv, 1)

			// If this is our own message echo, calculate full round-trip delivery time
			if incoming.UserId == userID && incoming.HotSauce != "" {
				var sentNano int64
				if _, err := fmt.Sscanf(incoming.HotSauce, "%d", &sentNano); err == nil && sentNano > 0 {
					rttUs := (time.Now().UnixNano() - sentNano) / 1000
					if rttUs >= 0 {
						atomic.AddUint64(&globalStats.RttCount, 1)
						atomic.AddInt64(&globalStats.RttTotal, rttUs)

						for {
							currMax := atomic.LoadInt64(&globalStats.RttMax)
							if rttUs <= currMax {
								break
							}
							if atomic.CompareAndSwapInt64(&globalStats.RttMax, currMax, rttUs) {
								break
							}
						}
					}
				}
			}
		}
	}()

	ticker := time.NewTicker(time.Duration(*msgRate) * time.Millisecond)
	defer ticker.Stop()
	time.Sleep(time.Duration(rand.Intn(1000)) * time.Millisecond)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			nowNano := time.Now().UnixNano()
			msg := &pb.ChatMessage{
				UserId: userID,
				RoomId: roomID,
				Type:   pb.ChatMessage_TEXT,
				Payload: &pb.ChatMessage_MessageContent{
					MessageContent: "cGluZw==", // "ping"
				},
				Timestamp: time.Now().Unix(),
				HotSauce:  fmt.Sprintf("%d", nowNano), // carry sender timestamp for RTT check
			}

			start := time.Now()
			err := stream.Send(msg)
			dur := time.Since(start).Microseconds()

			if err == nil {
				atomic.AddUint64(&globalStats.Sent, 1)
				atomic.AddInt64(&globalStats.SendLat, dur)

				for {
					currMax := atomic.LoadInt64(&globalStats.SendMaxLat)
					if dur <= currMax {
						break
					}
					if atomic.CompareAndSwapInt64(&globalStats.SendMaxLat, currMax, dur) {
						break
					}
				}
			} else {
				atomic.AddUint64(&globalStats.Errors, 1)
				atomic.AddUint64(&globalStats.CumErrors, 1)
				return
			}
		}
	}
}
