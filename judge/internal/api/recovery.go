package api

import (
	"context"
	"runtime/debug"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

/*
The standard gRPC server does not recover panics raised by a handler: an
unrecovered panic terminates the whole process, including every other run and
event stream it was serving. The HTTP router this service used to run installed
chi's Recoverer for exactly that reason, so the two interceptors below keep the
same property for the gRPC surface.

They are chained after the trace interceptor (which enriches the context), so
the logged panic carries the request trace id.
*/

// recoverUnary converts a panicking unary handler into an Internal status.
func (s *Server) recoverUnary(
	ctx context.Context, req any, info *grpc.UnaryServerInfo,
	handler grpc.UnaryHandler,
) (resp any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.ErrorContext(ctx, "panic in gRPC handler",
				"method", info.FullMethod,
				"panic", recovered,
				"stack", string(debug.Stack()),
			)

			resp = nil
			err = status.Error(codes.Internal, "internal server error")
		}
	}()

	return handler(ctx, req)
}

// recoverStream converts a panicking streaming handler into an Internal status.
func (s *Server) recoverStream(
	srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo,
	handler grpc.StreamHandler,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.ErrorContext(stream.Context(), "panic in gRPC stream handler",
				"method", info.FullMethod,
				"panic", recovered,
				"stack", string(debug.Stack()),
			)

			err = status.Error(codes.Internal, "internal server error")
		}
	}()

	return handler(srv, stream)
}
