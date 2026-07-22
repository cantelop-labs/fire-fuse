package microvm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var (
	ErrInvalidMachineRecord = errors.New("invalid persisted microVM record")
	persistedVMIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
)

func encodeMachineRecord(machine Machine) ([]byte, error) {
	if err := validatePersistedMachine(machine); err != nil {
		return nil, err
	}
	record, err := json.Marshal(machine)
	if err != nil {
		return nil, fmt.Errorf("encode persisted microVM record: %w", err)
	}
	return record, nil
}

func decodeMachineRecord(record []byte) (Machine, error) {
	decoder := json.NewDecoder(bytes.NewReader(record))
	decoder.DisallowUnknownFields()

	var machine Machine
	if err := decoder.Decode(&machine); err != nil {
		return Machine{}, fmt.Errorf("%w: decode JSON: %v", ErrInvalidMachineRecord, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Machine{}, fmt.Errorf("%w: record must contain exactly one JSON object", ErrInvalidMachineRecord)
	}
	if err := validatePersistedMachine(machine); err != nil {
		return Machine{}, err
	}
	return machine, nil
}

func validatePersistedMachine(machine Machine) error {
	invalid := func(detail string) error {
		return fmt.Errorf("%w: %s", ErrInvalidMachineRecord, detail)
	}
	if !persistedVMIDPattern.MatchString(machine.ID) {
		return invalid("invalid microVM ID")
	}
	if strings.TrimSpace(machine.Profile) == "" || machine.VCPUs < 1 || machine.MemoryMiB < 1 {
		return invalid("invalid microVM specification")
	}
	switch machine.State {
	case StateStarting, StateRunning, StateStopping, StateTerminated, StateFailed:
	default:
		return invalid(fmt.Sprintf("invalid lifecycle state %q", machine.State))
	}
	if machine.CreatedAt.IsZero() || machine.UpdatedAt.IsZero() || machine.UpdatedAt.Before(machine.CreatedAt) {
		return invalid("invalid lifecycle timestamps")
	}
	if machine.Network != (NetworkAssignment{}) {
		if err := validateOwnedNetwork(machine.Network); err != nil {
			return errors.Join(ErrInvalidMachineRecord, err)
		}
	}
	if err := machine.Runtime.Validate(); err != nil {
		return errors.Join(ErrInvalidMachineRecord, err)
	}
	if machine.State == StateStarting && machine.Network != (NetworkAssignment{}) {
		return invalid("starting microVM cannot expose a network assignment")
	}
	if machine.State == StateRunning && !hasCompleteRuntimeOwnership(machine) {
		return invalid("running microVM requires complete runtime ownership")
	}
	if machine.Network != (NetworkAssignment{}) &&
		machine.Runtime.Network != (NetworkAssignment{}) &&
		machine.Network != machine.Runtime.Network {
		return invalid("guest and runtime network assignments differ")
	}
	switch machine.Failure.Reason {
	case "", FailureRuntimeStart, FailureRuntimeExit:
	default:
		return invalid("invalid failure reason")
	}
	if machine.State == StateFailed && machine.Failure.Reason == "" {
		return invalid("failed microVM requires a failure reason")
	}
	if machine.Failure.Reason == "" && machine.Failure.RuntimeExit != (RuntimeExit{}) {
		return invalid("runtime exit requires a failure reason")
	}
	return nil
}

func hasCompleteRuntimeOwnership(machine Machine) bool {
	return machine.Network != (NetworkAssignment{}) &&
		machine.Runtime.JailPrepared &&
		machine.Runtime.AddressAllocated &&
		machine.Runtime.TAPCreated &&
		machine.Runtime.ForwardingApplied &&
		machine.Runtime.Process != (ProcessIdentity{})
}
