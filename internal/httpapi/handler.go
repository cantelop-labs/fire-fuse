// Package httpapi exposes fire-fuse's HTTP interface.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

// Creator is the lifecycle behavior needed by the create endpoint.
type Creator interface {
	CreateAndStart(ctx context.Context, spec microvm.CreateSpec) (microvm.Machine, error)
}

// Reader is the lifecycle behavior needed by the inspection endpoints.
type Reader interface {
	Get(id string) (microvm.Machine, error)
	List() ([]microvm.Machine, error)
}

// Terminator is the lifecycle behavior needed by the terminate endpoint.
type Terminator interface {
	Terminate(ctx context.Context, id string) (microvm.Machine, error)
}

// Lifecycle is the complete microVM behavior currently exposed over HTTP.
type Lifecycle interface {
	Creator
	Reader
	Terminator
}

// ReadinessCheck verifies dependencies needed to serve lifecycle requests.
type ReadinessCheck func() error

// NewHandler builds an API without a readiness check. Its readiness endpoint
// reports unavailable until a check is supplied with NewHandlerWithReadiness.
func NewHandler(lifecycle Lifecycle) http.Handler {
	return NewHandlerWithReadiness(lifecycle, nil)
}

// NewHandlerWithReadiness builds the HTTP API with a dependency check.
func NewHandlerWithReadiness(lifecycle Lifecycle, ready ReadinessCheck) http.Handler {
	return NewHandlerWithReadinessAndLogger(lifecycle, ready, nil)
}

// NewHandlerWithReadinessAndLogger builds the HTTP API with dependency checks
// and, when logger is non-nil, one structured completion event per request.
func NewHandlerWithReadinessAndLogger(
	lifecycle Lifecycle,
	ready ReadinessCheck,
	logger *slog.Logger,
) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("GET /readyz", readiness(ready))
	mux.HandleFunc("POST /v1/vms", createMachine(lifecycle))
	mux.HandleFunc("GET /v1/vms", listMachines(lifecycle))
	mux.HandleFunc("GET /v1/vms/{id}", getMachine(lifecycle))
	mux.HandleFunc("DELETE /v1/vms/{id}", terminateMachine(lifecycle))

	handler := http.Handler(mux)
	if logger != nil {
		handler = withRequestLogging(logger, handler)
	}
	return withRequestID(handler)
}

func health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
}

func readiness(check ReadinessCheck) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if check == nil || check() != nil {
			writeError(w, http.StatusServiceUnavailable, "not_ready", "host prerequisites are unavailable")
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Status string `json:"status"`
		}{Status: "ready"})
	}
}
