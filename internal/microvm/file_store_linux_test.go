package microvm

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestFileStoreDirectorySyncFailureRequiresReopen(t *testing.T) {
	root := t.TempDir()
	store := openTestFileStore(t, root)
	vm := persistedStartingMachine("vm-a", time.Now().UTC())

	// O_PATH supports openat and renameat but rejects fsync. Keep the original
	// descriptor open so the store still owns its lock throughout the write.
	locked := store.dir
	fd, err := unix.Openat(int(locked.Fd()), ".", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	pathOnly := os.NewFile(uintptr(fd), locked.Name())
	defer pathOnly.Close()
	store.dir = pathOnly
	err = store.Create(vm)
	store.dir = locked
	if !errors.Is(err, unix.EBADF) {
		t.Fatalf("Create error = %v, want directory sync failure", err)
	}
	if !errors.Is(store.Ready(), unix.EBADF) {
		t.Fatal("unexpected readiness after directory sync failure")
	}
	if _, err := store.Get(vm.ID); !errors.Is(err, unix.EBADF) {
		t.Fatalf("Get error = %v, want directory sync failure", err)
	}
	if err := store.Create(vm); !errors.Is(err, unix.EBADF) {
		t.Fatalf("retry error = %v, want directory sync failure", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestFileStore(t, root)
	if got, err := reopened.Get(vm.ID); err != nil || got != vm {
		t.Fatalf("Get after reopen = %#v, %v, want renamed record %#v", got, err, vm)
	}
}
