package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

func TestSamplerFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		sampler string
		arg     string
		want    string
	}{
		{name: "default", want: "ParentBased{root:AlwaysOn"},
		{name: "always off", sampler: "always_off", want: "AlwaysOff"},
		{name: "parent based ratio", sampler: "parentbased_traceidratio", arg: "0.25", want: "root:TraceIDRatioBased{0.25}"},
		{name: "ratio", sampler: "traceidratio", arg: "0.5", want: "TraceIDRatioBased{0.5}"},
		{name: "out of range ratio is clamped", sampler: "traceidratio", arg: "2", want: "TraceIDRatioBased{1}"},
		{name: "unknown falls back", sampler: "not-a-sampler", want: "ParentBased{root:AlwaysOn"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER", test.sampler)
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", test.arg)

			if got := samplerFromEnv().Description(); !strings.Contains(got, test.want) {
				t.Fatalf("sampler = %q, want it to contain %q", got, test.want)
			}
		})
	}
}

func TestExportEnabled(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	t.Setenv("OTEL_SDK_DISABLED", "")
	if exportEnabled() {
		t.Fatal("exportEnabled = true without an endpoint")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")
	if !exportEnabled() {
		t.Fatal("exportEnabled = false with an endpoint")
	}

	t.Setenv("OTEL_SDK_DISABLED", "true")
	if exportEnabled() {
		t.Fatal("exportEnabled = true with OTEL_SDK_DISABLED")
	}
}

func TestLogHandlerAddsTraceIdentity(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	var output bytes.Buffer
	logger := slog.New(NewLogHandler(DefaultServiceName,
		slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}),
	))

	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	ctx, span := provider.Tracer("test").Start(context.Background(), "request")
	defer span.End()

	logger.InfoContext(ctx, "hello")

	var entry map[string]any
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
		t.Fatalf("invalid JSON log: %v (%s)", err, output.String())
	}

	if got := entry["trace_id"]; got != span.SpanContext().TraceID().String() {
		t.Errorf("trace_id = %v, want %s", got, span.SpanContext().TraceID())
	}
	if got := entry["span_id"]; got != span.SpanContext().SpanID().String() {
		t.Errorf("span_id = %v, want %s", got, span.SpanContext().SpanID())
	}
}

func TestEnsureTraceContextGeneratesLocalIDs(t *testing.T) {
	ctx := EnsureTraceContext(context.Background())
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.IsValid() {
		t.Fatal("EnsureTraceContext did not provide a valid span context")
	}

	// An existing span context is authoritative and must not be replaced.
	again := trace.SpanContextFromContext(EnsureTraceContext(ctx))
	if again.TraceID() != spanContext.TraceID() || again.SpanID() != spanContext.SpanID() {
		t.Fatalf("existing span context was replaced: %v -> %v", spanContext, again)
	}
}

func TestUnaryTraceInterceptorEnsuresContext(t *testing.T) {
	interceptor := UnaryTraceInterceptor()

	_, err := interceptor(
		context.Background(), nil, &grpc.UnaryServerInfo{},
		func(ctx context.Context, _ any) (any, error) {
			if !trace.SpanContextFromContext(ctx).IsValid() {
				return nil, errors.New("handler context has no trace id")
			}
			return "ok", nil
		},
	)
	if err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
}

func TestStreamTraceInterceptorEnsuresContext(t *testing.T) {
	interceptor := StreamTraceInterceptor()

	err := interceptor(
		nil, streamWithContext{ctx: context.Background()}, &grpc.StreamServerInfo{},
		func(_ any, stream grpc.ServerStream) error {
			if !trace.SpanContextFromContext(stream.Context()).IsValid() {
				return errors.New("stream context has no trace id")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
}

// streamWithContext is a grpc.ServerStream whose only useful method is Context.
type streamWithContext struct {
	grpc.ServerStream
	ctx context.Context
}

func (s streamWithContext) Context() context.Context { return s.ctx }
