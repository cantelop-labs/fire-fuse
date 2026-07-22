package supervisor

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

func TestReadProcessIdentity(t *testing.T) {
	const pid = 123
	want := microvm.ProcessIdentity{
		PID:            pid,
		BootID:         "01234567-89ab-cdef-0123-456789abcdef",
		StartTimeTicks: 4242,
	}
	files := map[string][]byte{
		linuxBootIDPath: []byte(want.BootID + "\n"),
		"/proc/123/stat": []byte(
			"123 (fire cracker) worker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 4242 99\n",
		),
	}
	var paths []string
	identity, err := readProcessIdentity(pid, func(path string) ([]byte, error) {
		paths = append(paths, path)
		contents, exists := files[path]
		if !exists {
			return nil, fmt.Errorf("unexpected path %s", path)
		}
		return contents, nil
	})
	if err != nil {
		t.Fatalf("readProcessIdentity() error = %v", err)
	}
	if identity != want {
		t.Errorf("readProcessIdentity() = %#v, want %#v", identity, want)
	}
	if wantPaths := []string{linuxBootIDPath, "/proc/123/stat"}; !reflect.DeepEqual(paths, wantPaths) {
		t.Errorf("read paths = %v, want %v", paths, wantPaths)
	}
}

func TestParseProcessStartTimeRejectsInvalidStat(t *testing.T) {
	tests := []struct {
		name string
		stat string
	}{
		{name: "wrong PID", stat: "124 (firecracker) S 1 2 3"},
		{name: "missing name", stat: "123 firecracker S 1 2 3"},
		{name: "unterminated name", stat: "123 (firecracker S 1 2 3"},
		{name: "too few fields", stat: "123 (firecracker) S 1 2 3"},
		{name: "invalid start time", stat: "123 (firecracker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 nope"},
		{name: "zero start time", stat: "123 (firecracker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 0"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseProcessStartTime(123, test.stat); !errors.Is(err, ErrInvalidProcStat) {
				t.Fatalf("parseProcessStartTime() error = %v, want ErrInvalidProcStat", err)
			}
		})
	}
}

func TestReadProcessIdentityRejectsInvalidInputs(t *testing.T) {
	readErr := errors.New("read failed")
	tests := []struct {
		name     string
		pid      int
		readFile readFileFunc
		wantErr  error
	}{
		{name: "invalid PID", pid: 0, readFile: func(string) ([]byte, error) { return nil, nil }},
		{name: "boot read failure", pid: 123, readFile: func(string) ([]byte, error) { return nil, readErr }, wantErr: readErr},
		{name: "invalid boot ID", pid: 123, readFile: func(path string) ([]byte, error) {
			if path == linuxBootIDPath {
				return []byte("not-a-boot-id"), nil
			}
			return []byte("123 (firecracker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 4242"), nil
		}, wantErr: microvm.ErrInvalidRuntimeOwnership},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := readProcessIdentity(test.pid, test.readFile)
			if err == nil {
				t.Fatal("readProcessIdentity() error = nil")
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("readProcessIdentity() error = %v, want %v", err, test.wantErr)
			}
		})
	}
}
