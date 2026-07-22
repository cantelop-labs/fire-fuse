package microvm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrInvalidSpec           = errors.New("invalid microVM specification")
	ErrUnknownProfile        = errors.New("unknown microVM profile")
	ErrSupervisorUnavailable = errors.New("microVM supervisor is unavailable")
	ErrRuntimeUnavailable    = errors.New("microVM runtime is unavailable")
	ErrStateStore            = errors.New("microVM state store failure")
)

// CreateSpec contains the caller-selected shape of a new microVM.
type CreateSpec struct {
	Profile   string
	VCPUs     int
	MemoryMiB int
}

// Service coordinates lifecycle decisions around the state store.
type Service struct {
	store      Store
	supervisor Supervisor
	admission  *admissionController
	now        func() time.Time
	newID      func() (string, error)
}

// NewService builds a lifecycle service using secure IDs and the system clock.
func NewService(store Store) *Service {
	return newService(store, nil, time.Now, randomID)
}

// NewServiceWithSupervisor builds a lifecycle service that can manage runtimes.
func NewServiceWithSupervisor(store Store, supervisor Supervisor) *Service {
	return newService(store, supervisor, time.Now, randomID)
}

// NewServiceWithSupervisorAndLimits builds a runtime service that enforces
// host-wide admission limits.
func NewServiceWithSupervisorAndLimits(
	store Store,
	supervisor Supervisor,
	limits AdmissionLimits,
) (*Service, error) {
	admission, err := newAdmissionController(limits)
	if err != nil {
		return nil, err
	}
	service := newService(store, supervisor, time.Now, randomID)
	service.admission = admission
	return service, nil
}

func newService(store Store, supervisor Supervisor, now func() time.Time, newID func() (string, error)) *Service {
	return &Service{
		store:      store,
		supervisor: supervisor,
		now:        now,
		newID:      newID,
	}
}

