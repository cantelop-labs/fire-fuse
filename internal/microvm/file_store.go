package microvm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	stateDirName  = ".fire-fuse-state"
	pendingName   = ".pending"
	maxRecordSize = 1 << 20
)

var ErrFileStoreLocked = errors.New("another process owns the lifecycle state directory")

// FileStore keeps one host-side record per VM outside the disposable jails.
// The open directory is both the process lock and the base for all record I/O.
type FileStore struct {
	machineStore
	dir *os.File
}

// OpenFileStore loads the complete inventory before recovery can begin.
// Preflight checks the runtime directory and its ancestors for trusted ownership.
func OpenFileStore(runtimeDir string) (*FileStore, error) {
	if !filepath.IsAbs(runtimeDir) || filepath.Clean(runtimeDir) != runtimeDir || runtimeDir == "/" {
		return nil, fmt.Errorf("invalid runtime directory %q", runtimeDir)
	}
	parent, err := os.Open(runtimeDir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	parentFD := int(parent.Fd())
	if err := unix.Mkdirat(parentFD, stateDirName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("create lifecycle state directory: %w", err)
	}
	if err := parent.Sync(); err != nil {
		return nil, err
	}

	fd, err := unix.Openat(parentFD, stateDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open lifecycle state directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), filepath.Join(runtimeDir, stateDirName))
	if err := validateStateEntry(fd, unix.S_IFDIR); err != nil {
		dir.Close()
		return nil, fmt.Errorf("check lifecycle state directory: %w", err)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrFileStoreLocked
		}
		return nil, fmt.Errorf("lock lifecycle state directory: %w", err)
	}

	s := &FileStore{dir: dir}
	s.persist = s.writeRecord
	if err := s.load(); err != nil {
		dir.Close()
		return nil, err
	}
	return s, nil
}

// Ready reports failures that prevent further lifecycle operations.
func (s *FileStore) Ready() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.err
}

// Close waits for any in-flight write before releasing the directory lock.
func (s *FileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == os.ErrClosed {
		return nil
	}
	s.err = os.ErrClosed
	return s.dir.Close()
}

func validateStateEntry(fd int, kind uint32) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if uint32(stat.Mode)&unix.S_IFMT != kind || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o077 != 0 {
		return errors.New("lifecycle state must have the expected type and be private to the service user")
	}
	if kind == unix.S_IFREG && stat.Nlink != 1 {
		return errors.New("lifecycle record has multiple hard links")
	}
	return nil
}

func (s *FileStore) load() error {
	names, err := s.dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	s.machines = make(map[string]Machine, len(names))
	for _, name := range names {
		if name == pendingName {
			// A crash before rename left an uncommitted write. Never replay it.
			if err := unix.Unlinkat(int(s.dir.Fd()), pendingName, 0); err != nil {
				return fmt.Errorf("discard interrupted lifecycle write: %w", err)
			}
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !persistedVMIDPattern.MatchString(id) {
			return fmt.Errorf("%w: unexpected file %q", ErrInvalidMachineRecord, name)
		}
		machine, err := s.readRecord(name)
		if err != nil {
			return fmt.Errorf("load lifecycle record %q: %w", name, err)
		}
		if machine.ID != id {
			return fmt.Errorf("%w: ID does not match %q", ErrInvalidMachineRecord, name)
		}
		s.machines[id] = machine
	}
	return nil
}

func (s *FileStore) readRecord(name string) (Machine, error) {
	fd, err := unix.Openat(int(s.dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return Machine{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	if err := validateStateEntry(fd, unix.S_IFREG); err != nil {
		return Machine{}, err
	}
	record, err := io.ReadAll(io.LimitReader(file, maxRecordSize+1))
	if err != nil {
		return Machine{}, err
	}
	if len(record) > maxRecordSize {
		return Machine{}, fmt.Errorf("%w: record too large", ErrInvalidMachineRecord)
	}
	return decodeMachineRecord(record)
}

// The store mutex and directory lock allow only one pending write at a time.
func (s *FileStore) writeRecord(machine Machine) error {
	record, err := encodeMachineRecord(machine)
	if err != nil {
		return err
	}
	if len(record) > maxRecordSize {
		return fmt.Errorf("%w: record too large", ErrInvalidMachineRecord)
	}
	dirFD := int(s.dir.Fd())
	fd, err := unix.Openat(dirFD, pendingName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create pending lifecycle record: %w", err)
	}
	file := os.NewFile(uintptr(fd), pendingName)
	if _, err = file.Write(record); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err == nil {
		err = unix.Renameat(dirFD, pendingName, dirFD, machine.ID+".json")
	}
	if err != nil {
		return fmt.Errorf("write lifecycle record %q: %w", machine.ID, errors.Join(err, unix.Unlinkat(dirFD, pendingName, 0)))
	}
	if err := s.dir.Sync(); err != nil {
		// Rename already succeeded. Refuse further operations until restart
		// because the old in-memory view may disagree with durable ownership.
		s.err = fmt.Errorf("sync lifecycle directory after writing %q: %w", machine.ID, err)
		return s.err
	}
	return nil
}
