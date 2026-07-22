// Package config loads host-owned fire-fuse configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/stepandel/fire-fuse/internal/hostpath"
)

const maxProfileNameLength = 64

var (
	ErrInvalid         = errors.New("invalid configuration")
	ErrProfileNotFound = errors.New("microVM profile not found")
	profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	privateIPv4Pools   = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
)

// Config contains settings controlled by the fire-fuse host operator.
type Config struct {
	FirecrackerBin string             `json:"firecracker_bin"`
	JailerBin      string             `json:"jailer_bin"`
	JailerUID      int                `json:"jailer_uid"`
	JailerGID      int                `json:"jailer_gid"`
	RuntimeDir     string             `json:"runtime_dir"`
	StateDB        string             `json:"state_db"`
	Network        NetworkConfig      `json:"network"`
	Limits         LimitsConfig       `json:"limits"`
	Timeouts       TimeoutsConfig     `json:"timeouts"`
	Profiles       map[string]Profile `json:"profiles"`
}

// NetworkConfig contains host-owned tools and address space for microVM links.
type NetworkConfig struct {
	IPBin       string `json:"ip_bin"`
	IPTablesBin string `json:"iptables_bin"`
	AddressPool string `json:"address_pool"`
}

// LimitsConfig defines host-wide lifecycle admission ceilings.
type LimitsConfig struct {
	MaxVMs              int `json:"max_vms"`
	MaxTotalVCPUs       int `json:"max_total_vcpus"`
	MaxTotalMemoryMiB   int `json:"max_total_memory_mib"`
	MaxConcurrentStarts int `json:"max_concurrent_starts"`
}

// Duration is a human-readable duration decoded using time.ParseDuration.
type Duration time.Duration

// UnmarshalJSON requires durations to be JSON strings such as "5s" or "2m".
func (d *Duration) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value, err)
	}
	*d = Duration(parsed)
	return nil
}

// TimeoutsConfig defines deadlines for bounded host-side operations.
type TimeoutsConfig struct {
	Startup         Duration `json:"startup"`
	APISocket       Duration `json:"api_socket"`
	ShutdownGrace   Duration `json:"shutdown_grace"`
	ShutdownForce   Duration `json:"shutdown_force"`
	Cleanup         Duration `json:"cleanup"`
	HTTPRequestRead Duration `json:"http_request_read"`
	HTTPIdle        Duration `json:"http_idle"`
	ServerShutdown  Duration `json:"server_shutdown"`
}

// Profile selects the immutable boot artifacts for one class of microVM.
type Profile struct {
	KernelImage string `json:"kernel_image"`
	RootFSImage string `json:"rootfs_image"`
	BootArgs    string `json:"boot_args"`
}

type trustedFileChecker func(string, string) error
type configLoader func(string) (Config, error)

// LoadTrusted validates the host ownership boundary before decoding a
// configuration that can select privileged binaries and filesystem paths.
func LoadTrusted(path string) (Config, error) {
	return loadTrusted(path, hostpath.CheckTrustedFile, Load)
}

func loadTrusted(path string, checkTrustedFile trustedFileChecker, load configLoader) (Config, error) {
	if err := checkTrustedFile("configuration", path); err != nil {
		return Config{}, fmt.Errorf("validate configuration file trust: %w", err)
	}
	return load(path)
}

