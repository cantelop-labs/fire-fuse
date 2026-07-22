// Package recovery reconciles durable lifecycle ownership before the API starts.
package recovery

import (
	"context"
	"fmt"
	"time"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

// RuntimeRecoverer releases host resources owned by an interrupted runtime.
type RuntimeRecoverer interface {
	Recover(context.Context, microvm.Machine, microvm.RuntimeCheckpoint) error
}

// OrphanChecker inventories owned host resources without durable records.
type OrphanChecker interface {
	CheckForOrphans([]microvm.Machine) error
}

// CheckForOrphans verifies that every discovered host resource has a durable owner.
func CheckForOrphans(store microvm.Store, checker OrphanChecker) error {
	machines, err := store.List()
	if err != nil {
		return fmt.Errorf("list persisted microVMs for orphan detection: %w", err)
	}
	if err := checker.CheckForOrphans(machines); err != nil {
		return fmt.Errorf("check fire-fuse resource ownership: %w", err)
	}
	return nil
}

// Reconcile completes interrupted runtime cleanup before the API starts.
func Reconcile(
	ctx context.Context,
	store microvm.Store,
	recoverer RuntimeRecoverer,
	now func() time.Time,
) error {
	machines, err := store.List()
	if err != nil {
		return fmt.Errorf("list persisted microVMs: %w", err)
	}
	for _, machine := range machines {
		if machine.Runtime == (microvm.RuntimeOwnership{}) {
			switch machine.State {
			case microvm.StateStarting:
				if _, err := store.Fail(
					machine.ID,
					microvm.Failure{Reason: microvm.FailureRuntimeStart},
					now().UTC(),
				); err != nil {
					return fmt.Errorf("fail interrupted microVM %s startup: %w", machine.ID, err)
				}
			case microvm.StateStopping:
				if _, err := store.Transition(machine.ID, microvm.StateTerminated, now().UTC()); err != nil {
					return fmt.Errorf("finish recovered microVM %s termination: %w", machine.ID, err)
				}
			}
			continue
		}

		if machine.State != microvm.StateStopping {
			machine, err = store.Transition(machine.ID, microvm.StateStopping, now().UTC())
			if err != nil {
				return fmt.Errorf("mark recovered microVM %s stopping: %w", machine.ID, err)
			}
		}
		checkpoint := func(ownership microvm.RuntimeOwnership) error {
			_, err := store.CheckpointRuntime(machine.ID, ownership, now().UTC())
			return err
		}
		if err := recoverer.Recover(ctx, machine, checkpoint); err != nil {
			return fmt.Errorf("recover microVM %s runtime: %w", machine.ID, err)
		}
		if _, err := store.Transition(machine.ID, microvm.StateTerminated, now().UTC()); err != nil {
			return fmt.Errorf("finish recovered microVM %s termination: %w", machine.ID, err)
		}
	}
	return nil
}
