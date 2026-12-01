package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const statusOK = "ok"

// Readiness failures. They are stable, human-readable dependency names: the
// backend logs them, the HTTP probe body reports them and the gRPC status
// message carries them.
var (
	errDatabaseUnavailable = errors.New("database unavailable")
	errRuntimeUnavailable  = errors.New("podman unavailable")
)

// HealthHandler returns the HTTP liveness and readiness probes. They are public
// because orchestrators, the blackbox exporter and the Ansible deployment probe
// them; they expose no submission data. Everything else the judge serves is
// gRPC.
func (s *Server) HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)

	return mux
}

// handleHealth responds with a 200 OK if the server is running.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(statusOK))
}

// handleReady responds with a 200 OK if the server is ready to accept requests.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()

	if err := s.checkReadiness(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": statusOK})
}

// checkReadiness checks the two dependencies a submission needs. Both legs are
// deliberately cheap: PostgreSQL is a Ping, and Podman is the API handshake,
// not `podman info`. Readiness runs every few seconds and also gates every
// submission, so it must not exec conmon or the OCI runtime.
func (s *Server) checkReadiness(ctx context.Context) error {
	if err := s.store.Ping(ctx); err != nil {
		s.logger.WarnContext(ctx, "readiness: database unavailable", "error", err)
		return errDatabaseUnavailable
	}

	if err := s.runtime.Ready(ctx); err != nil {
		s.logger.WarnContext(ctx, "readiness: podman unavailable", "error", err)
		return errRuntimeUnavailable
	}

	return nil
}

// statusUnavailable maps a readiness failure to the RPC status the backend
// expects, keeping the dependency name in the message.
func statusUnavailable(err error) error {
	return status.Error(codes.Unavailable, err.Error())
}

// invalidCommitID is the status for a malformed commit id, mirroring the HTTP
// API's 400.
func invalidCommitID() error {
	return status.Error(codes.InvalidArgument, "invalid commit id")
}

// writeJSON writes a JSON response with the given status code and body.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
