// Package microvm contains the domain model for managed Firecracker microVMs.
package microvm

import "time"

// State describes the lifecycle phase currently observed by fire-fuse.
type State string

const (
	StateStarting   State = "starting"
	StateRunning    State = "running"
	StateStopping   State = "stopping"
	StateTerminated State = "terminated"
	StateFailed     State = "failed"
)

// FailureReason is a stable, non-sensitive lifecycle failure category.
type FailureReason string

const (
	FailureRuntimeStart FailureReason = "runtime_start_failed"
	FailureRuntimeExit  FailureReason = "runtime_exited"
)

// RuntimeExit describes how a supervised process ended.
type RuntimeExit struct {
	PID      int
	ExitCode int
	Signal   string
}

// Failure contains persisted diagnostics safe to expose through the API.
type Failure struct {
	Reason      FailureReason
	RuntimeExit RuntimeExit
}

// NetworkAssignment contains the guest-visible identity of a microVM network
// interface. Host implementation details such as the TAP name remain owned by
// the runtime supervisor.
type NetworkAssignment struct {
	GuestIP   string
	GatewayIP string
	Subnet    string
	GuestMAC  string
}

// Machine is fire-fuse's stored view of one microVM. It contains desired
// configuration, lifecycle state, and only runtime diagnostics safe for API
// callers; host paths and raw process errors remain supervisor-owned.
type Machine struct {
	ID        string
	Profile   string
	VCPUs     int
	MemoryMiB int
	State     State
	Network   NetworkAssignment
	Failure   Failure
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CanTransition reports whether moving directly between two states is valid.
func CanTransition(from, to State) bool {
	switch from {
	case StateStarting:
		return to == StateRunning || to == StateStopping || to == StateFailed
	case StateRunning:
		return to == StateStopping || to == StateFailed
	case StateStopping:
		return to == StateTerminated || to == StateFailed
	case StateFailed:
		return to == StateStopping || to == StateTerminated
	case StateTerminated:
		return false
	default:
		return false
	}
}
