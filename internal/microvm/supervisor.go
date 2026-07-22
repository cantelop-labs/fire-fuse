package microvm

import "context"

// Supervisor owns the host-side runtime resources for a microVM.
//
// Implementations must make Start and Stop idempotent for a given Machine.ID.
// This lets the lifecycle service safely retry after an ambiguous failure.
type Supervisor interface {
	Validate(CreateSpec) error
	Start(context.Context, Machine, RuntimeCheckpoint) (RuntimeInfo, error)
	Stop(context.Context, Machine, RuntimeCheckpoint) error
	IsRunning(id string) bool
	RuntimeDone(id string) (<-chan struct{}, bool)
	RuntimeExit(id string) (RuntimeExit, bool)
}

// RuntimeCheckpoint persists the host resources currently owned for one
// microVM. Supervisors call it after each successful acquisition or release.
type RuntimeCheckpoint func(RuntimeOwnership) error

// RuntimeInfo contains values discovered while starting a microVM. Network is
// safe to expose; Ownership is host-only recovery metadata.
type RuntimeInfo struct {
	Network   NetworkAssignment
	Ownership RuntimeOwnership
}
