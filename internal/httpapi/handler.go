// Package httpapi exposes fire-fuse's HTTP interface.
package httpapi

import (
	"net/http"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

// Creator is the lifecycle behavior needed by the create endpoint.
type Creator interface {
	Create(microvm.CreateSpec) (microvm.Machine, error)
}

// NewHandler builds the HTTP API without starting a network listener.
func NewHandler(creator Creator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("POST /v1/vms", createMachine(creator))

	return mux
}

func health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
}
