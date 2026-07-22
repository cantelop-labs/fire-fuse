//go:build linux

package supervisor

import (
	"errors"
	"os"
	"syscall"

	"github.com/stepandel/fire-fuse/internal/microvm"
	"golang.org/x/sys/unix"
)

type linuxPIDFD int

func (fd linuxPIDFD) Signal(signal syscall.Signal) error {
	if err := unix.PidfdSendSignal(int(fd), unix.Signal(signal), nil, 0); errors.Is(err, unix.ESRCH) {
		return os.ErrProcessDone
	} else {
		return err
	}
}

func (fd linuxPIDFD) Close() error {
	return unix.Close(int(fd))
}

func openLinuxPIDFD(pid int) (pidfdHandle, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return linuxPIDFD(fd), nil
}

func signalVerifiedLinuxProcess(
	expected microvm.ProcessIdentity,
	signal syscall.Signal,
) (processIdentityStatus, error) {
	return signalVerifiedProcess(expected, signal, openLinuxPIDFD, verifyLinuxProcessIdentity)
}
