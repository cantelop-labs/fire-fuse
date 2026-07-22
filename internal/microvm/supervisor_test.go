package microvm

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeSupervisor struct {
	validate            func(CreateSpec) error
	start               func(context.Context, Machine) error
	startWithCheckpoint func(context.Context, Machine, RuntimeCheckpoint) error
	runtime             RuntimeInfo
	stop                func(context.Context, Machine) error
	stopWithCheckpoint  func(context.Context, Machine, RuntimeCheckpoint) error
	isRunning           func(string) bool
	runtimeDone         func(string) (<-chan struct{}, bool)
	runtimeExit         func(string) (RuntimeExit, bool)
}

func (s fakeSupervisor) Validate(spec CreateSpec) error {
	if s.validate == nil {
		return nil
	}
	return s.validate(spec)
}

type failRunningStore struct {
	*MemoryStore
	err error
}

func (s failRunningStore) Activate(string, RuntimeInfo, time.Time) (Machine, error) {
	return Machine{}, s.err
}

func (s fakeSupervisor) Start(ctx context.Context, machine Machine, checkpoint RuntimeCheckpoint) (RuntimeInfo, error) {
	if s.startWithCheckpoint != nil {
		return s.runtime, s.startWithCheckpoint(ctx, machine, checkpoint)
	}
	return s.runtime, s.start(ctx, machine)
}

func (s fakeSupervisor) Stop(ctx context.Context, machine Machine, checkpoint RuntimeCheckpoint) error {
	if s.stopWithCheckpoint != nil {
		return s.stopWithCheckpoint(ctx, machine, checkpoint)
	}
	return s.stop(ctx, machine)
}

func (s fakeSupervisor) IsRunning(id string) bool {
	if s.isRunning == nil {
		return true
	}
	return s.isRunning(id)
}

func (s fakeSupervisor) RuntimeDone(id string) (<-chan struct{}, bool) {
	if s.runtimeDone == nil {
		return nil, false
	}
	return s.runtimeDone(id)
}

func (s fakeSupervisor) RuntimeExit(id string) (RuntimeExit, bool) {
	if s.runtimeExit == nil {
		return RuntimeExit{}, false
	}
	return s.runtimeExit(id)
}

func TestServiceStart(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	var received Machine
	wantNetwork := NetworkAssignment{
		GuestIP:   "172.16.0.2",
		GatewayIP: "172.16.0.1",
		Subnet:    "172.16.0.0/30",
		GuestMAC:  "02:fc:ac:10:00:02",
	}
	supervisor := fakeSupervisor{
		runtime: RuntimeInfo{Network: wantNetwork},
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
	if running.Network != wantNetwork {
		t.Errorf("Network = %#v, want %#v", running.Network, wantNetwork)
	}
}

func TestServiceCreateAndStart(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, time.July, 20, 20, 0, 0, 0, time.UTC)
	wantNetwork := NetworkAssignment{GuestIP: "172.16.0.2", GatewayIP: "172.16.0.1", Subnet: "172.16.0.0/30"}
	supervisor := fakeSupervisor{
		runtime: RuntimeInfo{Network: wantNetwork},
		start: func(_ context.Context, machine Machine) error {
			if machine.ID != "vm-test" {
				t.Errorf("Start() ID = %q, want vm-test", machine.ID)
			}
			if machine.State != StateStarting {
				t.Errorf("Start() State = %q, want %q", machine.State, StateStarting)
			}
			return nil
		},
		stop: func(context.Context, Machine) error {
			t.Fatal("Stop() called during successful creation")
			return nil
		},
	}
	service := newService(
		store,
		supervisor,
		func() time.Time { return now },
		func() (string, error) { return "vm-test", nil },
	)

	machine, err := service.CreateAndStart(context.Background(), CreateSpec{
		Profile:   "ubuntu-24",
		VCPUs:     2,
		MemoryMiB: 512,
	})
	if err != nil {
		t.Fatalf("CreateAndStart() error = %v", err)
	}
	if machine.State != StateRunning {
		t.Errorf("State = %q, want %q", machine.State, StateRunning)
	}
	if machine.Network != wantNetwork {
		t.Errorf("Network = %#v, want %#v", machine.Network, wantNetwork)
	}
	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored != machine {
		t.Errorf("stored machine = %#v, want %#v", stored, machine)
	}
}

