//go:build !linux

package supervisor

import (
	"fmt"
	"syscall"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

func signalVerifiedLinuxProcess(
	microvm.ProcessIdentity,
	syscall.Signal,
) (processIdentityStatus, error) {
	return "", fmt.Errorf("signal verified process: %w", ErrPIDFDUnsupported)
}
