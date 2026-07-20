// Package config loads host-owned fire-fuse configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const maxProfileNameLength = 64

var (
	ErrInvalid         = errors.New("invalid configuration")
	ErrProfileNotFound = errors.New("microVM profile not found")
	profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// Config contains settings controlled by the fire-fuse host operator.
type Config struct {
	FirecrackerBin string             `json:"firecracker_bin"`
	JailerBin      string             `json:"jailer_bin"`
	JailerUID      int                `json:"jailer_uid"`
	JailerGID      int                `json:"jailer_gid"`
	RuntimeDir     string             `json:"runtime_dir"`
	Profiles       map[string]Profile `json:"profiles"`
}

// Profile selects the immutable boot artifacts for one class of microVM.
type Profile struct {
	KernelImage string `json:"kernel_image"`
	RootFSImage string `json:"rootfs_image"`
	BootArgs    string `json:"boot_args"`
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
