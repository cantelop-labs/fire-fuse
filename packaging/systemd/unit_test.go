package systemd_test

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

func TestServiceUnitPreservesRuntimeSafetyBoundaries(t *testing.T) {
	unit := readUnit(t, "fire-fuse.service")
	want := map[string][]string{
		"Service.ExecStart": {
			"/usr/local/bin/fire-fuse -config /etc/fire-fuse/config.json -listen 127.0.0.1:8080",
		},
		"Service.User":                   {"root"},
		"Service.Restart":                {"on-failure"},
		"Service.KillMode":               {"mixed"},
		"Service.SendSIGKILL":            {"yes"},
		"Service.TimeoutStopSec":         {"2min"},
		"Service.ConfigurationDirectory": {"fire-fuse"},
		"Service.StateDirectory":         {"fire-fuse"},
		"Service.ProtectSystem":          {"strict"},
		"Service.PrivateDevices":         {"no"},
		"Service.PrivateUsers":           {"no"},
		"Service.RestrictNamespaces":     {"no"},
		"Service.ProtectControlGroups":   {"no"},
		"Service.DevicePolicy":           {"closed"},
		"Service.DeviceAllow":            {"/dev/kvm rwm", "/dev/net/tun rwm", "/dev/userfaultfd rwm"},
		"Service.ReadWritePaths":         {"/var/lib/fire-fuse /sys/fs/cgroup"},
		"Service.NoNewPrivileges":        {"yes"},
	}
	for key, values := range want {
		got := unit[key]
		if len(got) != len(values) {
			t.Errorf("%s values = %q, want %q", key, got, values)
			continue
		}
		for index := range values {
			if got[index] != values[index] {
				t.Errorf("%s[%d] = %q, want %q", key, index, got[index], values[index])
			}
		}
	}
	for _, key := range []string{
		"Service.CapabilityBoundingSet",
		"Service.SystemCallFilter",
	} {
		if values := unit[key]; len(values) != 0 {
			t.Errorf("%s = %q, want unset until real-host validation", key, values)
		}
	}
}

func readUnit(t *testing.T, path string) map[string][]string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open service unit: %v", err)
	}
	defer file.Close()

	values := make(map[string][]string)
	section := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !found || section == "" || strings.TrimSpace(name) == "" {
			t.Fatalf("invalid unit line %q", line)
		}
		key := section + "." + strings.TrimSpace(name)
		values[key] = append(values[key], strings.TrimSpace(value))
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read service unit: %v", err)
	}
	return values
}
