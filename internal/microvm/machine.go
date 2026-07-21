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
	PID      int    `json:"pid"`
	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal"`
}

// Failure contains persisted diagnostics safe to expose through the API.
type Failure struct {
	Reason      FailureReason `json:"reason"`
	RuntimeExit RuntimeExit   `json:"runtime_exit"`
}

// NetworkAssignment contains the guest-visible identity of a microVM network
// interface. Host implementation details such as the TAP name remain owned by
// the runtime supervisor.
type NetworkAssignment struct {
	GuestIP   string `json:"guest_ip"`
	GatewayIP string `json:"gateway_ip"`
	Subnet    string `json:"subnet"`
	GuestMAC  string `json:"guest_mac"`
}

// Machine is fire-fuse's stored view of one microVM. Runtime contains host-only
// recovery metadata and must not be exposed by API adapters.
type Machine struct {
	ID        string            `json:"id"`
	Profile   string            `json:"profile"`
	VCPUs     int               `json:"vcpus"`
	MemoryMiB int               `json:"memory_mib"`
	State     State             `json:"state"`
	Network   NetworkAssignment `json:"network"`
	Runtime   RuntimeOwnership  `json:"runtime"`
	Failure   Failure           `json:"failure"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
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
