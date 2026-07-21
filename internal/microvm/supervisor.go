package microvm

import "context"

// Supervisor owns the host-side runtime resources for a microVM.
//
// Implementations must make Start and Stop idempotent for a given Machine.ID.
// This lets the lifecycle service safely retry after an ambiguous failure.
type Supervisor interface {
	Validate(CreateSpec) error
	Start(context.Context, Machine) (RuntimeInfo, error)
	Stop(context.Context, Machine) error
	IsRunning(id string) bool
	RuntimeDone(id string) (<-chan struct{}, bool)
	RuntimeExit(id string) (RuntimeExit, bool)
}

// RuntimeInfo contains values discovered while starting a microVM. Network is
// safe to expose; Ownership is host-only recovery metadata.
type RuntimeInfo struct {
	Network   NetworkAssignment
	Ownership RuntimeOwnership
}
