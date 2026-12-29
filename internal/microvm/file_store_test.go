package microvm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func openTestFileStore(t *testing.T, root string) *FileStore {
	t.Helper()
	store, err := OpenFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestFileStoreLifetimeLock(t *testing.T) {
	root := t.TempDir()
	first := openTestFileStore(t, root)
	if _, err := OpenFileStore(root); !errors.Is(err, ErrFileStoreLocked) {
		t.Fatalf("second open error = %v, want ErrFileStoreLocked", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(first.Ready(), os.ErrClosed) {
		t.Fatal("closed store reported ready")
	}
	second := openTestFileStore(t, root)
	vm := persistedStartingMachine("vm-one", time.Now().UTC())
	if err := first.Create(vm); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Create after Close = %v, want closed", err)
	}
	if _, err := first.List(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("List after Close = %v, want closed", err)
	}
	if err := second.Create(vm); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, stateDirName)
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, vm.ID+".json"): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}

func TestFileStoreRejectsUnsafeDirectory(t *testing.T) {
	for _, root := range []string{"relative", "/", t.TempDir() + "/../unclean"} {
		if _, err := OpenFileStore(root); err == nil {
			t.Errorf("accepted runtime directory %q", root)
		}
	}
	root := t.TempDir()
	dir := filepath.Join(root, stateDirName)
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileStore(root); err == nil {
		t.Fatal("accepted symlinked state directory")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileStore(root); err == nil {
		t.Fatal("accepted group-readable state directory")
	}
}

func TestFileStoreRejectsUnsafeRecordsAndReleasesLock(t *testing.T) {
	for _, kind := range []string{"symlink", "hard link", "permissions", "fifo", "directory", "unexpected file", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, stateDirName)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(root, "source")
			record := mustEncodeMachineRecord(t, persistedStartingMachine("vm-a", time.Now().UTC()))
			if err := os.WriteFile(source, record, 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "vm-a.json")
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(source, path)
			case "hard link":
				err = os.Link(source, path)
			case "permissions":
				if err := os.Chmod(source, 0o644); err != nil {
					t.Fatal(err)
				}
				err = os.Rename(source, path)
			case "fifo":
				err = unix.Mkfifo(path, 0o600)
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "unexpected file":
				path = filepath.Join(dir, "vm-a.unknown")
				err = os.Rename(source, path)
			case "oversized":
				err = os.WriteFile(path, append(record, strings.Repeat(" ", maxRecordSize)...), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := OpenFileStore(root); err == nil {
				t.Fatalf("accepted %s", kind)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			openTestFileStore(t, root)
		})
	}
}

func TestFileStoreInterruptedWriteKeepsLastCheckpoint(t *testing.T) {
	root := t.TempDir()
	store := openTestFileStore(t, root)
	vm := persistedStartingMachine("vm-a", time.Now().UTC())
	if err := store.Create(vm); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(root, stateDirName, pendingName)
	interrupted := vm
	interrupted.State = StateStopping
	if err := os.WriteFile(pending, mustEncodeMachineRecord(t, interrupted), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened := openTestFileStore(t, root)
	if got, err := reopened.Get(vm.ID); err != nil || got != vm {
		t.Fatalf("after interrupted write = %#v, %v, want %#v", got, err, vm)
	}
	if _, err := reopened.Transition(vm.ID, StateStopping, vm.UpdatedAt.Add(time.Second)); err != nil {
		t.Fatalf("retry interrupted transition: %v", err)
	}
}

func TestFileStoreWriteFailureDoesNotPublishChanges(t *testing.T) {
	root := t.TempDir()
	store := openTestFileStore(t, root)
	vm := persistedStartingMachine("vm-a", time.Now().UTC())
	if err := store.Create(vm); err != nil {
		t.Fatal(err)
	}
	// Block creation of the staging file even when the suite runs as root.
	pending := filepath.Join(root, stateDirName, pendingName)
	if err := os.Mkdir(pending, 0o700); err != nil {
		t.Fatal(err)
	}
	service := newService(store, nil, time.Now, func() (string, error) { return "vm-b", nil })
	_, err := service.Create(CreateSpec{Profile: "test", VCPUs: 1, MemoryMiB: 128})
	if !errors.Is(err, ErrStateStore) || !errors.Is(err, os.ErrExist) {
		t.Fatalf("Create error = %v, want state store and file errors", err)
	}
	if _, err := store.Transition(vm.ID, StateStopping, vm.UpdatedAt.Add(time.Second)); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Transition error = %v, want file error", err)
	}
	check := func(s *FileStore) {
		t.Helper()
		got, err := s.List()
		if err != nil || len(got) != 1 || got[0] != vm {
			t.Fatalf("List after failed write = %#v, %v, want only %#v", got, err, vm)
		}
	}
	check(store)
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	check(openTestFileStore(t, root))
}

func TestFileStoreRenameFailureAllowsRetry(t *testing.T) {
	root := t.TempDir()
	store := openTestFileStore(t, root)
	vm := persistedStartingMachine("vm-a", time.Now().UTC())
	// A directory at the destination forces the rename to fail after file sync.
	destination := filepath.Join(root, stateDirName, vm.ID+".json")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(vm); err == nil {
		t.Fatal("Create succeeded despite failed rename")
	}
	if _, err := store.Get(vm.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after failed rename = %v, want ErrNotFound", err)
	}
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(vm); err != nil {
		t.Fatalf("retry after failed rename: %v", err)
	}
}
