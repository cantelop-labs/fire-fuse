package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	contents := `{
  "firecracker_bin": "/usr/local/bin/firecracker",
  "jailer_bin": "/usr/local/bin/jailer",
  "jailer_uid": 1000,
  "jailer_gid": 1000,
  "runtime_dir": "/var/lib/fire-fuse",
  "state_db": "/var/lib/fire-fuse/state.db",
  "network": {
    "ip_bin": "/usr/sbin/ip",
    "iptables_bin": "/usr/sbin/iptables",
    "address_pool": "172.16.0.0/16"
  },
  "limits": {
    "max_vms": 32,
    "max_total_vcpus": 32,
    "max_total_memory_mib": 32768,
    "max_concurrent_starts": 2
  },
  "timeouts": {
    "startup": "30s",
    "api_socket": "5s",
    "shutdown_grace": "5s",
    "shutdown_force": "5s",
    "cleanup": "5s",
    "http_request_read": "10s",
    "http_idle": "30s",
    "server_shutdown": "5s"
  },
  "profiles": {
    "ubuntu-24": {
      "kernel_image": "/var/lib/fire-fuse/images/vmlinux",
      "rootfs_image": "/var/lib/fire-fuse/images/ubuntu.ext4",
      "boot_args": "console=ttyS0 reboot=k panic=1"
    }
  }
}`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.FirecrackerBin != "/usr/local/bin/firecracker" {
		t.Errorf("FirecrackerBin = %q", cfg.FirecrackerBin)
	}
	if cfg.StateDB != "/var/lib/fire-fuse/state.db" {
		t.Errorf("StateDB = %q", cfg.StateDB)
	}
	if cfg.Network.IPBin != "/usr/sbin/ip" ||
		cfg.Network.IPTablesBin != "/usr/sbin/iptables" ||
		cfg.Network.AddressPool != "172.16.0.0/16" {
		t.Errorf("Network = %#v", cfg.Network)
	}
	if cfg.Limits.MaxVMs != 32 || cfg.Limits.MaxConcurrentStarts != 2 {
		t.Errorf("Limits = %#v", cfg.Limits)
	}
	if got := time.Duration(cfg.Timeouts.Startup); got != 30*time.Second {
		t.Errorf("Timeouts.Startup = %s, want 30s", got)
	}
	profile, err := cfg.GetProfile("ubuntu-24")
	if err != nil {
		t.Fatalf("GetProfile() error = %v", err)
	}
	if profile.RootFSImage != "/var/lib/fire-fuse/images/ubuntu.ext4" {
		t.Errorf("RootFSImage = %q", profile.RootFSImage)
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"unexpected":true}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("Load() error = %v, want unknown field error", err)
	}
}

func TestLoadTrustedValidatesBeforeDecode(t *testing.T) {
	wantErr := errors.New("untrusted configuration")
	loadCalled := false
	_, err := loadTrusted(
		"/etc/fire-fuse/config.json",
		func(field, path string) error {
			if field != "configuration" || path != "/etc/fire-fuse/config.json" {
				t.Errorf("trust check = %q %q, want configuration path", field, path)
			}
			return wantErr
		},
		func(string) (Config, error) {
			loadCalled = true
			return Config{}, nil
		},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("loadTrusted() error = %v, want trust failure", err)
	}
	if loadCalled {
		t.Fatal("configuration decoder ran after trust validation failed")
	}
}

func TestLoadTrustedDecodesAfterValidation(t *testing.T) {
	wantConfig := validConfig()
	trustCalled := false
	loadCalled := false
	got, err := loadTrusted(
		"/etc/fire-fuse/config.json",
		func(string, string) error {
			trustCalled = true
			return nil
		},
		func(string) (Config, error) {
			if !trustCalled {
				t.Fatal("configuration decoder ran before trust validation")
			}
			loadCalled = true
			return wantConfig, nil
		},
	)
	if err != nil {
		t.Fatalf("loadTrusted() error = %v", err)
	}
	if !loadCalled || got.FirecrackerBin != wantConfig.FirecrackerBin {
		t.Fatalf("loadTrusted() = %#v, decoder called %t", got, loadCalled)
	}
}