// Create records a validated microVM in the starting state.
//
// Recording starting does not mean Firecracker is running yet. A later step
// will hand this machine to a process supervisor and transition it to running.
func (s *Service) Create(spec CreateSpec) (Machine, error) {
	if err := validateCreateSpec(spec); err != nil {
		return Machine{}, err
	}

	id, err := s.newID()
	if err != nil {
		return Machine{}, fmt.Errorf("generate microVM ID: %w", err)
	}

	now := s.now().UTC()
	machine := Machine{
		ID:        id,
		Profile:   spec.Profile,
		VCPUs:     spec.VCPUs,
		MemoryMiB: spec.MemoryMiB,
		State:     StateStarting,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if s.admission != nil {
		if err := s.admission.create(s.store, machine); err != nil {
			return Machine{}, err
		}
		return machine, nil
	}
	if err := s.store.Create(machine); err != nil {
		return Machine{}, wrapStateStoreError("record microVM", err)
	}

	return machine, nil
}

// CreateAndStart records a microVM and starts its runtime.
func (s *Service) CreateAndStart(ctx context.Context, spec CreateSpec) (Machine, error) {
	if err := validateCreateSpec(spec); err != nil {
		return Machine{}, err
	}
	if s.supervisor == nil {
		return Machine{}, ErrSupervisorUnavailable
	}
	if err := s.supervisor.Validate(spec); err != nil {
		return Machine{}, classifyRuntimeStartError(err)
	}

	machine, err := s.Create(spec)
	if err != nil {
		return Machine{}, err
	}

	return s.Start(ctx, machine.ID)
}

// Get returns one microVM by ID.
func (s *Service) Get(id string) (Machine, error) {
	machine, err := s.store.Get(id)
	if err != nil {
		return Machine{}, err
	}
	return s.reconcileRuntime(machine)
}

// List returns all known microVMs in the store's stable order.
func (s *Service) List() ([]Machine, error) {
	machines, err := s.store.List()
	if err != nil {
		return nil, err
	}
	for i, machine := range machines {
		machines[i], err = s.reconcileRuntime(machine)
		if err != nil {
			return nil, err
		}
	}
	return machines, nil
}

// Start asks the supervisor to start a recorded microVM and persists the result.
func (s *Service) Start(ctx context.Context, id string) (Machine, error) {
	machine, err := s.store.Get(id)
	if err != nil {
		return Machine{}, wrapStateStoreError("retrieve microVM for start", err)
	}
	if machine.State == StateRunning {
		return machine, nil
	}
	if machine.State != StateStarting {
		return Machine{}, fmt.Errorf("%w: cannot start from %s", ErrInvalidTransition, machine.State)
	}
	if s.supervisor == nil {
		return Machine{}, ErrSupervisorUnavailable
	}
	if s.admission != nil {
		release, acquireErr := s.admission.acquireStart(ctx)
		if acquireErr != nil {
			return s.failStart(id, acquireErr)
		}
		defer release()

		machine, err = s.store.Get(id)
		if err != nil {
			return Machine{}, wrapStateStoreError("retrieve microVM after admission wait", err)
		}
		if machine.State == StateRunning {
			return machine, nil
		}
		if machine.State != StateStarting {
			return Machine{}, fmt.Errorf("%w: cannot start from %s", ErrInvalidTransition, machine.State)
		}
	}

	checkpoint := s.runtimeCheckpoint(id)
	runtime, err := s.supervisor.Start(ctx, machine, checkpoint)
	if err != nil {
		return s.failStart(id, err)
	}

	running, err := s.store.Activate(id, runtime, s.now().UTC())
	if err == nil {
		s.observeRuntimeExit(id)
		return running, nil
	}

	cleanupErr := s.supervisor.Stop(ctx, machine, checkpoint)
	return Machine{}, errors.Join(
		wrapStateStoreError("mark microVM running", err),
		wrapCleanupError(cleanupErr),
	)
}

func (s *Service) failStart(id string, cause error) (Machine, error) {
	startErr := classifyRuntimeStartError(cause)
	failed, transitionErr := s.store.Fail(id, Failure{Reason: FailureRuntimeStart}, s.now().UTC())
	if transitionErr != nil {
		return Machine{}, errors.Join(
			fmt.Errorf("start microVM runtime: %w", startErr),
			wrapStateStoreError("mark microVM failed", transitionErr),
		)
	}
	return failed, fmt.Errorf("start microVM runtime: %w", startErr)
}

func (s *Service) runtimeCheckpoint(id string) RuntimeCheckpoint {
	return func(ownership RuntimeOwnership) error {
		_, err := s.store.CheckpointRuntime(id, ownership, s.now().UTC())
		if err != nil {
			return wrapStateStoreError("checkpoint microVM runtime ownership", err)
		}
		return nil
	}
}

func (s *Service) observeRuntimeExit(id string) {
	done, exists := s.supervisor.RuntimeDone(id)
	if !exists {
		return
	}
	go func() {
		<-done
		machine, err := s.store.Get(id)
		if err != nil {
			return
		}
		// A read will retry reconciliation if this best-effort background write
		// loses a race or the store is temporarily unavailable.
		_, _ = s.reconcileRuntime(machine)
	}()
}

// Terminate moves a microVM through stopping to terminated.
//
// The operation is idempotent. A runtime cleanup failure leaves the machine in
// stopping so a later request can retry it.
func (s *Service) Terminate(ctx context.Context, id string) (Machine, error) {
	for {
		machine, err := s.store.Get(id)
		if err != nil {
			return Machine{}, wrapStateStoreError("retrieve microVM for termination", err)
		}

		switch machine.State {
		case StateStarting, StateRunning, StateFailed:
			machine, err = s.store.Transition(id, StateStopping, s.now().UTC())
			if errors.Is(err, ErrInvalidTransition) {
				continue
			}
			if err != nil {
				return Machine{}, wrapStateStoreError("mark microVM stopping", err)
			}
			continue
		case StateStopping:
			if s.supervisor != nil {
				if err := s.supervisor.Stop(ctx, machine, s.runtimeCheckpoint(id)); err != nil {
					if errors.Is(err, ErrStateStore) {
						return Machine{}, err
					}
					return machine, errors.Join(
						ErrRuntimeUnavailable,
						fmt.Errorf("stop microVM runtime: %w", err),
					)
				}
			}

			machine, err = s.store.Transition(id, StateTerminated, s.now().UTC())
			if errors.Is(err, ErrInvalidTransition) {
				continue
			}
			if err != nil {
				return Machine{}, wrapStateStoreError("mark microVM terminated", err)
			}
			return machine, nil
		case StateTerminated:
			return machine, nil
		default:
			return Machine{}, fmt.Errorf("%w: cannot terminate from %s", ErrInvalidTransition, machine.State)
		}
	}
}

// TerminateAll concurrently terminates every non-terminated microVM.
func (s *Service) TerminateAll(ctx context.Context) error {
	machines, err := s.store.List()
	if err != nil {
		return wrapStateStoreError("list microVMs for termination", err)
	}

	errorsByMachine := make(chan error, len(machines))
	var pending sync.WaitGroup
	for _, machine := range machines {
		if machine.State == StateTerminated {
			continue
		}

		pending.Add(1)
		go func(id string) {
			defer pending.Done()
			if _, err := s.Terminate(ctx, id); err != nil {
				errorsByMachine <- fmt.Errorf("terminate %s: %w", id, err)
			}
		}(machine.ID)
	}

	pending.Wait()
	close(errorsByMachine)

	var terminationErrors []error
	for err := range errorsByMachine {
		terminationErrors = append(terminationErrors, err)
	}
	return errors.Join(terminationErrors...)
}

func (s *Service) reconcileRuntime(machine Machine) (Machine, error) {
	if machine.State != StateRunning || s.supervisor == nil || s.supervisor.IsRunning(machine.ID) {
		return machine, nil
	}

	// Reread after checking the process because a concurrent termination may
	// have advanced the record while IsRunning waited for the supervisor lock.
	latest, err := s.store.Get(machine.ID)
	if err != nil {
		return Machine{}, err
	}
	if latest.State != StateRunning {
		return latest, nil
	}

	exit, _ := s.supervisor.RuntimeExit(machine.ID)
	failed, err := s.store.Fail(machine.ID, Failure{
		Reason:      FailureRuntimeExit,
		RuntimeExit: exit,
	}, s.now().UTC())
	if errors.Is(err, ErrInvalidTransition) {
		return s.store.Get(machine.ID)
	}
	if err != nil {
		return Machine{}, wrapStateStoreError("mark exited microVM failed", err)
	}
	return failed, nil
}

func classifyRuntimeStartError(err error) error {
	if errors.Is(err, ErrUnknownProfile) {
		return err
	}
	return errors.Join(ErrRuntimeUnavailable, err)
}

func wrapStateStoreError(operation string, err error) error {
	return errors.Join(ErrStateStore, fmt.Errorf("%s: %w", operation, err))
}

func wrapCleanupError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("clean up runtime after state failure: %w", err)
}

func validateCreateSpec(spec CreateSpec) error {
	if strings.TrimSpace(spec.Profile) == "" {
		return fmt.Errorf("%w: profile is required", ErrInvalidSpec)
	}
	if spec.VCPUs < 1 {
		return fmt.Errorf("%w: vCPUs must be at least 1", ErrInvalidSpec)
	}
	if spec.MemoryMiB < 1 {
		return fmt.Errorf("%w: memory must be at least 1 MiB", ErrInvalidSpec)
	}

	return nil
}

func randomID() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	return "vm-" + hex.EncodeToString(bytes), nil
}
