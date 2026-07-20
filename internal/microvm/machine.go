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

// Machine is fire-fuse's durable view of one microVM.
//
// It deliberately contains desired configuration and lifecycle metadata only.
// Runtime details such as a process ID and API socket will be added when the
// Firecracker process supervisor is introduced.
type Machine struct {
	ID        string
	Profile   string
	VCPUs     int
	MemoryMiB int
	State     State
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