func TestDurationRejectsInvalidJSON(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "number", value: `5000`},
		{name: "invalid string", value: `"soon"`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var duration Duration
			if err := duration.UnmarshalJSON([]byte(test.value)); err == nil {
				t.Fatalf("UnmarshalJSON(%s) error = nil", test.value)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
	}{
		{name: "missing firecracker", change: func(c *Config) { c.FirecrackerBin = "" }},
		{name: "relative jailer", change: func(c *Config) { c.JailerBin = "bin/jailer" }},
		{name: "root jailer UID", change: func(c *Config) { c.JailerUID = 0 }},
		{name: "root jailer GID", change: func(c *Config) { c.JailerGID = 0 }},
		{name: "relative runtime directory", change: func(c *Config) { c.RuntimeDir = "var/fire-fuse" }},
		{name: "root runtime directory", change: func(c *Config) { c.RuntimeDir = "/" }},
		{name: "unclean runtime directory", change: func(c *Config) { c.RuntimeDir = "/var/lib/../fire-fuse" }},
		{name: "missing state database", change: func(c *Config) { c.StateDB = "" }},
		{name: "relative state database", change: func(c *Config) { c.StateDB = "state.db" }},
		{name: "root state database", change: func(c *Config) { c.StateDB = "/" }},
		{name: "unclean state database", change: func(c *Config) { c.StateDB = "/var/lib/fire-fuse/../state.db" }},
		{name: "runtime directory as state database", change: func(c *Config) { c.StateDB = c.RuntimeDir }},
		{name: "missing ip binary", change: func(c *Config) { c.Network.IPBin = "" }},
		{name: "relative ip binary", change: func(c *Config) { c.Network.IPBin = "sbin/ip" }},
		{name: "missing iptables binary", change: func(c *Config) { c.Network.IPTablesBin = "" }},
		{name: "relative iptables binary", change: func(c *Config) { c.Network.IPTablesBin = "sbin/iptables" }},
		{name: "malformed address pool", change: func(c *Config) { c.Network.AddressPool = "not-a-cidr" }},
		{name: "noncanonical address pool", change: func(c *Config) { c.Network.AddressPool = "172.16.0.1/24" }},
		{name: "small address pool", change: func(c *Config) { c.Network.AddressPool = "172.16.0.0/31" }},
		{name: "public address pool", change: func(c *Config) { c.Network.AddressPool = "203.0.113.0/24" }},
		{name: "IPv6 address pool", change: func(c *Config) { c.Network.AddressPool = "fd00::/64" }},
		{name: "missing VM limit", change: func(c *Config) { c.Limits.MaxVMs = 0 }},
		{name: "missing vCPU limit", change: func(c *Config) { c.Limits.MaxTotalVCPUs = 0 }},
		{name: "missing memory limit", change: func(c *Config) { c.Limits.MaxTotalMemoryMiB = 0 }},
		{name: "missing concurrent start limit", change: func(c *Config) { c.Limits.MaxConcurrentStarts = 0 }},
		{name: "concurrent starts exceed VMs", change: func(c *Config) { c.Limits.MaxConcurrentStarts = c.Limits.MaxVMs + 1 }},
		{name: "VMs exceed network capacity", change: func(c *Config) {
			c.Network.AddressPool = "172.16.0.0/30"
			c.Limits.MaxVMs = 2
		}},
		{name: "missing startup timeout", change: func(c *Config) { c.Timeouts.Startup = 0 }},
		{name: "negative API socket timeout", change: func(c *Config) { c.Timeouts.APISocket = Duration(-time.Second) }},
		{name: "missing shutdown grace timeout", change: func(c *Config) { c.Timeouts.ShutdownGrace = 0 }},
		{name: "missing shutdown force timeout", change: func(c *Config) { c.Timeouts.ShutdownForce = 0 }},
		{name: "missing cleanup timeout", change: func(c *Config) { c.Timeouts.Cleanup = 0 }},
		{name: "missing HTTP request read timeout", change: func(c *Config) { c.Timeouts.HTTPRequestRead = 0 }},
		{name: "missing HTTP idle timeout", change: func(c *Config) { c.Timeouts.HTTPIdle = 0 }},
		{name: "missing server shutdown timeout", change: func(c *Config) { c.Timeouts.ServerShutdown = 0 }},
		{name: "no profiles", change: func(c *Config) { c.Profiles = nil }},
		{name: "unsafe profile name", change: func(c *Config) {
			c.Profiles = map[string]Profile{"../ubuntu": validProfile()}
		}},
		{name: "long profile name", change: func(c *Config) {
			c.Profiles = map[string]Profile{strings.Repeat("a", maxProfileNameLength+1): validProfile()}
		}},
		{name: "relative kernel", change: func(c *Config) {
			profile := c.Profiles["ubuntu-24"]
			profile.KernelImage = "images/vmlinux"
			c.Profiles["ubuntu-24"] = profile
		}},
		{name: "missing rootfs", change: func(c *Config) {
			profile := c.Profiles["ubuntu-24"]
			profile.RootFSImage = ""
			c.Profiles["ubuntu-24"] = profile
		}},
		{name: "blank boot args", change: func(c *Config) {
			profile := c.Profiles["ubuntu-24"]
			profile.BootArgs = "  "
			c.Profiles["ubuntu-24"] = profile
		}},
		{name: "reserved network boot args", change: func(c *Config) {
			profile := c.Profiles["ubuntu-24"]
			profile.BootArgs += " ip=dhcp"
			c.Profiles["ubuntu-24"] = profile
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := validConfig()
			test.change(&cfg)
			if err := cfg.Validate(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Validate() error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestGetProfileNotFound(t *testing.T) {
	if _, err := validConfig().GetProfile("missing"); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("GetProfile() error = %v, want ErrProfileNotFound", err)
	}
}

func validConfig() Config {
	return Config{
		FirecrackerBin: "/usr/local/bin/firecracker",
		JailerBin:      "/usr/local/bin/jailer",
		JailerUID:      1000,
		JailerGID:      1000,
		RuntimeDir:     "/var/lib/fire-fuse",
		StateDB:        "/var/lib/fire-fuse/state.db",
		Network: NetworkConfig{
			IPBin:       "/usr/sbin/ip",
			IPTablesBin: "/usr/sbin/iptables",
			AddressPool: "172.16.0.0/16",
		},
		Limits: LimitsConfig{
			MaxVMs:              32,
			MaxTotalVCPUs:       32,
			MaxTotalMemoryMiB:   32768,
			MaxConcurrentStarts: 2,
		},
		Timeouts: TimeoutsConfig{
			Startup:         Duration(30 * time.Second),
			APISocket:       Duration(5 * time.Second),
			ShutdownGrace:   Duration(5 * time.Second),
			ShutdownForce:   Duration(5 * time.Second),
			Cleanup:         Duration(5 * time.Second),
			HTTPRequestRead: Duration(10 * time.Second),
			HTTPIdle:        Duration(30 * time.Second),
			ServerShutdown:  Duration(5 * time.Second),
		},
		Profiles: map[string]Profile{
			"ubuntu-24": validProfile(),
		},
	}
}

func validProfile() Profile {
	return Profile{
		KernelImage: "/var/lib/fire-fuse/images/vmlinux",
		RootFSImage: "/var/lib/fire-fuse/images/ubuntu.ext4",
		BootArgs:    "console=ttyS0 reboot=k panic=1",
	}
}
