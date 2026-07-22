package integration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/firecracker"
	"github.com/stepandel/fire-fuse/internal/preflight"
)

const (
	integrationEnabledEnv      = "FIRE_FUSE_INTEGRATION"
	integrationConfigEnv       = "FIRE_FUSE_INTEGRATION_CONFIG"
	integrationProfileEnv      = "FIRE_FUSE_INTEGRATION_PROFILE"
	integrationGuestTCPPortEnv = "FIRE_FUSE_INTEGRATION_GUEST_TCP_PORT"
)

type harness struct {
	Config  config.Config
	Profile string
}

func TestFirecrackerHarnessPrerequisites(t *testing.T) {
	h := newHarness(t)
	if err := preflight.Check(h.Config); err != nil {
		t.Fatalf("integration host prerequisites failed: %v", err)
	}
	t.Logf(
		"Firecracker integration prerequisites ready: profile=%s runtime=%s",
		h.Profile,
		h.Config.RuntimeDir,
	)
}

func newHarness(t *testing.T) harness {
	t.Helper()
	switch enabled := os.Getenv(integrationEnabledEnv); enabled {
	case "", "0":
		t.Skipf("real Firecracker integration is disabled; set %s=1 on a dedicated Linux KVM host", integrationEnabledEnv)
	case "1":
		// Continue. Once explicitly enabled, missing prerequisites are failures.
	default:
		t.Fatalf("%s must be 0 or 1, got %q", integrationEnabledEnv, enabled)
	}
	if os.Geteuid() != 0 {
		t.Fatalf("%s=1 currently requires root for TAP and iptables integration", integrationEnabledEnv)
	}

	configPath := requiredEnvironment(t, integrationConfigEnv)
	profileName := requiredEnvironment(t, integrationProfileEnv)
	cfg, err := config.LoadTrusted(configPath)
	if err != nil {
		t.Fatalf("load integration configuration: %v", err)
	}
	profile, err := cfg.GetProfile(profileName)
	if err != nil {
		t.Fatalf("select integration profile %q: %v", profileName, err)
	}

	runtimeDir, err := os.MkdirTemp("/run", "ff-")
	if err != nil {
		t.Fatalf("create short integration runtime directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(runtimeDir); err != nil {
			t.Errorf("remove integration runtime directory: %v", err)
		}
	})
	cfg.RuntimeDir = runtimeDir
	cfg.StateDB = filepath.Join(runtimeDir, "state.db")
	cfg.Profiles = map[string]config.Profile{profileName: profile}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate isolated integration configuration: %v", err)
	}
	if _, err := firecracker.NewJailLayout(
		cfg.RuntimeDir,
		cfg.FirecrackerBin,
		"00000000-0000-4000-8000-000000000000",
	); err != nil {
		t.Fatalf("isolated integration runtime cannot fit a Firecracker jail layout: %v", err)
	}

	return harness{Config: cfg, Profile: profileName}
}

func requiredEnvironment(t *testing.T, name string) string {
	t.Helper()
	value, exists := os.LookupEnv(name)
	if !exists || value == "" {
		t.Fatalf("%s=1 requires non-empty %s", integrationEnabledEnv, name)
	}
	return value
}
