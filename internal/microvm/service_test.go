package microvm

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestServiceCreate(t *testing.T) {
	store := NewMemoryStore()
	localTime := time.Date(2026, time.July, 20, 12, 0, 0, 0, time.FixedZone("test", -7*60*60))
	service := newService(
		store,
		nil,
		func() time.Time { return localTime },
		func() (string, error) { return "vm-test", nil },
	)

	machine, err := service.Create(CreateSpec{
		Profile:   "ubuntu-24",
		VCPUs:     2,
		MemoryMiB: 512,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if machine.ID != "vm-test" {
		t.Errorf("ID = %q, want vm-test", machine.ID)
	}
	if machine.State != StateStarting {
		t.Errorf("State = %q, want %q", machine.State, StateStarting)
	}
	if machine.Profile != "ubuntu-24" || machine.VCPUs != 2 || machine.MemoryMiB != 512 {
		t.Errorf("machine shape = %#v, want ubuntu-24/2/512", machine)
	}
	if machine.CreatedAt.Location() != time.UTC || !machine.CreatedAt.Equal(localTime) {
		t.Errorf("CreatedAt = %s, want %s in UTC", machine.CreatedAt, localTime)
	}
	if !machine.UpdatedAt.Equal(machine.CreatedAt) {
		t.Errorf("UpdatedAt = %s, want CreatedAt %s", machine.UpdatedAt, machine.CreatedAt)
	}

	stored, err := store.Get(machine.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored != machine {
		t.Errorf("stored machine = %#v, want %#v", stored, machine)
	}
}

func TestServiceCreateRejectsInvalidSpec(t *testing.T) {
	tests := []struct {
		name string
		spec CreateSpec
	}{
		{name: "missing profile", spec: CreateSpec{VCPUs: 1, MemoryMiB: 128}},
		{name: "blank profile", spec: CreateSpec{Profile: "  ", VCPUs: 1, MemoryMiB: 128}},
		{name: "no vCPUs", spec: CreateSpec{Profile: "ubuntu-24", MemoryMiB: 128}},
		{name: "no memory", spec: CreateSpec{Profile: "ubuntu-24", VCPUs: 1}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := NewService(NewMemoryStore())
			if _, err := service.Create(test.spec); !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("Create() error = %v, want ErrInvalidSpec", err)
			}
		})
	}
}

func TestServiceCreatePropagatesIDFailure(t *testing.T) {
	wantErr := errors.New("random source unavailable")
	service := newService(
		NewMemoryStore(),
		nil,
		time.Now,
		func() (string, error) { return "", wantErr },
	)

	_, err := service.Create(CreateSpec{Profile: "ubuntu-24", VCPUs: 1, MemoryMiB: 128})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Create() error = %v, want wrapped ID error", err)
	}
}

func TestRandomIDFormat(t *testing.T) {
	id, err := randomID()
	if err != nil {
		t.Fatalf("randomID() error = %v", err)
	}
	if !strings.HasPrefix(id, "vm-") {
		t.Fatalf("randomID() = %q, want vm- prefix", id)
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(id, "vm-"))
	if err != nil {
		t.Fatalf("randomID() payload is not hexadecimal: %v", err)
	}
	if len(decoded) != 16 {
		t.Fatalf("randomID() contains %d random bytes, want 16", len(decoded))
	}
}

func TestServiceTerminate(t *testing.T) {
	store := NewMemoryStore()
	createdAt := time.Date(2026, time.July, 20, 20, 0, 0, 0, time.UTC)
	if err := store.Create(Machine{ID: "vm-test", State: StateRunning, CreatedAt: createdAt, UpdatedAt: createdAt}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	transitionTimes := []time.Time{createdAt.Add(time.Second), createdAt.Add(2 * time.Second)}
	clockCall := 0
	service := newService(
		store,
		nil,
		func() time.Time {
			at := transitionTimes[clockCall]
			clockCall++
			return at
		},
		func() (string, error) { return "unused", nil },
	)

	terminated, err := service.Terminate(context.Background(), "vm-test")
	if err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if terminated.State != StateTerminated {
		t.Errorf("State = %q, want %q", terminated.State, StateTerminated)
	}
	if !terminated.UpdatedAt.Equal(transitionTimes[1]) {
		t.Errorf("UpdatedAt = %s, want %s", terminated.UpdatedAt, transitionTimes[1])
	}

	again, err := service.Terminate(context.Background(), "vm-test")
	if err != nil {
		t.Fatalf("second Terminate() error = %v", err)
	}
	if again != terminated {
		t.Errorf("second Terminate() = %#v, want unchanged %#v", again, terminated)
	}
	if clockCall != 2 {
		t.Errorf("clock called %d times, want 2; idempotent termination should not update time", clockCall)
	}
}

func TestServiceTerminateResumesStoppingMachine(t *testing.T) {
	store := NewMemoryStore()
	if err := store.Create(Machine{ID: "vm-test", State: StateStopping}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	clockCalls := 0
	service := newService(
		store,
		nil,
		func() time.Time {
			clockCalls++
			return time.Now()
		},
		func() (string, error) { return "unused", nil },
	)

	machine, err := service.Terminate(context.Background(), "vm-test")
	if err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if machine.State != StateTerminated {
		t.Errorf("State = %q, want %q", machine.State, StateTerminated)
	}
	if clockCalls != 1 {
		t.Errorf("clock called %d times, want 1", clockCalls)
	}
}

func TestServiceTerminateNotFound(t *testing.T) {
	service := NewService(NewMemoryStore())

	if _, err := service.Terminate(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Terminate() error = %v, want ErrNotFound", err)
	}
}

func TestServiceTerminateIsConcurrentAndIdempotent(t *testing.T) {
	store := NewMemoryStore()
	if err := store.Create(Machine{ID: "vm-test", State: StateRunning}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	service := NewService(store)

	const callers = 20
	errorsByCaller := make(chan error, callers)
	var callersReady sync.WaitGroup
	callersReady.Add(callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			callersReady.Done()
			<-start
			_, err := service.Terminate(context.Background(), "vm-test")
			errorsByCaller <- err
		}()
	}
	callersReady.Wait()
	close(start)

	for range callers {
		if err := <-errorsByCaller; err != nil {
			t.Errorf("concurrent Terminate() error = %v", err)
		}
	}

	machine, err := store.Get("vm-test")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if machine.State != StateTerminated {
		t.Errorf("State = %q, want %q", machine.State, StateTerminated)
	}
}
