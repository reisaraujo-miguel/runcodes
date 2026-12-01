package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

/*
EnsureTraceContext guarantees ctx has a span context so the log handler can
correlate every log line of one RPC.

otelgrpc normally creates a span before the handlers run. When tracing is
disabled (no collector) the span context is invalid, so a local-only id is
generated here: request correlation keeps working even though nothing is
exported. An existing span context is never replaced.
*/
func EnsureTraceContext(ctx context.Context) context.Context {
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}

	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: randomTraceID(),
		SpanID:  randomSpanID(),
	})

	return trace.ContextWithSpanContext(ctx, spanContext)
}

// UnaryTraceInterceptor applies EnsureTraceContext to unary RPCs.
func UnaryTraceInterceptor() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context, req any, _ *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		return handler(EnsureTraceContext(ctx), req)
	}
}

// StreamTraceInterceptor applies EnsureTraceContext to streaming RPCs.
func StreamTraceInterceptor() grpc.StreamServerInterceptor {
	return func(
		srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		return handler(srv, &traceContextStream{
			ServerStream: stream,
			ctx:          EnsureTraceContext(stream.Context()),
		})
	}
}

// traceContextStream overrides the context an intercepted stream handler sees.
type traceContextStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *traceContextStream) Context() context.Context { return s.ctx }

func randomTraceID() trace.TraceID {
	var id trace.TraceID
	if _, err := rand.Read(id[:]); err != nil {
		binary.BigEndian.PutUint64(id[:8], uint64(time.Now().UnixNano()))
		binary.BigEndian.PutUint64(id[8:], uint64(time.Now().UnixNano()>>1))
	}
	return id
}

func randomSpanID() trace.SpanID {
	var id trace.SpanID
	if _, err := rand.Read(id[:]); err != nil {
		binary.BigEndian.PutUint64(id[:], uint64(time.Now().UnixNano()))
	}
	return id
}