func TestServiceCreateAndStartRejectsUnknownProfileBeforeRecording(t *testing.T) {
	store := NewMemoryStore()
	supervisor := fakeSupervisor{
		validate: func(CreateSpec) error { return ErrUnknownProfile },
		start: func(context.Context, Machine) error {
			t.Fatal("Start() called for an unknown profile")
			return nil
		},
		stop: func(context.Context, Machine) error { return nil },
	}
	service := newService(
		store,
		supervisor,
		time.Now,
		func() (string, error) {
			t.Fatal("ID generated for an unknown profile")
			return "", nil
		},
	)

	_, err := service.CreateAndStart(context.Background(), CreateSpec{
		Profile:   "missing",
		VCPUs:     1,
		MemoryMiB: 128,
	})
	if !errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("CreateAndStart() error = %v, want ErrUnknownProfile", err)
	}
	machines, listErr := store.List()
	if listErr != nil {
		t.Fatalf("List() error = %v", listErr)
	}
	if len(machines) != 0 {
		t.Errorf("stored machines = %v, want none", machines)
	}
}

func TestServiceGetMarksExitedRuntimeFailed(t *testing.T) {
	store := NewMemoryStore()
	running := Machine{ID: "vm-exited", State: StateRunning}
	if err := store.Create(running); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	supervisor := fakeSupervisor{
		start:     func(context.Context, Machine) error { return nil },
		stop:      func(context.Context, Machine) error { return nil },
		isRunning: func(string) bool { return false },
	}
	service := NewServiceWithSupervisor(store, supervisor)

	machine, err := service.Get(running.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if machine.State != StateFailed {
		t.Errorf("State = %q, want %q", machine.State, StateFailed)
	}
	if machine.Failure.Reason != FailureRuntimeExit {
		t.Errorf("Failure reason = %q, want %q", machine.Failure.Reason, FailureRuntimeExit)
	}
	stored, err := store.Get(running.ID)
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if stored.State != StateFailed {
		t.Errorf("stored State = %q, want %q", stored.State, StateFailed)
	}
	if stored.Failure.Reason != FailureRuntimeExit {
		t.Errorf("stored Failure reason = %q, want %q", stored.Failure.Reason, FailureRuntimeExit)
	}
}

func TestServiceObservesRuntimeExit(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-exited", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	done := make(chan struct{})
	running := true
	wantExit := RuntimeExit{PID: 321, ExitCode: 9}
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop:  func(context.Context, Machine) error { return nil },
		isRunning: func(string) bool {
			return running
		},
		runtimeDone: func(string) (<-chan struct{}, bool) {
			return done, true
		},
		runtimeExit: func(string) (RuntimeExit, bool) { return wantExit, true },
	}
	service := NewServiceWithSupervisor(store, supervisor)
	if _, err := service.Start(context.Background(), starting.ID); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	running = false
	close(done)
	waitForState(t, store, starting.ID, StateFailed)
	failed, err := store.Get(starting.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if failed.Failure.Reason != FailureRuntimeExit || failed.Failure.RuntimeExit != wantExit {
		t.Errorf("Failure = %#v, want runtime exit %#v", failed.Failure, wantExit)
	}
}

func TestServiceIgnoresRuntimeExitDuringTermination(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-stopped", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	done := make(chan struct{})
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop: func(context.Context, Machine) error {
			close(done)
			return nil
		},
		isRunning: func(string) bool { return false },
		runtimeDone: func(string) (<-chan struct{}, bool) {
			return done, true
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)
	if _, err := service.Start(context.Background(), starting.ID); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	terminated, err := service.Terminate(context.Background(), starting.ID)
	if err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if terminated.State != StateTerminated {
		t.Errorf("State = %q, want %q", terminated.State, StateTerminated)
	}
}

func TestServiceListReconcilesOnlyExitedRuntimes(t *testing.T) {
	store := NewMemoryStore()
	for _, machine := range []Machine{
		{ID: "vm-alive", State: StateRunning},
		{ID: "vm-exited", State: StateRunning},
		{ID: "vm-terminated", State: StateTerminated},
	} {
		if err := store.Create(machine); err != nil {
			t.Fatalf("Create(%s) error = %v", machine.ID, err)
		}
	}
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop:  func(context.Context, Machine) error { return nil },
		isRunning: func(id string) bool {
			return id == "vm-alive"
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	machines, err := service.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	wantStates := map[string]State{
		"vm-alive":      StateRunning,
		"vm-exited":     StateFailed,
		"vm-terminated": StateTerminated,
	}
	for _, machine := range machines {
		if machine.State != wantStates[machine.ID] {
			t.Errorf("%s State = %q, want %q", machine.ID, machine.State, wantStates[machine.ID])
		}
	}
}

func TestServiceTerminateStopsRuntimeWhileStopping(t *testing.T) {
	store := NewMemoryStore()
	running := Machine{ID: "vm-test", State: StateRunning}
	if err := store.Create(running); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	stopCalls := 0
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error {
			t.Fatal("Start() called during termination")
			return nil
		},
		stop: func(_ context.Context, machine Machine) error {
			stopCalls++
			if machine.State != StateStopping {
				t.Errorf("Stop() machine State = %q, want %q", machine.State, StateStopping)
			}
			stored, err := store.Get(machine.ID)
			if err != nil {
				t.Fatalf("Get() during Stop() error = %v", err)
			}
			if stored.State != StateStopping {
				t.Errorf("stored State during Stop() = %q, want %q", stored.State, StateStopping)
			}
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	machine, err := service.Terminate(context.Background(), running.ID)
	if err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if machine.State != StateTerminated {
		t.Errorf("State = %q, want %q", machine.State, StateTerminated)
	}
	if stopCalls != 1 {
		t.Errorf("Stop() calls = %d, want 1", stopCalls)
	}
}

func TestServiceTerminateRetriesRuntimeCleanup(t *testing.T) {
	store := NewMemoryStore()
	running := Machine{ID: "vm-test", State: StateRunning}
	if err := store.Create(running); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	wantErr := errors.New("jailer still running")
	stopCalls := 0
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop: func(context.Context, Machine) error {
			stopCalls++
			if stopCalls == 1 {
				return wantErr
			}
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	stopping, err := service.Terminate(context.Background(), running.ID)
	if !errors.Is(err, wantErr) {
		t.Fatalf("first Terminate() error = %v, want cleanup error", err)
	}
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Errorf("first Terminate() error = %v, want ErrRuntimeUnavailable", err)
	}
	if stopping.State != StateStopping {
		t.Errorf("first State = %q, want %q", stopping.State, StateStopping)
	}
	stored, getErr := store.Get(running.ID)
	if getErr != nil {
		t.Fatalf("Get() error = %v", getErr)
	}
	if stored.State != StateStopping {
		t.Errorf("stored State after failure = %q, want %q", stored.State, StateStopping)
	}

	terminated, err := service.Terminate(context.Background(), running.ID)
	if err != nil {
		t.Fatalf("second Terminate() error = %v", err)
	}
	if terminated.State != StateTerminated {
		t.Errorf("second State = %q, want %q", terminated.State, StateTerminated)
	}
	if stopCalls != 2 {
		t.Errorf("Stop() calls = %d, want 2", stopCalls)
	}
}

func TestServiceTerminateAll(t *testing.T) {
	store := NewMemoryStore()
	for _, machine := range []Machine{
		{ID: "vm-running", State: StateRunning},
		{ID: "vm-stopping", State: StateStopping},
		{ID: "vm-terminated", State: StateTerminated},
	} {
		if err := store.Create(machine); err != nil {
			t.Fatalf("Create(%s) error = %v", machine.ID, err)
		}
	}
	stopped := make(chan string, 3)
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop: func(_ context.Context, machine Machine) error {
			stopped <- machine.ID
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	if err := service.TerminateAll(context.Background()); err != nil {
		t.Fatalf("TerminateAll() error = %v", err)
	}
	close(stopped)
	stoppedIDs := make(map[string]bool)
	for id := range stopped {
		stoppedIDs[id] = true
	}
	if !stoppedIDs["vm-running"] || !stoppedIDs["vm-stopping"] {
		t.Errorf("Stop() IDs = %v, want running and stopping machines", stoppedIDs)
	}
	if stoppedIDs["vm-terminated"] {
		t.Error("Stop() called for an already terminated machine")
	}
	for _, id := range []string{"vm-running", "vm-stopping", "vm-terminated"} {
		machine, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get(%s) error = %v", id, err)
		}
		if machine.State != StateTerminated {
			t.Errorf("%s State = %q, want %q", id, machine.State, StateTerminated)
		}
	}
}

func TestServiceTerminateAllContinuesAfterFailure(t *testing.T) {
	store := NewMemoryStore()
	for _, id := range []string{"vm-broken", "vm-healthy"} {
		if err := store.Create(Machine{ID: id, State: StateRunning}); err != nil {
			t.Fatalf("Create(%s) error = %v", id, err)
		}
	}
	wantErr := errors.New("process did not exit")
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return nil },
		stop: func(_ context.Context, machine Machine) error {
			if machine.ID == "vm-broken" {
				return wantErr
			}
			return nil
		},
	}
	service := NewServiceWithSupervisor(store, supervisor)

	err := service.TerminateAll(context.Background())
	if !errors.Is(err, wantErr) {
		t.Fatalf("TerminateAll() error = %v, want process error", err)
	}
	broken, err := store.Get("vm-broken")
	if err != nil {
		t.Fatalf("Get(vm-broken) error = %v", err)
	}
	if broken.State != StateStopping {
		t.Errorf("vm-broken State = %q, want %q", broken.State, StateStopping)
	}
	healthy, err := store.Get("vm-healthy")
	if err != nil {
		t.Fatalf("Get(vm-healthy) error = %v", err)
	}
	if healthy.State != StateTerminated {
		t.Errorf("vm-healthy State = %q, want %q", healthy.State, StateTerminated)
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
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Errorf("Start() error = %v, want ErrRuntimeUnavailable", err)
	}
	if failed.State != StateFailed {
		t.Errorf("State = %q, want %q", failed.State, StateFailed)
	}
	if failed.Failure.Reason != FailureRuntimeStart {
		t.Errorf("Failure reason = %q, want %q", failed.Failure.Reason, FailureRuntimeStart)
	}
	stored, getErr := store.Get(starting.ID)
	if getErr != nil {
		t.Fatalf("Get() error = %v", getErr)
	}
	if stored.State != StateFailed {
		t.Errorf("stored State = %q, want %q", stored.State, StateFailed)
	}
	if stored.Failure.Reason != FailureRuntimeStart {
		t.Errorf("stored Failure reason = %q, want %q", stored.Failure.Reason, FailureRuntimeStart)
	}
}

func TestServiceStartPreservesUnknownProfileCategory(t *testing.T) {
	store := NewMemoryStore()
	starting := Machine{ID: "vm-test", State: StateStarting}
	if err := store.Create(starting); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error { return ErrUnknownProfile },
		stop:  func(context.Context, Machine) error { return nil },
	}
	service := NewServiceWithSupervisor(store, supervisor)

	failed, err := service.Start(context.Background(), starting.ID)
	if !errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("Start() error = %v, want ErrUnknownProfile", err)
	}
	if errors.Is(err, ErrRuntimeUnavailable) {
		t.Errorf("Start() error = %v, unknown profile must not be a runtime outage", err)
	}
	if failed.State != StateFailed {
		t.Errorf("State = %q, want %q", failed.State, StateFailed)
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
	if !errors.Is(err, ErrStateStore) {
		t.Errorf("Start() error = %v, want ErrStateStore", err)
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

func waitForState(t *testing.T, store *MemoryStore, id string, want State) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		machine, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get(%s) error = %v", id, err)
		}
		if machine.State == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("%s State = %q after timeout, want %q", id, machine.State, want)
		case <-ticker.C:
		}
	}
}
