package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

type recordedRequest struct {
	Path string
	Body map[string]any
}

func TestConfigureAndStart(t *testing.T) {
	var requests []recordedRequest
	socketPath := serveUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("Decode() error = %v", err)
		}
		requests = append(requests, recordedRequest{Path: r.URL.Path, Body: body})
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewClient(socketPath)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(client.CloseIdleConnections)

	err = client.ConfigureAndStart(context.Background(), BootConfig{
		VCPUCount:       2,
		MemoryMiB:       512,
		KernelImagePath: "/vmlinux",
		RootFSPath:      "/rootfs.ext4",
		BootArgs:        "console=ttyS0 reboot=k panic=1",
		NetworkInterface: &NetworkInterface{
			InterfaceID:    "eth0",
			GuestMAC:       "06:00:ac:10:00:02",
			HostDeviceName: "ff0123456789abc",
		},
	})
	if err != nil {
		t.Fatalf("ConfigureAndStart() error = %v", err)
	}

	want := []recordedRequest{
		{Path: "/machine-config", Body: map[string]any{
			"vcpu_count": float64(2), "mem_size_mib": float64(512),
		}},
		{Path: "/boot-source", Body: map[string]any{
			"kernel_image_path": "/vmlinux", "boot_args": "console=ttyS0 reboot=k panic=1",
		}},
		{Path: "/drives/rootfs", Body: map[string]any{
			"drive_id": "rootfs", "path_on_host": "/rootfs.ext4",
			"is_root_device": true, "is_read_only": false,
		}},
		{Path: "/network-interfaces/eth0", Body: map[string]any{
			"iface_id": "eth0", "guest_mac": "06:00:ac:10:00:02",
			"host_dev_name": "ff0123456789abc",
		}},
		{Path: "/actions", Body: map[string]any{"action_type": "InstanceStart"}},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Errorf("requests = %#v, want %#v", requests, want)
	}
}

func TestConfigureAndStartWithoutNetwork(t *testing.T) {
	var paths []string
	socketPath := serveUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewClient(socketPath)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	config := validBootConfig()
	config.NetworkInterface = nil
	if err := client.ConfigureAndStart(context.Background(), config); err != nil {
		t.Fatalf("ConfigureAndStart() error = %v", err)
	}

	want := []string{"/machine-config", "/boot-source", "/drives/rootfs", "/actions"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %#v, want %#v", paths, want)
	}
}

func TestConfigureAndStartStopsAtFirstAPIError(t *testing.T) {
	var paths []string
	socketPath := serveUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/boot-source" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"bad kernel"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewClient(socketPath)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	err = client.ConfigureAndStart(context.Background(), validBootConfig())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("ConfigureAndStart() error = %v, want APIError", err)
	}
	wantPaths := []string{"/machine-config", "/boot-source"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Errorf("paths = %#v, want %#v", paths, wantPaths)
	}
}

func TestConfigureAndStartStopsAtNetworkAPIError(t *testing.T) {
	var paths []string
	socketPath := serveUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/network-interfaces/eth0" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"missing TAP device"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewClient(socketPath)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	err = client.ConfigureAndStart(context.Background(), validBootConfig())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("ConfigureAndStart() error = %v, want APIError", err)
	}
	wantPaths := []string{
		"/machine-config",
		"/boot-source",
		"/drives/rootfs",
		"/network-interfaces/eth0",
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Errorf("paths = %#v, want %#v", paths, wantPaths)
	}
}

func TestConfigureAndStartValidatesBeforeCallingAPI(t *testing.T) {
	tests := []struct {
		name   string
		change func(*BootConfig)
	}{
		{name: "no vCPUs", change: func(c *BootConfig) { c.VCPUCount = 0 }},
		{name: "no memory", change: func(c *BootConfig) { c.MemoryMiB = 0 }},
		{name: "relative kernel", change: func(c *BootConfig) { c.KernelImagePath = "vmlinux" }},
		{name: "relative rootfs", change: func(c *BootConfig) { c.RootFSPath = "rootfs.ext4" }},
		{name: "blank boot args", change: func(c *BootConfig) { c.BootArgs = " " }},
		{name: "invalid interface ID", change: func(c *BootConfig) { c.NetworkInterface.InterfaceID = "eth/0" }},
		{name: "invalid host device name", change: func(c *BootConfig) { c.NetworkInterface.HostDeviceName = "interface-name-is-too-long" }},
		{name: "invalid guest MAC", change: func(c *BootConfig) { c.NetworkInterface.GuestMAC = "not-a-mac" }},
		{name: "multicast guest MAC", change: func(c *BootConfig) { c.NetworkInterface.GuestMAC = "01:00:5e:00:00:01" }},
	}
	client, err := NewClient("/tmp/fire-fuse-missing.sock")
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validBootConfig()
			test.change(&config)
			if err := client.ConfigureAndStart(context.Background(), config); !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("ConfigureAndStart() error = %v, want ErrInvalidConfiguration", err)
			}
		})
	}
}

func validBootConfig() BootConfig {
	return BootConfig{
		VCPUCount:       1,
		MemoryMiB:       128,
		KernelImagePath: "/vmlinux",
		RootFSPath:      "/rootfs.ext4",
		BootArgs:        "console=ttyS0 reboot=k panic=1",
		NetworkInterface: &NetworkInterface{
			InterfaceID:    "eth0",
			GuestMAC:       "06:00:ac:10:00:02",
			HostDeviceName: "ff0123456789abc",
		},
	}
}
