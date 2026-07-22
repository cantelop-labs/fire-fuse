//go:build !linux

package supervisor

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

func signalVerifiedLinuxProcess(
	microvm.ProcessIdentity,
	syscall.Signal,
) (processIdentityStatus, error) {
	return "", fmt.Errorf("signal verified process: %w", ErrPIDFDUnsupported)
}

func terminateVerifiedLinuxProcess(
	context.Context,
	microvm.ProcessIdentity,
	time.Duration,
	time.Duration,
) (processTerminationResult, error) {
	return processTerminationResult{}, fmt.Errorf("terminate verified process: %w", ErrPIDFDUnsupported)
}
