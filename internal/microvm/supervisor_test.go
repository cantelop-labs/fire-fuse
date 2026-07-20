package microvm

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeSupervisor struct {
	start func(context.Context, Machine) error
	stop  func(context.Context, Machine) error
}

type failRunningStore struct {
	*MemoryStore
	err error
}

func (s failRunningStore) Transition(id string, next State, at time.Time) (Machine, error) {
	if next == StateRunning {
		return Machine{}, s.err
	}
	return s.MemoryStore.Transition(id, next, at)
}

func (s fakeSupervisor) Start(ctx context.Context, machine Machine) error {
	return s.start(ctx, machine)
}

func (s fakeSupervisor) Stop(ctx context.Context, machine Machine) error {
	return s.stop(ctx, machine)
}

func TestServiceStart(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	var received Machine
	supervisor := fakeSupervisor{
		start: func(_ context.Context, machine Machine) error {
			received = machine
			return nil
		},
		stop: func(context.Context, Machine) error {
			t.Fatal("Stop() called after successful state transition")
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	running, err := service.Start(context.Background(), starting.ID)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if received != starting {
		t.Errorf("supervisor received %#v, want %#v", received, starting)
	}
	if running.State != StateRunning {
		t.Errorf("State = %q, want %q", running.State, StateRunning)
	}
}

func TestServiceStartMarksRuntimeFailure(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	wantErr := errors.New("firecracker exited")
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return wantErr },
		stop:  func(context.Context, Machine) error { return nil },
	}
	service := NewServiceWithSupervisor(store, supervisor)

	failed, err := service.Start(context.Background(), starting.ID)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want runtime error", err)
	}
	if failed.State != StateFailed {
		t.Errorf("State = %q, want %q", failed.State, StateFailed)
	}
	stored, getErr := store.Get(starting.ID)
	if getErr != nil {
		t.Fatalf("Get() error = %v", getErr)
	}
	if stored.State != StateFailed {
		t.Errorf("stored State = %q, want %q", stored.State, StateFailed)
	}
}

func TestServiceStartCleansUpAfterStateFailure(t *testing.T) {
	baseStore := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := baseStore.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	wantErr := errors.New("state store unavailable")
	store := failRunningStore{MemoryStore: baseStore, err: wantErr}
	stopCalled := false
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop: func(_ context.Context, machine Machine) error {
			stopCalled = true
			if machine != starting {
				t.Errorf("Stop() machine = %#v, want %#v", machine, starting)
			}
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	_, err := service.Start(context.Background(), starting.ID)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want state error", err)
	}
	if !stopCalled {
		t.Error("Stop() was not called after the running transition failed")
	}
}

func TestServiceStartWithoutSupervisor(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	service := NewService(store)

	_, err := service.Start(context.Background(), starting.ID)
	if !errors.Is(err, ErrSupervisorUnavailable) {
		t.Fatalf("Start() error = %v, want ErrSupervisorUnavailable", err)
	}
	stored, getErr := store.Get(starting.ID)
	if getErr != nil {
		t.Fatalf("Get() error = %v", getErr)
	}
	if stored.State != StateStarting {
		t.Errorf("stored State = %q, want unchanged %q", stored.State, StateStarting)
	}
}

func TestServiceStartIsIdempotentWhenRunning(t *testing.T) {
	store := NewMemoryStore()
	running := Machine{ID: "vm-test", State: StateRunning, UpdatedAt: time.Now()}
	if err := store.Create(running); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error {
			t.Fatal("Start() called for an already running machine")
			return nil
		},
		stop: func(context.Context, Machine) error { return nil },
	}
	service := NewServiceWithSupervisor(store, supervisor)

	got, err := service.Start(context.Background(), running.ID)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if got != running {
		t.Errorf("Start() = %#v, want unchanged %#v", got, running)
	}
}
