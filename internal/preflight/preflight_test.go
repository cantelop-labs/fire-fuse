package preflight

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stepandel/fire-fuse/internal/config"
)

func TestCheck(t *testing.T) {
	cfg := hostFixture(t)
	// Insert a profile that sorts before the fixture's existing "test" profile
	// so the observed trust checks prove map iteration is normalized.
	cfg.Profiles["alpha"] = cfg.Profiles["test"]
	var ownership struct{ uid, gid int }

	var trustedFields []string
	var trustedFiles []string
	if err := check(cfg, "/dev/null", forwardingFixture(t, "1\n"), func(_ string, uid, gid int) error {
		ownership.uid = uid
		ownership.gid = gid
		return nil
	}, func(field, _ string) error {
		trustedFields = append(trustedFields, field)
		return nil
	}, func(field, _ string) error {
		trustedFiles = append(trustedFiles, field)
		return nil
	}); err != nil {
		t.Fatalf("check() error = %v", err)
	}
	if ownership.uid != cfg.JailerUID || ownership.gid != cfg.JailerGID {
		t.Errorf("ownership probe = %d:%d, want %d:%d", ownership.uid, ownership.gid, cfg.JailerUID, cfg.JailerGID)
	}
	if got := strings.Join(trustedFields, ","); got != "runtime_dir,state_db parent" {
		t.Errorf("trusted directory checks = %q, want runtime and state parent", got)
	}
	wantTrustedFiles := strings.Join([]string{
		"firecracker_bin",
		"jailer_bin",
		"network.ip_bin",
		"network.iptables_bin",
		"profiles.alpha.kernel_image",
		"profiles.alpha.rootfs_image",
		"profiles.test.kernel_image",
		"profiles.test.rootfs_image",
	}, ",")
	if got := strings.Join(trustedFiles, ","); got != wantTrustedFiles {
		t.Errorf("trusted file checks = %q, want %q", got, wantTrustedFiles)
	}
	entries, err := os.ReadDir(cfg.RuntimeDir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("runtime directory contains write-probe residue: %v", entries)
	}
}

