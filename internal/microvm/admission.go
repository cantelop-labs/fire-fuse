package microvm

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var (
	ErrAdmissionLimit         = errors.New("microVM admission limit reached")
	ErrInvalidAdmissionLimits = errors.New("invalid microVM admission limits")
)

// AdmissionLimits defines host-wide resource and startup concurrency ceilings.
type AdmissionLimits struct {
	MaxVMs              int
	MaxTotalVCPUs       int
	MaxTotalMemoryMiB   int
	MaxConcurrentStarts int
}

type admissionController struct {
	limits AdmissionLimits
	mu     sync.Mutex
	starts chan struct{}
}

func newAdmissionController(limits AdmissionLimits) (*admissionController, error) {
	if limits.MaxVMs < 1 || limits.MaxTotalVCPUs < 1 || limits.MaxTotalMemoryMiB < 1 ||
		limits.MaxConcurrentStarts < 1 || limits.MaxConcurrentStarts > limits.MaxVMs {
		return nil, ErrInvalidAdmissionLimits
	}
	return &admissionController{
		limits: limits,
		starts: make(chan struct{}, limits.MaxConcurrentStarts),
	}, nil
}

func (a *admissionController) create(store Store, machine Machine) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	machines, err := store.List()
	if err != nil {
		return wrapStateStoreError("calculate admission usage", err)
	}

	var vmCount, vcpus, memoryMiB int
	var vcpusExceeded, memoryExceeded bool
	for _, existing := range machines {
		if !reservesAdmission(existing) {
			continue
		}
		vmCount++
		vcpus, vcpusExceeded = addWithinLimit(vcpus, existing.VCPUs, a.limits.MaxTotalVCPUs, vcpusExceeded)
		memoryMiB, memoryExceeded = addWithinLimit(memoryMiB, existing.MemoryMiB, a.limits.MaxTotalMemoryMiB, memoryExceeded)
	}

	if exceedsLimit(vmCount, 1, a.limits.MaxVMs) {
		return fmt.Errorf("%w: maximum active VM count is %d", ErrAdmissionLimit, a.limits.MaxVMs)
	}
	if vcpusExceeded || exceedsLimit(vcpus, machine.VCPUs, a.limits.MaxTotalVCPUs) {
		return fmt.Errorf("%w: maximum total vCPU count is %d", ErrAdmissionLimit, a.limits.MaxTotalVCPUs)
	}
	if memoryExceeded || exceedsLimit(memoryMiB, machine.MemoryMiB, a.limits.MaxTotalMemoryMiB) {
		return fmt.Errorf("%w: maximum total memory is %d MiB", ErrAdmissionLimit, a.limits.MaxTotalMemoryMiB)
	}
	if err := store.Create(machine); err != nil {
		return wrapStateStoreError("record microVM", err)
	}
	return nil
}

func (a *admissionController) acquireStart(ctx context.Context) (func(), error) {
	select {
	case a.starts <- struct{}{}:
		return func() { <-a.starts }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func reservesAdmission(machine Machine) bool {
	switch machine.State {
	case StateStarting, StateRunning, StateStopping:
		return true
	case StateFailed:
		return machine.Runtime != (RuntimeOwnership{})
	default:
		return false
	}
}

func exceedsLimit(current, additional, limit int) bool {
	return current > limit || additional > limit || current > limit-additional
}

func addWithinLimit(current, additional, limit int, alreadyExceeded bool) (int, bool) {
	if alreadyExceeded || additional < 0 || exceedsLimit(current, additional, limit) {
		return current, true
	}
	return current + additional, false
}
