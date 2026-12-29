package microvm

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestFileStorePersistsCreateGetAndList(t *testing.T) {
	path := t.TempDir()
	store := openTestFileStore(t, path)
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

	store = openTestFileStore(t, path)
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

func TestFileStoreGetNotFound(t *testing.T) {
	store := openTestFileStore(t, t.TempDir())
	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestFileStoreRejectsInvalidMachine(t *testing.T) {
	store := openTestFileStore(t, t.TempDir())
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

func TestFileStoreRejectsCorruptOrMismatchedRecord(t *testing.T) {
	tests := []struct {
		name   string
		id     string
		record string
	}{
		{name: "malformed JSON", id: "vm-a", record: `{"id":`},
		{name: "unknown field", id: "vm-a", record: `{"extra":true}`},
		{name: "trailing JSON", id: "vm-a", record: string(mustEncodeMachineRecord(t, persistedStartingMachine("vm-a", time.Now().UTC()))) + `{}`},
		{name: "mismatched filename", id: "vm-index", record: string(mustEncodeMachineRecord(t, persistedStartingMachine("vm-record", time.Now().UTC())))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, stateDirName)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, test.id+".json"), []byte(test.record), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenFileStore(root); !errors.Is(err, ErrInvalidMachineRecord) {
				t.Fatalf("OpenFileStore() error = %v, want ErrInvalidMachineRecord", err)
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
