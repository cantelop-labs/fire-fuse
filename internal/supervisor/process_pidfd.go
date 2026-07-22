package supervisor

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

var (
	ErrPIDFDUnsupported            = errors.New("Linux pidfds are unavailable")
	ErrInvalidPIDFDHandle          = errors.New("invalid process pidfd handle")
	ErrInvalidProcessIdentityState = errors.New("invalid process identity status")
)

type pidfdHandle interface {
	Signal(syscall.Signal) error
	Close() error
}

type openPIDFDFunc func(int) (pidfdHandle, error)
type verifyProcessIdentityFunc func(microvm.ProcessIdentity) (processIdentityStatus, error)

// signalVerifiedProcess opens a stable process handle before checking the
// persisted identity. Once opened, the pidfd cannot retarget a reused PID.
func signalVerifiedProcess(
	expected microvm.ProcessIdentity,
	signal syscall.Signal,
	openPIDFD openPIDFDFunc,
	verify verifyProcessIdentityFunc,
) (status processIdentityStatus, err error) {
	if expected == (microvm.ProcessIdentity{}) {
		return "", fmt.Errorf("signal verified process: %w: identity is empty", microvm.ErrInvalidRuntimeOwnership)
	}
	if err := expected.Validate(); err != nil {
		return "", fmt.Errorf("signal verified process: %w", err)
	}

	handle, err := openPIDFD(expected.PID)
	if errors.Is(err, os.ErrNotExist) {
		return processIdentityMissing, nil
	}
	if err != nil {
		return "", fmt.Errorf("open process pidfd: %w", err)
	}
	if handle == nil {
		return "", ErrInvalidPIDFDHandle
	}
	defer func() {
		if closeErr := handle.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close process pidfd: %w", closeErr))
		}
	}()

	status, err = verify(expected)
	if err != nil {
		return "", err
	}
	switch status {
	case processIdentityMissing, processIdentityDifferentBoot, processIdentityReusedPID:
		return status, nil
	case processIdentityMatch:
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidProcessIdentityState, status)
	}
	if err := handle.Signal(signal); errors.Is(err, os.ErrProcessDone) {
		return processIdentityMissing, nil
	} else if err != nil {
		return "", fmt.Errorf("signal process through pidfd: %w", err)
	}
	return processIdentityMatch, nil
}