func TestCheckReportsHostProblems(t *testing.T) {
	tests := []struct {
		name       string
		change     func(*testing.T, *config.Config)
		kvmPath    func(*config.Config) string
		chown      chownFunc
		forwarding string
		wantDetail string
	}{
		{
			name:       "IPv4 forwarding is disabled",
			forwarding: "0\n",
			wantDetail: "IPv4 forwarding is disabled",
		},
		{
			name:       "KVM is not a device",
			kvmPath:    func(cfg *config.Config) string { return cfg.Profiles["test"].KernelImage },
			wantDetail: "not a character device",
		},
		{
			name: "Firecracker is not executable",
			change: func(t *testing.T, cfg *config.Config) {
				if err := os.Chmod(cfg.FirecrackerBin, 0o600); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			wantDetail: "no executable permission bit",
		},
		{
			name: "ip is not executable",
			change: func(t *testing.T, cfg *config.Config) {
				if err := os.Chmod(cfg.Network.IPBin, 0o600); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			wantDetail: "network.ip_bin",
		},
		{
			name: "iptables is not executable",
			change: func(t *testing.T, cfg *config.Config) {
				if err := os.Chmod(cfg.Network.IPTablesBin, 0o600); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			wantDetail: "network.iptables_bin",
		},
		{
			name:       "runtime path is not a directory",
			change:     func(_ *testing.T, cfg *config.Config) { cfg.RuntimeDir = cfg.Profiles["test"].KernelImage },
			wantDetail: "is not a directory",
		},
		{
			name: "boot image is empty",
			change: func(t *testing.T, cfg *config.Config) {
				if err := os.WriteFile(cfg.Profiles["test"].RootFSImage, nil, 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			},
			wantDetail: "is empty",
		},
		{
			name:       "jail ownership cannot be set",
			chown:      func(string, int, int) error { return errors.New("operation not permitted") },
			wantDetail: "set jail ownership",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := hostFixture(t)
			if test.change != nil {
				test.change(t, &cfg)
			}
			kvmPath := "/dev/null"
			if test.kvmPath != nil {
				kvmPath = test.kvmPath(&cfg)
			}

			chown := test.chown
			if chown == nil {
				chown = func(string, int, int) error { return nil }
			}

			forwardingValue := test.forwarding
			if forwardingValue == "" {
				forwardingValue = "1\n"
			}
			err := check(
				cfg,
				kvmPath,
				forwardingFixture(t, forwardingValue),
				chown,
				trustAllDirectories,
				trustAllFiles,
			)
			if !errors.Is(err, ErrHostUnavailable) {
				t.Fatalf("check() error = %v, want ErrHostUnavailable", err)
			}
			if !strings.Contains(err.Error(), test.wantDetail) {
				t.Errorf("check() error = %v, want detail %q", err, test.wantDetail)
			}
		})
	}
}

func TestCheckAggregatesProblems(t *testing.T) {
	cfg := hostFixture(t)
	cfg.FirecrackerBin = filepath.Join(t.TempDir(), "missing-firecracker")
	cfg.JailerBin = filepath.Join(t.TempDir(), "missing-jailer")
	cfg.Network.IPBin = filepath.Join(t.TempDir(), "missing-ip")
	cfg.Network.IPTablesBin = filepath.Join(t.TempDir(), "missing-iptables")

	err := check(
		cfg,
		"/dev/null",
		forwardingFixture(t, "1\n"),
		func(string, int, int) error { return nil },
		trustAllDirectories,
		trustAllFiles,
	)
	if err == nil ||
		!strings.Contains(err.Error(), "missing-firecracker") ||
		!strings.Contains(err.Error(), "missing-jailer") ||
		!strings.Contains(err.Error(), "missing-ip") ||
		!strings.Contains(err.Error(), "missing-iptables") {
		t.Fatalf("check() error = %v, want all missing executables", err)
	}
}

func TestRuntimeTrustFailureSkipsOwnershipProbe(t *testing.T) {
	cfg := hostFixture(t)
	wantErr := errors.New("unsafe runtime hierarchy")
	chownCalled := false
	checkTrust := func(field, _ string) error {
		if field == "runtime_dir" {
			return wantErr
		}
		return nil
	}

	err := check(
		cfg,
		"/dev/null",
		forwardingFixture(t, "1\n"),
		func(string, int, int) error {
			chownCalled = true
			return nil
		},
		checkTrust,
		trustAllFiles,
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("check() error = %v, want runtime trust failure", err)
	}
	if chownCalled {
		t.Fatal("runtime ownership probe ran after trust validation failed")
	}
}

func TestCheckIPv4ForwardingReportsReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-ip-forward")
	if err := checkIPv4Forwarding(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("checkIPv4Forwarding() error = %v, want path detail", err)
	}
}

func forwardingFixture(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ip_forward")
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatalf("WriteFile(ip_forward) error = %v", err)
	}
	return path
}

func hostFixture(t *testing.T) config.Config {
	t.Helper()
	directory := t.TempDir()
	write := func(name, contents string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", name, err)
		}
		return path
	}
	runtimeDir := filepath.Join(directory, "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}

	return config.Config{
		FirecrackerBin: write("firecracker", "binary", 0o700),
		JailerBin:      write("jailer", "binary", 0o700),
		JailerUID:      1000,
		JailerGID:      1000,
		RuntimeDir:     runtimeDir,
		StateDB:        filepath.Join(runtimeDir, "state.db"),
		Network: config.NetworkConfig{
			IPBin:       write("ip", "binary", 0o700),
			IPTablesBin: write("iptables", "binary", 0o700),
			AddressPool: "172.16.0.0/16",
		},
		Profiles: map[string]config.Profile{
			"test": {
				KernelImage: write("vmlinux", "kernel", 0o600),
				RootFSImage: write("rootfs.ext4", "rootfs", 0o600),
				BootArgs:    "console=ttyS0",
			},
		},
	}
}

func trustAllDirectories(string, string) error {
	return nil
}

func trustAllFiles(string, string) error {
	return nil
}
