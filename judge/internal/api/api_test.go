package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/judge/internal/config"
	"github.com/runcodes-icmc/judge/internal/events"
)

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

type fakeRuntime struct{ err error }

func (f fakeRuntime) Ready(context.Context) error { return f.err }

func newServerWith(cfg *config.Config, db fakeDB, rt fakeRuntime) (*Server, *events.Hub, *int32) {
	hub := events.New(time.Minute)
	var woke int32
	srv := New(
		cfg,
		db, rt, hub,
		func() { atomic.AddInt32(&woke, 1) },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	return srv, hub, &woke
}

func newServer(db fakeDB, rt fakeRuntime, token string) (*Server, *events.Hub, *int32) {
	return newServerWith(&config.Config{AuthToken: token}, db, rt)
}

// newInsecureServer is for the tests that exercise endpoint behaviour rather than
// authentication: without a token the RPCs fail closed unless the insecure mode
// is explicitly enabled.
func newInsecureServer(db fakeDB, rt fakeRuntime) (*Server, *events.Hub, *int32) {
	return newServerWith(&config.Config{AllowInsecureAPI: true}, db, rt)
}

// startGRPC serves srv on a loopback listener and returns its address.
func startGRPC(t *testing.T, srv *Server) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	server := srv.GRPC()
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	return lis.Addr().String()
}

// dial returns a client for addr.
func dial(t *testing.T, addr string) judgev1.JudgeServiceClient {
	t.Helper()

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return judgev1.NewJudgeServiceClient(conn)
}

// withToken attaches the shared bearer token to an outgoing call.
func withToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func TestHealth(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "")
	rec := httptest.NewRecorder()
	srv.HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
}

func TestReadyHTTP(t *testing.T) {
	tests := []struct {
		name string
		db   error
		rt   error
		want int
	}{
		{"ok", nil, nil, http.StatusOK},
		{"database down", errors.New("db"), nil, http.StatusServiceUnavailable},
		{"podman down", nil, errors.New("podman"), http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := newServer(fakeDB{tc.db}, fakeRuntime{tc.rt}, "")
			rec := httptest.NewRecorder()
			srv.HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rec.Code != tc.want {
				t.Fatalf("code = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestReadyRPC(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "tok")
		client := dial(t, startGRPC(t, srv))

		resp, err := client.Ready(withToken(context.Background(), "tok"), &judgev1.ReadyRequest{})
		if err != nil {
			t.Fatalf("Ready returned error: %v", err)
		}
		if resp.GetStatus() != statusOK {
			t.Fatalf("status = %q, want %q", resp.GetStatus(), statusOK)
		}
	})

	t.Run("database down", func(t *testing.T) {
		srv, _, _ := newServer(fakeDB{errors.New("db")}, fakeRuntime{}, "tok")
		client := dial(t, startGRPC(t, srv))

		_, err := client.Ready(withToken(context.Background(), "tok"), &judgev1.ReadyRequest{})
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
		}
	})

	t.Run("podman down", func(t *testing.T) {
		srv, _, _ := newServer(fakeDB{}, fakeRuntime{errors.New("podman")}, "tok")
		client := dial(t, startGRPC(t, srv))

		_, err := client.Ready(withToken(context.Background(), "tok"), &judgev1.ReadyRequest{})
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
		}
	})
}

func TestAuth(t *testing.T) {
	srv, _, woke := newServer(fakeDB{}, fakeRuntime{}, "secret")
	client := dial(t, startGRPC(t, srv))

	if _, err := client.Wake(context.Background(), &judgev1.WakeRequest{CommitId: 1}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: code = %v, want Unauthenticated", status.Code(err))
	}

	if _, err := client.Wake(withToken(context.Background(), "wrong"), &judgev1.WakeRequest{CommitId: 1}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong token: code = %v, want Unauthenticated", status.Code(err))
	}

	resp, err := client.Wake(withToken(context.Background(), "secret"), &judgev1.WakeRequest{CommitId: 42})
	if err != nil {
		t.Fatalf("good token: %v", err)
	}
	if resp.GetCommitId() != 42 || !resp.GetAccepted() {
		t.Fatalf("unexpected wake response: %+v", resp)
	}
	if got := atomic.LoadInt32(woke); got != 1 {
		t.Fatalf("wake calls = %d, want 1", got)
	}
}

func TestWakeInvalidID(t *testing.T) {
	srv, _, _ := newInsecureServer(fakeDB{}, fakeRuntime{})
	client := dial(t, startGRPC(t, srv))

	_, err := client.Wake(context.Background(), &judgev1.WakeRequest{CommitId: 0})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
}

// TestAuthFailsClosedWithoutAToken pins the security property that an
// unconfigured judge refuses its API instead of serving it to anyone who can
// reach the port.
func TestAuthFailsClosedWithoutAToken(t *testing.T) {
	srv, _, woke := newServer(fakeDB{}, fakeRuntime{}, "")
	client := dial(t, startGRPC(t, srv))

	_, err := client.Wake(context.Background(), &judgev1.WakeRequest{CommitId: 1})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable when no token is configured", status.Code(err))
	}
	if got := atomic.LoadInt32(woke); got != 0 {
		t.Fatalf("wake calls = %d, want 0", got)
	}

	// The probes stay public so an orchestrator can still see the process.
	rec := httptest.NewRecorder()
	srv.HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz code = %d, want 200", rec.Code)
	}
}

// TestHealthServiceIsPublic pins that a gRPC health probe needs no credential.
func TestHealthServiceIsPublic(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "secret")
	addr := startGRPC(t, srv)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer conn.Close()

	resp, err := healthpb.NewHealthClient(conn).Check(
		context.Background(), &healthpb.HealthCheckRequest{},
	)
	if err != nil {
		t.Fatalf("health check: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("status = %v, want SERVING", resp.GetStatus())
	}
}

