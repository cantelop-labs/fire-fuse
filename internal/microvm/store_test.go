package microvm

import (
	"errors"
	"testing"
	"time"
)

func TestMemoryStoreLifecycle(t *testing.T) {
	store := NewMemoryStore()
	createdAt := time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC)
	machine := Machine{
		ID:        "vm-001",
		Profile:   "ubuntu-24",
		VCPUs:     1,
		MemoryMiB: 256,
		State:     StateStarting,
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}

	if err := store.Create(machine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := store.Create(machine); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second Create() error = %v, want ErrAlreadyExists", err)
	}
	if _, err := store.Transition(machine.ID, StateRunning, createdAt.Add(time.Second)); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Transition(running) error = %v, want ErrInvalidTransition", err)
	}

	runningAt := createdAt.Add(time.Second)
	runtime := RuntimeInfo{
		Network: NetworkAssignment{
			GuestIP:   "172.16.0.2",
			GatewayIP: "172.16.0.1",
			Subnet:    "172.16.0.0/30",
			GuestMAC:  "02:fc:ac:10:00:02",
		},
		Ownership: RuntimeOwnership{
			JailPrepared: true,
			Process: ProcessIdentity{
				PID:            123,
				BootID:         "01234567-89ab-cdef-0123-456789abcdef",
				StartTimeTicks: 456,
			},
		},
	}
	running, err := store.Activate(machine.ID, runtime, runningAt)
	if err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	if running.State != StateRunning {
		t.Errorf("State = %q, want %q", running.State, StateRunning)
	}
	if !running.UpdatedAt.Equal(runningAt) {
		t.Errorf("UpdatedAt = %s, want %s", running.UpdatedAt, runningAt)
	}

	unchanged, err := store.Activate(machine.ID, runtime, runningAt.Add(time.Second))
	if err != nil {
		t.Fatalf("idempotent Activate() error = %v", err)
	}
	if !unchanged.UpdatedAt.Equal(runningAt) {
		t.Errorf("idempotent transition changed UpdatedAt to %s", unchanged.UpdatedAt)
	}

	if _, err := store.Transition(machine.ID, StateTerminated, runningAt); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("invalid Transition() error = %v, want ErrInvalidTransition", err)
	}

	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored.State != StateRunning {
		t.Errorf("stored State = %q, want %q", stored.State, StateRunning)
	}
	if stored.Network != runtime.Network {
		t.Errorf("stored Network = %#v, want %#v", stored.Network, runtime.Network)
	}
	if stored.Runtime != runtime.Ownership {
		t.Errorf("stored Runtime = %#v, want %#v", stored.Runtime, runtime.Ownership)
	}
}

func TestMemoryStoreListIsStable(t *testing.T) {
	store := NewMemoryStore()
	for _, id := range []string{"vm-b", "vm-a"} {
		if err := store.Create(Machine{ID: id, State: StateStarting}); err != nil {
			t.Fatalf("Create(%q) error = %v", id, err)
		}
	}

	machines, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if got, want := len(machines), 2; got != want {
		t.Fatalf("len(List()) = %d, want %d", got, want)
	}
	if machines[0].ID != "vm-a" || machines[1].ID != "vm-b" {
		t.Fatalf("List() IDs = [%q, %q], want [vm-a, vm-b]", machines[0].ID, machines[1].ID)
	}
}

func TestMemoryStoreNotFound(t *testing.T) {
	store := NewMemoryStore()

	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Activate("missing", RuntimeInfo{}, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Activate() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Transition("missing", StateRunning, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Transition() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Fail("missing", Failure{Reason: FailureRuntimeExit}, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Fail() error = %v, want ErrNotFound", err)
	}
}

func TestMemoryStoreRejectsInvalidRuntimeOwnership(t *testing.T) {
	store := NewMemoryStore()
	machine := Machine{ID: "vm-invalid-runtime", State: StateStarting}
	if err := store.Create(machine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	_, err := store.Activate(machine.ID, RuntimeInfo{Ownership: RuntimeOwnership{
		TAPCreated: true,
		TAPName:    "ff0123456789abc",
	}}, time.Now())
	if !errors.Is(err, ErrInvalidRuntimeOwnership) {
		t.Fatalf("Activate() error = %v, want ErrInvalidRuntimeOwnership", err)
	}

	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored != machine {
		t.Errorf("stored machine = %#v, want unchanged %#v", stored, machine)
	}
}

func TestMemoryStoreRecordsFailure(t *testing.T) {
	store := NewMemoryStore()
	if err := store.Create(Machine{ID: "vm-failed", State: StateRunning}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	at := time.Now().UTC()
	failure := Failure{
		Reason:      FailureRuntimeExit,
		RuntimeExit: RuntimeExit{PID: 123, ExitCode: 17},
	}

	failed, err := store.Fail("vm-failed", failure, at)
	if err != nil {
		t.Fatalf("Fail() error = %v", err)
	}
	if failed.State != StateFailed || failed.Failure != failure {
		t.Errorf("Fail() = %#v, want failed state with %#v", failed, failure)
	}
	if !failed.UpdatedAt.Equal(at) {
		t.Errorf("UpdatedAt = %s, want %s", failed.UpdatedAt, at)
	}
	unchanged, err := store.Fail("vm-failed", failure, at.Add(time.Second))
	if err != nil {
		t.Fatalf("second Fail() error = %v", err)
	}
	if unchanged != failed {
		t.Errorf("idempotent Fail() = %#v, want %#v", unchanged, failed)
	}
}
