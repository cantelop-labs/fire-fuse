// Package httpapi exposes fire-fuse's HTTP interface.
package httpapi

import (
	"context"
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

// NewHandler builds the HTTP API without starting a network listener.
func NewHandler(lifecycle Lifecycle) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("POST /v1/vms", createMachine(lifecycle))
	mux.HandleFunc("GET /v1/vms", listMachines(lifecycle))
	mux.HandleFunc("GET /v1/vms/{id}", getMachine(lifecycle))
	mux.HandleFunc("DELETE /v1/vms/{id}", terminateMachine(lifecycle))

	return mux
}

func health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
}