func TestEventsStream(t *testing.T) {
	srv, hub, _ := newServer(fakeDB{}, fakeRuntime{}, "tok")
	client := dial(t, startGRPC(t, srv))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := client.Events(withToken(ctx, "tok"), &judgev1.EventsRequest{
		CommitId: 9,
	})
	if err != nil {
		t.Fatalf("events: %v", err)
	}

	// The hub retains frames, so publishing here is safe regardless of the
	// exact subscribe timing; `finished` closes the stream.
	hub.Status(9, "compiling", time.Now())
	hub.Finished(9, "completed", 1, 100, "", "", time.Now(), time.Now())

	var types []string
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		types = append(types, event.GetType())
		if event.GetType() == events.NameStatus {
			if event.GetStatus().GetStatus() != "compiling" {
				t.Fatalf("status = %q", event.GetStatus().GetStatus())
			}
		}
	}

	if len(types) != 2 || types[0] != events.NameStatus || types[1] != events.NameFinished {
		t.Fatalf("event types = %v, want [status finished]", types)
	}
}

func TestEventsResumeFromSequence(t *testing.T) {
	srv, hub, _ := newServer(fakeDB{}, fakeRuntime{}, "tok")
	client := dial(t, startGRPC(t, srv))

	hub.Status(4, "compiling", time.Now())
	hub.Status(4, "running", time.Now())
	hub.Finished(4, "completed", 1, 100, "", "", time.Now(), time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := client.Events(withToken(ctx, "tok"), &judgev1.EventsRequest{
		CommitId: 4,
		FromSeq:  1,
	})
	if err != nil {
		t.Fatalf("events: %v", err)
	}

	var seqs []int64
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		seqs = append(seqs, event.GetSeq())
	}

	if len(seqs) != 2 || seqs[0] != 2 || seqs[1] != 3 {
		t.Fatalf("sequences = %v, want [2 3]", seqs)
	}
}

func TestEventsInvalidID(t *testing.T) {
	srv, _, _ := newInsecureServer(fakeDB{}, fakeRuntime{})
	client := dial(t, startGRPC(t, srv))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := client.Events(ctx, &judgev1.EventsRequest{CommitId: -1})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (%v)", status.Code(err), err)
	}
}

// TestServeListenerMuxesProtocols pins that the single judge address serves both
// the HTTP probes and the gRPC API.
func TestServeListenerMuxesProtocols(t *testing.T) {
	cfg := &config.Config{AuthToken: "tok"}
	srv, _, _ := newServerWith(cfg, fakeDB{}, fakeRuntime{})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := lis.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ServeListener(ctx, lis) }()

	// The HTTP probe.
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		cancel()
		t.Fatalf("health request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("health status = %d, want 200", resp.StatusCode)
	}

	// The gRPC API on the same port.
	client := dial(t, addr)
	if _, err := client.Ready(withToken(context.Background(), "tok"), &judgev1.ReadyRequest{}); err != nil {
		cancel()
		t.Fatalf("Ready over the mux: %v", err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeListener returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeListener did not return after cancellation")
	}
}

// eventsStreamError opens Events and returns the RPC error, whether it is
// reported when the stream is created or on the first receive.
func eventsStreamError(ctx context.Context, client judgev1.JudgeServiceClient) error {
	stream, err := client.Events(ctx, &judgev1.EventsRequest{CommitId: 1})
	if err == nil {
		_, err = stream.Recv()
	}

	return err
}

// TestEventsRequireToken pins the streaming half of the auth surface: streamAuth
// is a separate interceptor chain from the unary one, so an unary-only test
// would not catch it being dropped.
func TestEventsRequireToken(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "secret")
	client := dial(t, startGRPC(t, srv))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := eventsStreamError(ctx, client); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: code = %v, want Unauthenticated (%v)", status.Code(err), err)
	}

	wrong := withToken(ctx, "wrong")
	if err := eventsStreamError(wrong, client); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong token: code = %v, want Unauthenticated (%v)", status.Code(err), err)
	}
}

// TestEventsFailClosedWithoutAToken pins that the streaming endpoint follows the
// same fail-closed rule as the unary ones when the judge has no token.
func TestEventsFailClosedWithoutAToken(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "")
	client := dial(t, startGRPC(t, srv))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := eventsStreamError(ctx, client); status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable when no token is configured (%v)", status.Code(err), err)
	}
}

// fakeServerStream is a grpc.ServerStream whose only useful method is Context.
type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s fakeServerStream) Context() context.Context { return s.ctx }

// TestUnaryPanicIsRecovered pins that a panicking unary handler becomes an
// Internal status instead of terminating the process.
func TestUnaryPanicIsRecovered(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "tok")

	_, err := srv.recoverUnary(
		context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/test/Panic"},
		func(context.Context, any) (any, error) { panic("boom") },
	)
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal (%v)", status.Code(err), err)
	}
}

// TestStreamPanicIsRecovered pins the streaming equivalent: a panic in Events
// must not take down the judge and every other run it is serving.
func TestStreamPanicIsRecovered(t *testing.T) {
	srv, _, _ := newServer(fakeDB{}, fakeRuntime{}, "tok")

	err := srv.recoverStream(
		nil, fakeServerStream{ctx: context.Background()},
		&grpc.StreamServerInfo{FullMethod: "/test/Panic"},
		func(any, grpc.ServerStream) error { panic("boom") },
	)
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal (%v)", status.Code(err), err)
	}
}
