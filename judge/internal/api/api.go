// Package api exposes the judge's service-to-service surface: the gRPC
// JudgeService the backend consumes, plus the HTTP liveness and readiness
// probes used by orchestrators and the blackbox exporter. Only the probes are
// HTTP; every backend request is gRPC.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"

	"github.com/soheilhy/cmux"

	judgev1 "github.com/runcodes-icmc/runcodes/proto/judge/v1"

	"github.com/runcodes-icmc/judge/internal/config"
	"github.com/runcodes-icmc/judge/internal/events"
	"github.com/runcodes-icmc/judge/internal/telemetry"
)

const (
	// readyTimeout bounds one readiness check, whether it comes from the backend
	// over gRPC or from an orchestrator over HTTP.
	readyTimeout = 3 * time.Second

	// shutdownTimeout bounds graceful shutdown. A backend stream can stay open
	// for the life of a run, so the process cannot wait for every client.
	shutdownTimeout = 20 * time.Second
)

// DBHealth reports whether Postgres is reachable.
type DBHealth interface {
	Ping(ctx context.Context) error
}

// RuntimeHealth reports whether the container runtime is reachable.
type RuntimeHealth interface {
	Ready(ctx context.Context) error
}

// Server wires the gRPC service and the HTTP health probes.
type Server struct {
	judgev1.UnimplementedJudgeServiceServer

	cfg     *config.Config
	store   DBHealth
	runtime RuntimeHealth
	hub     *events.Hub
	wake    func()
	logger  *slog.Logger
	health  *health.Server
}

// New builds a Server.
func New(
	cfg *config.Config,
	st DBHealth,
	runtime RuntimeHealth,
	hub *events.Hub,
	wake func(),
	logger *slog.Logger,
) *Server {
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)

	return &Server{
		cfg:     cfg,
		store:   st,
		runtime: runtime,
		hub:     hub,
		wake:    wake,
		logger:  logger,
		health:  healthServer,
	}
}

// GRPC builds the gRPC server. The standard health service is public, like the
// HTTP probes; every JudgeService RPC requires the shared bearer token.
func (s *Server) GRPC() *grpc.Server {
	server := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		// Recovery sits inside the trace interceptor (so a panic is logged with
		// the request trace id) and outside auth/handlers, so one panicking RPC
		// cannot take the judge and every other in-flight run down with it.
		grpc.ChainUnaryInterceptor(
			telemetry.UnaryTraceInterceptor(),
			s.recoverUnary,
			s.unaryAuth,
		),
		grpc.ChainStreamInterceptor(
			telemetry.StreamTraceInterceptor(),
			s.recoverStream,
			s.streamAuth,
		),
		grpc.MaxRecvMsgSize(judgev1.MaxMessageBytes),
		grpc.MaxSendMsgSize(judgev1.MaxMessageBytes),
		// Backend streams are long-lived and mostly idle between events; HTTP/2
		// keepalive detects a peer that vanished without closing the stream.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    2 * time.Minute,
			Timeout: 20 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)

	judgev1.RegisterJudgeServiceServer(server, s)
	healthpb.RegisterHealthServer(server, s.health)

	return server
}

// Serve listens on the configured address and serves the gRPC service and the
// HTTP health probes until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	lis, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.cfg.Addr, err)
	}

	return s.ServeListener(ctx, lis)
}

/*
ServeListener serves on an existing listener until ctx is cancelled. Both
protocols share one port: cmux routes HTTP/2 gRPC requests to the gRPC server
and HTTP/1.1 probes to the health handler, so the judge keeps a single
address in every deployment.
*/
func (s *Server) ServeListener(ctx context.Context, lis net.Listener) error {
	mux := cmux.New(lis)
	// Protocol sniffing reads before any HTTP/gRPC deadline applies, so bound
	// it the way http.Server.ReadHeaderTimeout used to: a client that sends
	// nothing must not hold a goroutine and a file descriptor forever.
	mux.SetReadTimeout(10 * time.Second)
	grpcLis := mux.MatchWithWriters(
		cmux.HTTP2MatchHeaderFieldSendSettings("content-type", "application/grpc"),
	)
	httpLis := mux.Match(cmux.HTTP1Fast())

	grpcServer := s.GRPC()
	healthServer := &http.Server{
		Handler:           s.HealthHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	serverErr := make(chan error, 3)
	go func() {
		if err := grpcServer.Serve(grpcLis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			serverErr <- fmt.Errorf("gRPC server: %w", err)
		}
	}()
	go func() {
		if err := healthServer.Serve(httpLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("health server: %w", err)
		}
	}()
	go func() {
		if err := mux.Serve(); err != nil && !errors.Is(err, net.ErrClosed) {
			serverErr <- fmt.Errorf("protocol mux: %w", err)
		}
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		s.logger.Info("shutdown requested")
	case serveErr = <-serverErr:
		s.logger.Error("judge server failed", "error", serveErr)
	}

	// Stop reporting healthy while the remaining streams and probes drain.
	s.health.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// GracefulStop waits for in-flight streams; bound that wait, then force it.
	grpcDone := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(grpcDone)
	}()
	select {
	case <-grpcDone:
	case <-shutdownCtx.Done():
		s.logger.Warn("gRPC shutdown deadline reached; forcing it")
		grpcServer.Stop()
		<-grpcDone
	}

	if err := healthServer.Shutdown(shutdownCtx); err != nil {
		s.logger.Warn("health shutdown error", "error", err)
	}
	mux.Close()

	return serveErr
}

// Ready reports whether the judge can run a submission. The backend calls it
// before registering one; a dependency failure is an Unavailable status.
func (s *Server) Ready(
	ctx context.Context, _ *judgev1.ReadyRequest,
) (*judgev1.ReadyResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	if err := s.checkReadiness(ctx); err != nil {
		return nil, statusUnavailable(err)
	}

	return &judgev1.ReadyResponse{Status: statusOK}, nil
}

// Wake is called by the backend to wake up the judge to process a new commit.
func (s *Server) Wake(
	_ context.Context, req *judgev1.WakeRequest,
) (*judgev1.WakeResponse, error) {
	if req.GetCommitId() <= 0 {
		return nil, invalidCommitID()
	}

	s.wake()

	return &judgev1.WakeResponse{
		CommitId: req.GetCommitId(),
		Accepted: true,
	}, nil
}

// Events streams the replayable event log of one commit. The backlog after
// `from_seq` is sent before the live frames, so a reconnecting backend neither
// loses nor duplicates an event. The stream ends after the terminal `finished`
// event, or when the topic closes.
func (s *Server) Events(
	req *judgev1.EventsRequest, stream judgev1.JudgeService_EventsServer,
) error {
	if req.GetCommitId() <= 0 {
		return invalidCommitID()
	}

	sub := s.hub.Subscribe(req.GetCommitId(), req.GetFromSeq())
	defer sub.Cancel()

	for _, frame := range sub.Backlog {
		if err := stream.Send(frame.Event); err != nil {
			return err
		}
	}

	if sub.Done {
		return nil
	}

	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case frame, ok := <-sub.Ch:
			if !ok {
				return nil
			}
			if err := stream.Send(frame.Event); err != nil {
				return err
			}
		}
	}
}
