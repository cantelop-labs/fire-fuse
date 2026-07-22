package microvm

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

var (
	ErrAlreadyExists     = errors.New("microVM already exists")
	ErrNotFound          = errors.New("microVM not found")
	ErrInvalidTransition = errors.New("invalid microVM state transition")
)

// Store describes the state operations needed by the lifecycle service.
type Store interface {
	Create(Machine) error
	Get(id string) (Machine, error)
	List() ([]Machine, error)
	CheckpointRuntime(id string, ownership RuntimeOwnership, at time.Time) (Machine, error)
	Activate(id string, runtime RuntimeInfo, at time.Time) (Machine, error)
	Transition(id string, next State, at time.Time) (Machine, error)
	Fail(id string, failure Failure, at time.Time) (Machine, error)
}

// MemoryStore keeps microVM state in process memory.
//
// It is suitable for developing the lifecycle behavior, but all state is lost
// when fire-fuse exits. A durable implementation will replace it later.
type MemoryStore struct {
	mu       sync.RWMutex
	machines map[string]Machine
}

// NewMemoryStore returns an empty, concurrency-safe store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{machines: make(map[string]Machine)}
}

func (s *MemoryStore) Create(machine Machine) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.machines[machine.ID]; exists {
		return fmt.Errorf("%w: %s", ErrAlreadyExists, machine.ID)
	}

	s.machines[machine.ID] = machine
	return nil
}

func (s *MemoryStore) Get(id string) (Machine, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	machine, exists := s.machines[id]
	if !exists {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	return machine, nil
}

func (s *MemoryStore) List() ([]Machine, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	machines := make([]Machine, 0, len(s.machines))
	for _, machine := range s.machines {
		machines = append(machines, machine)
	}
	sort.Slice(machines, func(i, j int) bool {
		return machines[i].ID < machines[j].ID
	})

	return machines, nil
}

// CheckpointRuntime records partial host resource ownership without changing
// lifecycle state or exposing a guest network assignment.
func (s *MemoryStore) CheckpointRuntime(
	id string,
	ownership RuntimeOwnership,
	at time.Time,
) (Machine, error) {
	if err := ownership.Validate(); err != nil {
		return Machine{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	machine, exists := s.machines[id]
	if !exists {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if machine.State == StateRunning || machine.State == StateTerminated {
		return Machine{}, fmt.Errorf(
			"%w: cannot checkpoint runtime ownership from %s",
			ErrInvalidTransition,
			machine.State,
		)
	}
	if machine.Runtime == ownership {
		return machine, nil
	}

	machine.Runtime = ownership
	machine.UpdatedAt = at
	s.machines[id] = machine
	return machine, nil
}

// Activate atomically records runtime information and transitions a starting
// microVM to running.
func (s *MemoryStore) Activate(id string, runtime RuntimeInfo, at time.Time) (Machine, error) {
	if err := runtime.Ownership.Validate(); err != nil {
		return Machine{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	machine, exists := s.machines[id]
	if !exists {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if machine.State == StateRunning &&
		machine.Network == runtime.Network &&
		machine.Runtime == runtime.Ownership {
		return machine, nil
	}
	if !CanTransition(machine.State, StateRunning) {
		return Machine{}, fmt.Errorf(
			"%w: %s -> %s",
			ErrInvalidTransition,
			machine.State,
			StateRunning,
		)
	}

	machine.State = StateRunning
	machine.Network = runtime.Network
	machine.Runtime = runtime.Ownership
	machine.UpdatedAt = at
	s.machines[id] = machine
	return machine, nil
}

func (s *MemoryStore) Transition(id string, next State, at time.Time) (Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	machine, exists := s.machines[id]
	if !exists {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if machine.State == next {
		return machine, nil
	}
	if next == StateRunning {
		return Machine{}, fmt.Errorf("%w: use Activate to enter %s", ErrInvalidTransition, StateRunning)
	}
	if !CanTransition(machine.State, next) {
		return Machine{}, fmt.Errorf(
			"%w: %s -> %s",
			ErrInvalidTransition,
			machine.State,
			next,
		)
	}

	machine.State = next
	if next == StateTerminated {
		machine.Runtime = RuntimeOwnership{}
	}
	machine.UpdatedAt = at
	s.machines[id] = machine

	return machine, nil
}

// Fail atomically records a failed state and its safe diagnostic metadata.
func (s *MemoryStore) Fail(id string, failure Failure, at time.Time) (Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	machine, exists := s.machines[id]
	if !exists {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if machine.State != StateFailed && !CanTransition(machine.State, StateFailed) {
		return Machine{}, fmt.Errorf(
			"%w: %s -> %s",
			ErrInvalidTransition,
			machine.State,
			StateFailed,
		)
	}
	if machine.State == StateFailed && machine.Failure == failure {
		return machine, nil
	}

	machine.State = StateFailed
	machine.Failure = failure
	machine.UpdatedAt = at
	s.machines[id] = machine
	return machine, nil
}
