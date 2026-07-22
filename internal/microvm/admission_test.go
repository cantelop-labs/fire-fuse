package microvm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAdmissionLimitsValidation(t *testing.T) {
	tests := []AdmissionLimits{
		{},
		{MaxVMs: 1, MaxTotalVCPUs: 1, MaxTotalMemoryMiB: 128},
		{MaxVMs: 1, MaxTotalVCPUs: 1, MaxTotalMemoryMiB: 128, MaxConcurrentStarts: 2},
	}
	for _, limits := range tests {
		if _, err := NewServiceWithSupervisorAndLimits(NewMemoryStore(), nil, limits); !errors.Is(err, ErrInvalidAdmissionLimits) {
			t.Errorf("limits %#v: error = %v, want ErrInvalidAdmissionLimits", limits, err)
		}
	}
}

func TestAdmissionEnforcesResourceLimits(t *testing.T) {
	tests := []struct {
		name   string
		limits AdmissionLimits
	}{
		{name: "VMs", limits: AdmissionLimits{MaxVMs: 1, MaxTotalVCPUs: 4, MaxTotalMemoryMiB: 1024, MaxConcurrentStarts: 1}},
		{name: "vCPUs", limits: AdmissionLimits{MaxVMs: 2, MaxTotalVCPUs: 1, MaxTotalMemoryMiB: 1024, MaxConcurrentStarts: 1}},
		{name: "memory", limits: AdmissionLimits{MaxVMs: 2, MaxTotalVCPUs: 4, MaxTotalMemoryMiB: 128, MaxConcurrentStarts: 1}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := NewMemoryStore()
			if err := store.Create(Machine{ID: "existing", State: StateRunning, VCPUs: 1, MemoryMiB: 128}); err != nil {
				t.Fatal(err)
			}
			service, err := NewServiceWithSupervisorAndLimits(store, nil, test.limits)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Create(CreateSpec{Profile: "test", VCPUs: 1, MemoryMiB: 128})
			if !errors.Is(err, ErrAdmissionLimit) {
				t.Errorf("Create() error = %v, want ErrAdmissionLimit", err)
			}
		})
	}
}

func TestAdmissionCountsOnlyRecordsThatOwnCapacity(t *testing.T) {
	tests := []struct {
		name      string
		machine   Machine
		wantLimit bool
	}{
		{name: "starting", machine: Machine{State: StateStarting}, wantLimit: true},
		{name: "running", machine: Machine{State: StateRunning}, wantLimit: true},
		{name: "stopping", machine: Machine{State: StateStopping}, wantLimit: true},
		{name: "failed with resources", machine: Machine{State: StateFailed, Runtime: RuntimeOwnership{JailPrepared: true}}, wantLimit: true},
		{name: "failed without resources", machine: Machine{State: StateFailed}},
		{name: "terminated", machine: Machine{State: StateTerminated}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := NewMemoryStore()
			test.machine.ID = "existing"
			if err := store.Create(test.machine); err != nil {
				t.Fatal(err)
			}
			service, err := NewServiceWithSupervisorAndLimits(store, nil, AdmissionLimits{
				MaxVMs: 1, MaxTotalVCPUs: 2, MaxTotalMemoryMiB: 256, MaxConcurrentStarts: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Create(CreateSpec{Profile: "test", VCPUs: 1, MemoryMiB: 128})
			if got := errors.Is(err, ErrAdmissionLimit); got != test.wantLimit {
				t.Errorf("Create() admission error = %v, wantLimit %v", err, test.wantLimit)
			}
		})
	}
}

func TestAdmissionSerializesConcurrentCreates(t *testing.T) {
	service, err := NewServiceWithSupervisorAndLimits(NewMemoryStore(), nil, AdmissionLimits{
		MaxVMs: 1, MaxTotalVCPUs: 1, MaxTotalMemoryMiB: 128, MaxConcurrentStarts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	const callers = 20
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, createErr := service.Create(CreateSpec{Profile: "test", VCPUs: 1, MemoryMiB: 128})
			switch {
			case createErr == nil:
				admitted.Add(1)
			case errors.Is(createErr, ErrAdmissionLimit):
			default:
				t.Errorf("Create() error = %v", createErr)
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != 1 {
		t.Errorf("admitted = %d, want 1", got)
	}
}

func TestAdmissionStartWaitIsContextAware(t *testing.T) {
	store := NewMemoryStore()
	for _, id := range []string{"first", "second"} {
		if err := store.Create(Machine{ID: id, State: StateStarting, VCPUs: 1, MemoryMiB: 128}); err != nil {
			t.Fatal(err)
		}
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	supervisor := fakeSupervisor{
		start: func(context.Context, Machine) error {
			entered <- struct{}{}
			<-release
			return nil
		},
		stop: func(context.Context, Machine) error { return nil },
	}
	service, err := NewServiceWithSupervisorAndLimits(store, supervisor, AdmissionLimits{
		MaxVMs: 2, MaxTotalVCPUs: 2, MaxTotalMemoryMiB: 256, MaxConcurrentStarts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	firstDone := make(chan error, 1)
	go func() {
		_, startErr := service.Start(context.Background(), "first")
		firstDone <- startErr
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	second, err := service.Start(ctx, "second")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrRuntimeUnavailable) {
		t.Errorf("second Start() error = %v, want context.Canceled and ErrRuntimeUnavailable", err)
	}
	if second.State != StateFailed {
		t.Errorf("second state = %q, want %q", second.State, StateFailed)
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Errorf("first Start() error = %v", err)
	}
}
