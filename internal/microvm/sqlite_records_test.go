package microvm

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSQLiteStorePersistsCreateGetAndList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("OpenSQLiteStore() error = %v", err)
	}
	createdAt := time.Date(2026, time.July, 21, 12, 0, 0, 0, time.UTC)
	vmB := persistedStartingMachine("vm-b", createdAt)
	vmA := persistedStartingMachine("vm-a", createdAt.Add(time.Second))
	if err := store.Create(vmB); err != nil {
		t.Fatalf("Create(vm-b) error = %v", err)
	}
	if err := store.Create(vmA); err != nil {
		t.Fatalf("Create(vm-a) error = %v", err)
	}
	if err := store.Create(vmA); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second Create(vm-a) error = %v, want ErrAlreadyExists", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	store, err = OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("reopen SQLite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	got, err := store.Get(vmB.ID)
	if err != nil {
		t.Fatalf("Get(vm-b) error = %v", err)
	}
	if got != vmB {
		t.Errorf("Get(vm-b) = %#v, want %#v", got, vmB)
	}
	listed, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if want := []Machine{vmA, vmB}; !reflect.DeepEqual(listed, want) {
		t.Errorf("List() = %#v, want %#v", listed, want)
	}
}

func TestMachineRecordRoundTripsCompleteRuntimeOwnership(t *testing.T) {
	at := time.Date(2026, time.July, 21, 12, 0, 0, 0, time.UTC)
	network := NetworkAssignment{
		GuestIP: "172.16.0.2", GatewayIP: "172.16.0.1",
		Subnet: "172.16.0.0/30", GuestMAC: "02:fc:ac:10:00:02",
	}
	machine := Machine{
		ID: "vm-running", Profile: "ubuntu-24", VCPUs: 2, MemoryMiB: 512,
		State: StateRunning, Network: network,
		Runtime: RuntimeOwnership{
			JailPrepared: true, AddressAllocated: true, TAPCreated: true,
			ForwardingApplied: true, TAPName: "ff0123456789abc", Network: network,
			Process: ProcessIdentity{
				PID: 123, BootID: "01234567-89ab-cdef-0123-456789abcdef", StartTimeTicks: 456,
			},
		},
		CreatedAt: at, UpdatedAt: at.Add(time.Second),
	}

	record := mustEncodeMachineRecord(t, machine)
	decoded, err := decodeMachineRecord(record)
	if err != nil {
		t.Fatalf("decodeMachineRecord() error = %v", err)
	}
	if decoded != machine {
		t.Errorf("decodeMachineRecord() = %#v, want %#v", decoded, machine)
	}
}

func TestSQLiteStoreGetNotFound(t *testing.T) {
	store, err := OpenSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestSQLiteStoreRejectsInvalidMachine(t *testing.T) {
	store, err := OpenSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(Machine{ID: "vm-incomplete"}); !errors.Is(err, ErrInvalidMachineRecord) {
		t.Fatalf("Create() error = %v, want ErrInvalidMachineRecord", err)
	}
	items, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("len(List()) = %d, want 0", len(items))
	}
}

func TestSQLiteStoreRejectsCorruptOrMismatchedRecord(t *testing.T) {
	tests := []struct {
		name   string
		id     string
		state  State
		record string
	}{
		{name: "malformed JSON", id: "vm-a", state: StateStarting, record: `{"id":`},
		{name: "unknown field", id: "vm-a", state: StateStarting, record: `{"extra":true}`},
		{name: "trailing JSON", id: "vm-a", state: StateStarting, record: string(mustEncodeMachineRecord(t, persistedStartingMachine("vm-a", time.Now().UTC()))) + `{}`},
		{name: "mismatched index", id: "vm-index", state: StateStarting, record: string(mustEncodeMachineRecord(t, persistedStartingMachine("vm-record", time.Now().UTC())))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, err := OpenSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatalf("OpenSQLiteStore() error = %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if _, err := store.db.Exec(
				"INSERT INTO machines (id, state, record) VALUES (?, ?, ?)",
				test.id, test.state, []byte(test.record),
			); err != nil {
				t.Fatalf("insert test record: %v", err)
			}
			if _, err := store.Get(test.id); !errors.Is(err, ErrInvalidMachineRecord) {
				t.Fatalf("Get() error = %v, want ErrInvalidMachineRecord", err)
			}
		})
	}
}

func persistedStartingMachine(id string, at time.Time) Machine {
	return Machine{
		ID: id, Profile: "ubuntu-24", VCPUs: 1, MemoryMiB: 128,
		State: StateStarting, CreatedAt: at, UpdatedAt: at,
	}
}

func mustEncodeMachineRecord(t *testing.T, machine Machine) []byte {
	t.Helper()
	record, err := encodeMachineRecord(machine)
	if err != nil {
		t.Fatalf("encodeMachineRecord() error = %v", err)
	}
	return record
}
