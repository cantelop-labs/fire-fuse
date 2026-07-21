package microvm

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStateCodecRoundTrip(t *testing.T) {
	createdAt := time.Date(2026, time.July, 21, 12, 0, 0, 0, time.UTC)
	network := NetworkAssignment{
		GuestIP:   "172.16.0.2",
		GatewayIP: "172.16.0.1",
		Subnet:    "172.16.0.0/30",
		GuestMAC:  "02:fc:ac:10:00:02",
	}
	machines := []Machine{
		{
			ID: "vm-b", Profile: "ubuntu-24", VCPUs: 2, MemoryMiB: 512,
			State: StateRunning, Network: network,
			Runtime: RuntimeOwnership{
				JailPrepared: true, AddressAllocated: true, TAPCreated: true,
				ForwardingApplied: true, TAPName: "ff0123456789abc", Network: network,
				Process: ProcessIdentity{
					PID: 123, BootID: "01234567-89ab-cdef-0123-456789abcdef", StartTimeTicks: 456,
				},
			},
			CreatedAt: createdAt, UpdatedAt: createdAt.Add(time.Second),
		},
		{
			ID: "vm-a", Profile: "ubuntu-24", VCPUs: 1, MemoryMiB: 256,
			State: StateStarting, CreatedAt: createdAt, UpdatedAt: createdAt,
		},
	}

	encoded, err := encodeState(machines)
	if err != nil {
		t.Fatalf("encodeState() error = %v", err)
	}
	if !strings.Contains(string(encoded), `"version": 1`) ||
		strings.Index(string(encoded), `"id": "vm-a"`) > strings.Index(string(encoded), `"id": "vm-b"`) {
		t.Fatalf("encoded state is not versioned and deterministically ordered:\n%s", encoded)
	}

	decoded, err := decodeState(strings.NewReader(string(encoded)))
	if err != nil {
		t.Fatalf("decodeState() error = %v", err)
	}
	want := []Machine{machines[1], machines[0]}
	if !reflect.DeepEqual(decoded, want) {
		t.Errorf("decodeState() = %#v, want %#v", decoded, want)
	}
}

func TestDecodeStateRejectsInvalidDocuments(t *testing.T) {
	validMachine := `{
      "id":"vm-a","profile":"ubuntu-24","vcpus":1,"memory_mib":128,
      "state":"starting","network":{},"runtime":{},"failure":{},
      "created_at":"2026-07-21T12:00:00Z","updated_at":"2026-07-21T12:00:00Z"
    }`
	tests := []struct {
		name     string
		document string
	}{
		{name: "malformed JSON", document: `{"version":`},
		{name: "trailing document", document: `{"version":1,"machines":[]} {}`},
		{name: "unknown field", document: `{"version":1,"machines":[],"extra":true}`},
		{name: "unknown machine field", document: `{"version":1,"machines":[` + strings.Replace(validMachine, `"id":"vm-a"`, `"id":"vm-a","extra":true`, 1) + `]}`},
		{name: "missing version", document: `{"machines":[]}`},
		{name: "future version", document: `{"version":2,"machines":[]}`},
		{name: "missing machines", document: `{"version":1}`},
		{name: "duplicate ID", document: `{"version":1,"machines":[` + validMachine + `,` + validMachine + `]}`},
		{name: "invalid state", document: `{"version":1,"machines":[` + strings.Replace(validMachine, `"starting"`, `"lost"`, 1) + `]}`},
		{name: "running without ownership", document: `{"version":1,"machines":[` + strings.Replace(validMachine, `"starting"`, `"running"`, 1) + `]}`},
		{name: "invalid ownership", document: `{"version":1,"machines":[` + strings.Replace(
			validMachine,
			`"runtime":{}`,
			`"runtime":{"jail_prepared":false,"address_allocated":false,"tap_created":true,"forwarding_applied":false,"tap_name":"ff0123456789abc","network":{},"process":{}}`,
			1,
		) + `]}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodeState(strings.NewReader(test.document))
			if !errors.Is(err, ErrInvalidStateDocument) {
				t.Fatalf("decodeState() error = %v, want ErrInvalidStateDocument", err)
			}
		})
	}
}

func TestEncodeStateRejectsInvalidMachine(t *testing.T) {
	_, err := encodeState([]Machine{{ID: "vm-incomplete"}})
	if !errors.Is(err, ErrInvalidStateDocument) {
		t.Fatalf("encodeState() error = %v, want ErrInvalidStateDocument", err)
	}
}

func TestStateCodecPreservesEmptyStore(t *testing.T) {
	encoded, err := encodeState(nil)
	if err != nil {
		t.Fatalf("encodeState() error = %v", err)
	}
	if !strings.Contains(string(encoded), `"machines": []`) {
		t.Fatalf("encoded empty state = %s, want an empty array", encoded)
	}
	decoded, err := decodeState(strings.NewReader(string(encoded)))
	if err != nil {
		t.Fatalf("decodeState() error = %v", err)
	}
	if len(decoded) != 0 {
		t.Fatalf("len(decodeState()) = %d, want 0", len(decoded))
	}
}
