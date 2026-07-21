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

// RuntimeInfo contains safe runtime-owned values discovered while starting a
// microVM. Callers can persist these values with the machine record.
type RuntimeInfo struct {
	Network NetworkAssignment
}
