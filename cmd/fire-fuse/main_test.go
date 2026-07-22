package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

type fakeRuntimeRecoverer struct {
	machines []microvm.Machine
	err      error
}

type fakeOrphanChecker struct {
	machines []microvm.Machine
	err      error
}

func (f *fakeOrphanChecker) CheckForOrphans(machines []microvm.Machine) error {
	f.machines = append([]microvm.Machine(nil), machines...)
	return f.err
}

func (f *fakeRuntimeRecoverer) Recover(
	_ context.Context,
	machine microvm.Machine,
	checkpoint microvm.RuntimeCheckpoint,
) error {
	f.machines = append(f.machines, machine)
	if f.err != nil {
		return f.err
	}
	return checkpoint(microvm.RuntimeOwnership{})
}

func TestRecoverPersistedRuntimes(t *testing.T) {
	at := time.Date(2026, time.July, 21, 12, 0, 0, 0, time.UTC)
	store, err := microvm.OpenSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	machines := []microvm.Machine{
		testRecoveryMachine("vm-clean", microvm.StateStarting, at),
		testRecoveryMachine("vm-finish", microvm.StateStopping, at),
		{
			ID:        "vm-owned",
			Profile:   "test",
			VCPUs:     1,
			MemoryMiB: 128,
			State:     microvm.StateFailed,
			Runtime:   microvm.RuntimeOwnership{JailPrepared: true},
			Failure:   microvm.Failure{Reason: microvm.FailureRuntimeStart},
			CreatedAt: at,
			UpdatedAt: at,
		},
	}
	for _, machine := range machines {
		if err := store.Create(machine); err != nil {
			t.Fatalf("Create(%s) error = %v", machine.ID, err)
		}
	}
	recoverer := &fakeRuntimeRecoverer{}

	if err := recoverPersistedRuntimes(
		context.Background(),
		store,
		recoverer,
		func() time.Time { return at },
	); err != nil {
		t.Fatalf("recoverPersistedRuntimes() error = %v", err)
	}
	if len(recoverer.machines) != 1 ||
		recoverer.machines[0].ID != "vm-owned" ||
		recoverer.machines[0].State != microvm.StateStopping {
		t.Fatalf("recovered machines = %#v, want vm-owned in stopping", recoverer.machines)
	}
	for _, id := range []string{"vm-finish", "vm-owned"} {
		machine, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get(%s) error = %v", id, err)
		}
		if machine.State != microvm.StateTerminated || machine.Runtime != (microvm.RuntimeOwnership{}) {
			t.Errorf("recovered %s = %#v, want terminated without ownership", id, machine)
		}
	}
	clean, err := store.Get("vm-clean")
	if err != nil {
		t.Fatalf("Get(vm-clean) error = %v", err)
	}
	if clean.State != microvm.StateFailed || clean.Failure.Reason != microvm.FailureRuntimeStart {
		t.Errorf("clean machine = %#v, want failed startup", clean)
	}
}

func TestRecoverInterruptedEmptyStartupIsIdempotent(t *testing.T) {
	createdAt := time.Date(2026, time.July, 21, 12, 0, 0, 0, time.UTC)
	failedAt := createdAt.Add(time.Minute)
	store := microvm.NewMemoryStore()
	machine := testRecoveryMachine("vm-interrupted", microvm.StateStarting, createdAt)
	if err := store.Create(machine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	recoverer := &fakeRuntimeRecoverer{}

	if err := recoverPersistedRuntimes(
		context.Background(),
		store,
		recoverer,
		func() time.Time { return failedAt },
	); err != nil {
		t.Fatalf("first recoverPersistedRuntimes() error = %v", err)
	}
	if err := recoverPersistedRuntimes(
		context.Background(),
		store,
		recoverer,
		func() time.Time { return failedAt.Add(time.Minute) },
	); err != nil {
		t.Fatalf("second recoverPersistedRuntimes() error = %v", err)
	}

	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored.State != microvm.StateFailed || stored.Failure.Reason != microvm.FailureRuntimeStart {
		t.Errorf("recovered machine = %#v, want failed startup", stored)
	}
	if !stored.UpdatedAt.Equal(failedAt) {
		t.Errorf("UpdatedAt = %s, want first recovery time %s", stored.UpdatedAt, failedAt)
	}
	if len(recoverer.machines) != 0 {
		t.Errorf("runtime recovery calls = %d, want 0", len(recoverer.machines))
	}
}

func testRecoveryMachine(id string, state microvm.State, at time.Time) microvm.Machine {
	return microvm.Machine{
		ID:        id,
		Profile:   "test",
		VCPUs:     1,
		MemoryMiB: 128,
		State:     state,
		CreatedAt: at,
		UpdatedAt: at,
	}
}

func TestRecoverPersistedRuntimesLeavesRetryableOwnershipOnFailure(t *testing.T) {
	store := microvm.NewMemoryStore()
	machine := microvm.Machine{
		ID:      "vm-owned",
		State:   microvm.StateRunning,
		Runtime: microvm.RuntimeOwnership{JailPrepared: true},
	}
	if err := store.Create(machine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	wantErr := errors.New("termination failed")
	recoverer := &fakeRuntimeRecoverer{err: wantErr}

	err := recoverPersistedRuntimes(
		context.Background(),
		store,
		recoverer,
		time.Now,
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("recoverPersistedRuntimes() error = %v, want recovery failure", err)
	}
	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored.State != microvm.StateStopping || stored.Runtime != machine.Runtime {
		t.Errorf("stored machine after failure = %#v, want stopping with ownership", stored)
	}
}

func TestCheckForOrphanedResources(t *testing.T) {
	store := microvm.NewMemoryStore()
	machine := microvm.Machine{ID: "vm-test", State: microvm.StateTerminated}
	if err := store.Create(machine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	wantErr := errors.New("orphaned resources")
	checker := &fakeOrphanChecker{err: wantErr}

	err := checkForOrphanedResources(store, checker)
	if !errors.Is(err, wantErr) {
		t.Fatalf("checkForOrphanedResources() error = %v, want orphan error", err)
	}
	if len(checker.machines) != 1 || checker.machines[0].ID != machine.ID {
		t.Errorf("checked machines = %#v, want %s", checker.machines, machine.ID)
	}
}
