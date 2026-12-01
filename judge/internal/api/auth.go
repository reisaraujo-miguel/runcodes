package api

import (
	"context"
	"crypto/subtle"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// authorizationKey is the gRPC metadata key carrying the shared token. It is
	// the same "authorization: Bearer <token>" header the HTTP API used.
	authorizationKey = "authorization"
	bearerPrefix     = "bearer "

	// grpcHealthServicePrefix marks the standard health service, which stays
	// public so a gRPC probe can see the process without a credential.
	grpcHealthServicePrefix = "/grpc.health.v1.Health/"
)

// unaryAuth enforces the shared token on unary RPCs.
func (s *Server) unaryAuth(
	ctx context.Context, req any, info *grpc.UnaryServerInfo,
	handler grpc.UnaryHandler,
) (any, error) {
	if err := s.authorize(ctx, info.FullMethod); err != nil {
		return nil, err
	}

	return handler(ctx, req)
}

// streamAuth enforces the shared token on streaming RPCs.
func (s *Server) streamAuth(
	srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo,
	handler grpc.StreamHandler,
) error {
	if err := s.authorize(stream.Context(), info.FullMethod); err != nil {
		return err
	}

	return handler(srv, stream)
}

/*
authorize checks the shared bearer token in constant time.

The judge executes untrusted code and serves other people's submissions and
outputs, so a deployment with no token fails CLOSED: without JUDGE_AUTH_TOKEN
every JudgeService RPC is refused. Set JUDGE_ALLOW_INSECURE=true to opt out,
which is only appropriate for a local instance that is not reachable by anyone
else.
*/
func (s *Server) authorize(ctx context.Context, method string) error {
	// The health service is deliberately public, like the HTTP probes: it
	// reports process-level serving status and reveals nothing about submissions.
	if strings.HasPrefix(method, grpcHealthServicePrefix) {
		return nil
	}

	if s.cfg.AuthToken == "" {
		if s.cfg.AllowInsecureAPI {
			return nil
		}

		s.logger.ErrorContext(ctx,
			"refusing a request: JUDGE_AUTH_TOKEN is not set",
			"method", method,
		)
		return status.Error(codes.Unavailable,
			"judge is not configured: set JUDGE_AUTH_TOKEN (or JUDGE_ALLOW_INSECURE=true for a local instance)")
	}

	token := bearerToken(ctx)
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.AuthToken)) != 1 {
		return status.Error(codes.Unauthenticated, "unauthorized")
	}

	return nil
}

// bearerToken extracts the token from the "authorization" metadata, accepting
// the same "Bearer <token>" form as the HTTP API. An empty string means the
// caller supplied none, which fails the constant-time comparison.
func bearerToken(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}

	for _, value := range md.Get(authorizationKey) {
		if len(value) > len(bearerPrefix) &&
			strings.EqualFold(value[:len(bearerPrefix)], bearerPrefix) {
			return value[len(bearerPrefix):]
		}
	}

	return ""
}
