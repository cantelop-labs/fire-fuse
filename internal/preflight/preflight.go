// Package preflight verifies that a configured host can run Firecracker.
package preflight

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/hostpath"
)

const (
	kvmDevicePath      = "/dev/kvm"
	ipv4ForwardingPath = "/proc/sys/net/ipv4/ip_forward"
)

var ErrHostUnavailable = errors.New("firecracker host is unavailable")

type chownFunc func(string, int, int) error
type trustedDirectoryChecker func(string, string) error
type trustedFileChecker func(string, string) error

// Check verifies host resources without starting a microVM.
func Check(cfg config.Config) error {
	return check(
		cfg,
		kvmDevicePath,
		ipv4ForwardingPath,
		os.Chown,
		hostpath.CheckTrustedDirectory,
		hostpath.CheckTrustedFile,
	)
}

func check(
	cfg config.Config,
	kvmPath, forwardingPath string,
	chown chownFunc,
	checkTrustedDirectory trustedDirectoryChecker,
	checkTrustedFile trustedFileChecker,
) error {
	var checks []error
	checks = append(checks, checkKVM(kvmPath))
	checks = append(checks, checkIPv4Forwarding(forwardingPath))
	checks = append(checks, checkExecutable("firecracker_bin", cfg.FirecrackerBin, checkTrustedFile))
	checks = append(checks, checkExecutable("jailer_bin", cfg.JailerBin, checkTrustedFile))
	checks = append(checks, checkExecutable("network.ip_bin", cfg.Network.IPBin, checkTrustedFile))
	checks = append(checks, checkExecutable("network.iptables_bin", cfg.Network.IPTablesBin, checkTrustedFile))
	checks = append(checks, checkRuntimeDirectory(
		cfg.RuntimeDir,
		cfg.JailerUID,
		cfg.JailerGID,
		chown,
		checkTrustedDirectory,
	))
	checks = append(checks, checkTrustedDirectory("state_db parent", filepath.Dir(cfg.StateDB)))

	profileNames := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		profileNames = append(profileNames, name)
	}
	sort.Strings(profileNames)
	for _, name := range profileNames {
		profile := cfg.Profiles[name]
		checks = append(checks, checkReadableImage(
			"profiles."+name+".kernel_image",
			profile.KernelImage,
			checkTrustedFile,
		))
		checks = append(checks, checkReadableImage(
			"profiles."+name+".rootfs_image",
			profile.RootFSImage,
			checkTrustedFile,
		))
	}

	if err := errors.Join(checks...); err != nil {
		return errors.Join(ErrHostUnavailable, err)
	}
	return nil
}

func checkIPv4Forwarding(path string) error {
	value, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read IPv4 forwarding setting %s: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(value))
	if trimmed != "1" {
		return fmt.Errorf("IPv4 forwarding is disabled in %s: got %q, want %q", path, trimmed, "1")
	}
	return nil
}

func checkKVM(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect KVM device %s: %w", path, err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("KVM device %s is not a character device", path)
	}

	device, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open KVM device %s read-write: %w", path, err)
	}
	if err := device.Close(); err != nil {
		return fmt.Errorf("close KVM device %s: %w", path, err)
	}
	return nil
}

func checkExecutable(field, path string, checkTrustedFile trustedFileChecker) error {
	if err := checkTrustedFile(field, path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect %s %s: %w", field, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", field, path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s %s has no executable permission bit", field, path)
	}
	return checkReadable(field, path)
}

func checkReadableImage(field, path string, checkTrustedFile trustedFileChecker) error {
	if err := checkTrustedFile(field, path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect %s %s: %w", field, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", field, path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s %s is empty", field, path)
	}
	return checkReadable(field, path)
}

func checkReadable(field, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s %s for reading: %w", field, path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s %s: %w", field, path, err)
	}
	return nil
}

func checkRuntimeDirectory(
	path string,
	uid, gid int,
	chown chownFunc,
	checkTrustedDirectory trustedDirectoryChecker,
) error {
	if err := checkTrustedDirectory("runtime_dir", path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect runtime_dir %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("runtime_dir %s is not a directory", path)
	}

	probe, err := os.CreateTemp(path, ".fire-fuse-preflight-*")
	if err != nil {
		return fmt.Errorf("create a file in runtime_dir %s: %w", path, err)
	}
	probePath := probe.Name()
	closeErr := wrapPathError("close runtime write probe", probePath, probe.Close())
	var ownershipErr error
	if closeErr == nil {
		ownershipErr = wrapPathError(
			fmt.Sprintf("set jail ownership to %d:%d on probe", uid, gid),
			probePath,
			chown(probePath, uid, gid),
		)
	}
	return errors.Join(
		closeErr,
		ownershipErr,
		wrapPathError("remove runtime write probe", probePath, os.Remove(probePath)),
	)
}

func wrapPathError(operation, path string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s %s: %w", operation, path, err)
}
