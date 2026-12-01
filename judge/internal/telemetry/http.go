package telemetry

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Transport wraps an outgoing HTTP transport with client spans so trace context
// propagates to S3. A nil base means http.DefaultTransport.
//
// It wraps unconditionally: package-level HTTP clients are constructed before
// telemetry.Setup runs, and otelhttp is a cheap pass-through when no provider is
// installed.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return otelhttp.NewTransport(base)
}
