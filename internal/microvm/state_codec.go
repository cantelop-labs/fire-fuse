package microvm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

const stateSchemaVersion = 1

var (
	ErrInvalidStateDocument = errors.New("invalid state document")
	persistedVMIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
)

type stateDocument struct {
	Version  int       `json:"version"`
	Machines []Machine `json:"machines"`
}

func encodeState(machines []Machine) ([]byte, error) {
	ordered := make([]Machine, len(machines))
	copy(ordered, machines)
	if err := validateStateMachines(ordered); err != nil {
		return nil, err
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(stateDocument{Version: stateSchemaVersion, Machines: ordered}); err != nil {
		return nil, fmt.Errorf("encode state document: %w", err)
	}
	return output.Bytes(), nil
}

func decodeState(input io.Reader) ([]Machine, error) {
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()

	var document stateDocument
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("%w: decode JSON: %v", ErrInvalidStateDocument, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: document must contain exactly one JSON object", ErrInvalidStateDocument)
	}
	if document.Version != stateSchemaVersion {
		return nil, fmt.Errorf(
			"%w: unsupported schema version %d",
			ErrInvalidStateDocument,
			document.Version,
		)
	}
	if document.Machines == nil {
		return nil, fmt.Errorf("%w: machines array is required", ErrInvalidStateDocument)
	}
	if err := validateStateMachines(document.Machines); err != nil {
		return nil, err
	}
	sort.Slice(document.Machines, func(i, j int) bool {
		return document.Machines[i].ID < document.Machines[j].ID
	})
	return document.Machines, nil
}

func validateStateMachines(machines []Machine) error {
	seen := make(map[string]struct{}, len(machines))
	for index, machine := range machines {
		if err := validatePersistedMachine(machine); err != nil {
			return fmt.Errorf("%w: machines[%d]: %v", ErrInvalidStateDocument, index, err)
		}
		if _, exists := seen[machine.ID]; exists {
			return fmt.Errorf("%w: duplicate microVM ID %q", ErrInvalidStateDocument, machine.ID)
		}
		seen[machine.ID] = struct{}{}
	}
	return nil
}

func validatePersistedMachine(machine Machine) error {
	if !persistedVMIDPattern.MatchString(machine.ID) {
		return errors.New("invalid microVM ID")
	}
	if strings.TrimSpace(machine.Profile) == "" || machine.VCPUs < 1 || machine.MemoryMiB < 1 {
		return errors.New("invalid microVM specification")
	}
	switch machine.State {
	case StateStarting, StateRunning, StateStopping, StateTerminated, StateFailed:
	default:
		return fmt.Errorf("invalid lifecycle state %q", machine.State)
	}
	if machine.CreatedAt.IsZero() || machine.UpdatedAt.IsZero() || machine.UpdatedAt.Before(machine.CreatedAt) {
		return errors.New("invalid lifecycle timestamps")
	}
	if machine.Network != (NetworkAssignment{}) {
		if err := validateOwnedNetwork(machine.Network); err != nil {
			return err
		}
	}
	if err := machine.Runtime.Validate(); err != nil {
		return err
	}
	if machine.State == StateStarting && machine.Network != (NetworkAssignment{}) {
		return errors.New("starting microVM cannot expose a network assignment")
	}
	if machine.State == StateRunning {
		if machine.Network == (NetworkAssignment{}) ||
			!machine.Runtime.JailPrepared ||
			!machine.Runtime.AddressAllocated ||
			!machine.Runtime.TAPCreated ||
			!machine.Runtime.ForwardingApplied ||
			machine.Runtime.Process == (ProcessIdentity{}) {
			return errors.New("running microVM requires complete runtime ownership")
		}
	}
	if machine.Network != (NetworkAssignment{}) &&
		machine.Runtime.Network != (NetworkAssignment{}) &&
		machine.Network != machine.Runtime.Network {
		return errors.New("guest and runtime network assignments differ")
	}
	return nil
}
