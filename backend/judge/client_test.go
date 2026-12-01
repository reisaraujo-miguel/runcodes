package judge

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/runcodes/config"
)

// fakeJudge is a minimal JudgeService implementation for the client tests.
type fakeJudge struct {
	judgev1.UnimplementedJudgeServiceServer

	readyErr  error
	wakeErr   error
	events    func(*judgev1.EventsRequest, judgev1.JudgeService_EventsServer) error
	readyCall atomic.Int32
	wakeCall  atomic.Int32
	lastWake  atomic.Int64
}

func (f *fakeJudge) Ready(
	context.Context, *judgev1.ReadyRequest,
) (*judgev1.ReadyResponse, error) {
	f.readyCall.Add(1)

	if f.readyErr != nil {
		return nil, status.Error(codes.Unavailable, f.readyErr.Error())
	}

	return &judgev1.ReadyResponse{Status: "ok"}, nil
}

func (f *fakeJudge) Wake(
	_ context.Context, req *judgev1.WakeRequest,
) (*judgev1.WakeResponse, error) {
	f.wakeCall.Add(1)
	f.lastWake.Store(req.GetCommitId())

	if f.wakeErr != nil {
		return nil, status.Error(codes.Internal, f.wakeErr.Error())
	}

	return &judgev1.WakeResponse{CommitId: req.GetCommitId(), Accepted: true}, nil
}

func (f *fakeJudge) Events(
	req *judgev1.EventsRequest, stream judgev1.JudgeService_EventsServer,
) error {
	if f.events != nil {
		return f.events(req, stream)
	}

	return nil
}

// startJudge serves impl on a loopback listener and returns its address.
func startJudge(t *testing.T, impl judgev1.JudgeServiceServer, opts ...grpc.ServerOption) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	server := grpc.NewServer(opts...)
	judgev1.RegisterJudgeServiceServer(server, impl)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	return lis.Addr().String()
}

// useJudgeConfig points the client at a judge for the duration of a test.
func useJudgeConfig(t *testing.T, addr, token string) {
	t.Helper()

	// The connection is process-wide; a test must not reuse one from another
	// test's server.
	closeClient()

	previous := config.C
	config.C = &config.Config{
		Judge: config.JudgeConfig{Addr: addr, Token: token},
	}
	t.Cleanup(func() {
		closeClient()
		config.C = previous
	})
}

func TestReady(t *testing.T) {
	fake := &fakeJudge{}
	addr := startJudge(t, fake)
	useJudgeConfig(t, addr, "")

	if err := Ready(context.Background()); err != nil {
		t.Fatalf("Ready returned error: %v", err)
	}
	if got := fake.readyCall.Load(); got != 1 {
		t.Fatalf("ready calls = %d, want 1", got)
	}
}

func TestReadyErrors(t *testing.T) {
	t.Run("judge reports not ready", func(t *testing.T) {
		fake := &fakeJudge{readyErr: errors.New("podman unavailable")}
		addr := startJudge(t, fake)
		useJudgeConfig(t, addr, "")

		if err := Ready(context.Background()); err == nil {
			t.Fatal("expected an error for a failed readiness check")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		useJudgeConfig(t, "127.0.0.1:1", "")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if err := Ready(ctx); err == nil {
			t.Fatal("expected an error for an unreachable judge")
		}
	})
}

func TestWake(t *testing.T) {
	fake := &fakeJudge{}
	addr := startJudge(t, fake)
	useJudgeConfig(t, addr, "")

	if err := Wake(context.Background(), 42); err != nil {
		t.Fatalf("Wake returned error: %v", err)
	}
	if got := fake.wakeCall.Load(); got != 1 {
		t.Fatalf("wake calls = %d, want 1", got)
	}
	if got := fake.lastWake.Load(); got != 42 {
		t.Fatalf("woken commit = %d, want 42", got)
	}
}

func TestWakeErrors(t *testing.T) {
	fake := &fakeJudge{wakeErr: errors.New("boom")}
	addr := startJudge(t, fake)
	useJudgeConfig(t, addr, "")

	if err := Wake(context.Background(), 1); err == nil {
		t.Fatal("expected an error for a failed wake")
	}
}

func TestRequestAddsToken(t *testing.T) {
	tokens := make(chan string, 1)
	interceptor := func(
		ctx context.Context, req any, _ *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		values := md.Get("authorization")
		if len(values) == 0 {
			tokens <- ""
		} else {
			tokens <- values[0]
		}
		return handler(ctx, req)
	}

	fake := &fakeJudge{}
	addr := startJudge(t, fake, grpc.UnaryInterceptor(interceptor))
	useJudgeConfig(t, addr, "s3cret")

	if err := Ready(context.Background()); err != nil {
		t.Fatalf("Ready returned error: %v", err)
	}

	select {
	case authorization := <-tokens:
		if authorization != "Bearer s3cret" {
			t.Fatalf("expected bearer token, got %q", authorization)
		}
	case <-time.After(time.Second):
		t.Fatal("the server saw no request")
	}
}

func TestOpenEvents(t *testing.T) {
	t.Run("streams events", func(t *testing.T) {
		fake := &fakeJudge{events: func(
			req *judgev1.EventsRequest, stream judgev1.JudgeService_EventsServer,
		) error {
			if req.GetCommitId() != 7 || req.GetFromSeq() != 5 {
				return status.Error(codes.InvalidArgument, "unexpected request")
			}
			for _, event := range []*judgev1.Event{
				{Type: "status", CommitId: 7, Seq: 6, Payload: &judgev1.Event_Status{
					Status: &judgev1.StatusEvent{Status: "running"},
				}},
				{Type: "error", CommitId: 7, Seq: 7, Payload: &judgev1.Event_Error{
					Error: &judgev1.ErrorEvent{Message: "boom"},
				}},
			} {
				if err := stream.Send(event); err != nil {
					return err
				}
			}
			return nil
		}}
		addr := startJudge(t, fake)
		useJudgeConfig(t, addr, "")

		stream, err := openEvents(context.Background(), 7, 5)
		if err != nil {
			t.Fatalf("openEvents returned error: %v", err)
		}

		first, err := stream.Recv()
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		if first.GetType() != "status" || first.GetSeq() != 6 {
			t.Fatalf("unexpected event: %+v", first)
		}

		second, err := stream.Recv()
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		if second.GetType() != "error" || second.GetError().GetMessage() != "boom" {
			t.Fatalf("unexpected event: %+v", second)
		}

		if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
			t.Fatalf("final Recv = %v, want io.EOF", err)
		}
	})

	t.Run("propagates stream errors", func(t *testing.T) {
		fake := &fakeJudge{events: func(
			*judgev1.EventsRequest, judgev1.JudgeService_EventsServer,
		) error {
			return status.Error(codes.Unavailable, "judge restarting")
		}}
		addr := startJudge(t, fake)
		useJudgeConfig(t, addr, "")

		stream, err := openEvents(context.Background(), 7, 0)
		if err == nil {
			_, err = stream.Recv()
		}
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		useJudgeConfig(t, "127.0.0.1:1", "")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		stream, err := openEvents(ctx, 7, 0)
		if err == nil {
			_, err = stream.Recv()
		}
		if err == nil {
			t.Fatal("expected an error for an unreachable judge")
		}
	})
}

func TestCloseClientIsIdempotent(t *testing.T) {
	closeClient()
	closeClient()
}