// Load decodes one strict JSON document and validates its structure.
func Load(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open configuration: %w", err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()

	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode configuration: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%w: file must contain exactly one JSON object", ErrInvalid)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// Validate checks configuration structure without inspecting the host filesystem.
func (c Config) Validate() error {
	if err := validateAbsolutePath("firecracker_bin", c.FirecrackerBin); err != nil {
		return err
	}
	if err := validateAbsolutePath("jailer_bin", c.JailerBin); err != nil {
		return err
	}
	if c.JailerUID < 1 {
		return fmt.Errorf("%w: jailer_uid must be a non-root UID", ErrInvalid)
	}
	if c.JailerGID < 1 {
		return fmt.Errorf("%w: jailer_gid must be a non-root GID", ErrInvalid)
	}
	if err := validateAbsolutePath("runtime_dir", c.RuntimeDir); err != nil {
		return err
	}
	if err := validateAbsolutePath("state_db", c.StateDB); err != nil {
		return err
	}
	if c.StateDB == c.RuntimeDir {
		return fmt.Errorf("%w: state_db must name a file, not runtime_dir", ErrInvalid)
	}
	if err := validateAbsolutePath("network.ip_bin", c.Network.IPBin); err != nil {
		return err
	}
	if err := validateAbsolutePath("network.iptables_bin", c.Network.IPTablesBin); err != nil {
		return err
	}
	if err := validateAddressPool(c.Network.AddressPool); err != nil {
		return err
	}
	if err := validateLimits(c.Limits, c.Network.AddressPool); err != nil {
		return err
	}
	if err := validateTimeouts(c.Timeouts); err != nil {
		return err
	}
	if len(c.Profiles) == 0 {
		return fmt.Errorf("%w: at least one profile is required", ErrInvalid)
	}

	for name, profile := range c.Profiles {
		if len(name) > maxProfileNameLength || !profileNamePattern.MatchString(name) {
			return fmt.Errorf("%w: invalid profile name %q", ErrInvalid, name)
		}
		if err := validateAbsolutePath("profiles."+name+".kernel_image", profile.KernelImage); err != nil {
			return err
		}
		if err := validateAbsolutePath("profiles."+name+".rootfs_image", profile.RootFSImage); err != nil {
			return err
		}
		if strings.TrimSpace(profile.BootArgs) == "" {
			return fmt.Errorf("%w: profiles.%s.boot_args is required", ErrInvalid, name)
		}
		for _, argument := range strings.Fields(profile.BootArgs) {
			if strings.HasPrefix(argument, "ip=") {
				return fmt.Errorf("%w: profiles.%s.boot_args cannot set reserved ip= networking", ErrInvalid, name)
			}
		}
	}

	return nil
}

func validateTimeouts(timeouts TimeoutsConfig) error {
	fields := []struct {
		name  string
		value Duration
	}{
		{name: "timeouts.startup", value: timeouts.Startup},
		{name: "timeouts.api_socket", value: timeouts.APISocket},
		{name: "timeouts.shutdown_grace", value: timeouts.ShutdownGrace},
		{name: "timeouts.shutdown_force", value: timeouts.ShutdownForce},
		{name: "timeouts.cleanup", value: timeouts.Cleanup},
		{name: "timeouts.http_request_read", value: timeouts.HTTPRequestRead},
		{name: "timeouts.http_idle", value: timeouts.HTTPIdle},
		{name: "timeouts.server_shutdown", value: timeouts.ServerShutdown},
	}
	for _, field := range fields {
		if field.value <= 0 {
			return fmt.Errorf("%w: %s must be positive", ErrInvalid, field.name)
		}
	}
	return nil
}

func validateLimits(limits LimitsConfig, addressPool string) error {
	fields := []struct {
		name  string
		value int
	}{
		{name: "limits.max_vms", value: limits.MaxVMs},
		{name: "limits.max_total_vcpus", value: limits.MaxTotalVCPUs},
		{name: "limits.max_total_memory_mib", value: limits.MaxTotalMemoryMiB},
		{name: "limits.max_concurrent_starts", value: limits.MaxConcurrentStarts},
	}
	for _, field := range fields {
		if field.value < 1 {
			return fmt.Errorf("%w: %s must be positive", ErrInvalid, field.name)
		}
	}
	if limits.MaxConcurrentStarts > limits.MaxVMs {
		return fmt.Errorf(
			"%w: limits.max_concurrent_starts cannot exceed limits.max_vms",
			ErrInvalid,
		)
	}
	pool, err := netip.ParsePrefix(addressPool)
	if err != nil {
		return fmt.Errorf("%w: cannot calculate network capacity for limits", ErrInvalid)
	}
	addressCapacity := uint64(1) << (30 - pool.Bits())
	if uint64(limits.MaxVMs) > addressCapacity {
		return fmt.Errorf(
			"%w: limits.max_vms exceeds network.address_pool capacity of %d",
			ErrInvalid,
			addressCapacity,
		)
	}
	return nil
}

// GetProfile resolves an API-facing profile name to host-owned boot artifacts.
func (c Config) GetProfile(name string) (Profile, error) {
	profile, exists := c.Profiles[name]
	if !exists {
		return Profile{}, fmt.Errorf("%w: %s", ErrProfileNotFound, name)
	}
	return profile, nil
}

func validateAbsolutePath(field, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalid, field)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%w: %s must be an absolute path", ErrInvalid, field)
	}
	if filepath.Clean(path) != path {
		return fmt.Errorf("%w: %s must already be a clean path", ErrInvalid, field)
	}
	if path == string(filepath.Separator) {
		return fmt.Errorf("%w: %s cannot be the filesystem root", ErrInvalid, field)
	}
	return nil
}

func validateAddressPool(value string) error {
	pool, err := netip.ParsePrefix(value)
	if err != nil || !pool.Addr().Is4() || pool != pool.Masked() {
		return fmt.Errorf("%w: network.address_pool must be a canonical IPv4 CIDR", ErrInvalid)
	}
	if pool.Bits() > 30 {
		return fmt.Errorf("%w: network.address_pool must contain at least one /30 subnet", ErrInvalid)
	}
	for _, privatePool := range privateIPv4Pools {
		if pool.Bits() >= privatePool.Bits() && privatePool.Contains(pool.Addr()) {
			return nil
		}
	}
	return fmt.Errorf("%w: network.address_pool must be entirely private", ErrInvalid)
}
