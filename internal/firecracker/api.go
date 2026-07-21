package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"
)

const rootDriveID = "rootfs"

var (
	ErrInvalidConfiguration  = errors.New("invalid Firecracker configuration")
	resourceIDPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	hostInterfaceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
)

// MachineConfig describes Firecracker's virtual CPU and memory allocation.
type MachineConfig struct {
	VCPUCount int `json:"vcpu_count"`
	MemoryMiB int `json:"mem_size_mib"`
}

// BootSource describes the guest kernel and its command line.
type BootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

// Drive describes one file-backed block device.
type Drive struct {
	ID           string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

// NetworkInterface connects one guest network device to a host TAP device.
type NetworkInterface struct {
	InterfaceID    string `json:"iface_id"`
	GuestMAC       string `json:"guest_mac"`
	HostDeviceName string `json:"host_dev_name"`
}

// BootConfig contains everything needed for a minimal microVM, with optional networking.
type BootConfig struct {
	VCPUCount        int
	MemoryMiB        int
	KernelImagePath  string
	RootFSPath       string
	BootArgs         string
	NetworkInterface *NetworkInterface
}

type instanceAction struct {
	ActionType string `json:"action_type"`
}

// ConfigureMachine applies virtual CPU and memory allocation.
func (c *Client) ConfigureMachine(ctx context.Context, config MachineConfig) error {
	if config.VCPUCount < 1 {
		return fmt.Errorf("%w: vCPU count must be at least 1", ErrInvalidConfiguration)
	}
	if config.MemoryMiB < 1 {
		return fmt.Errorf("%w: memory must be at least 1 MiB", ErrInvalidConfiguration)
	}
	return c.Put(ctx, "/machine-config", config)
}

// SetBootSource applies the guest kernel image and boot arguments.
func (c *Client) SetBootSource(ctx context.Context, source BootSource) error {
	if !filepath.IsAbs(source.KernelImagePath) {
		return fmt.Errorf("%w: kernel image must be an absolute path", ErrInvalidConfiguration)
	}
	if strings.TrimSpace(source.BootArgs) == "" {
		return fmt.Errorf("%w: boot arguments are required", ErrInvalidConfiguration)
	}
	return c.Put(ctx, "/boot-source", source)
}

// PutDrive attaches or replaces one file-backed block device.
func (c *Client) PutDrive(ctx context.Context, drive Drive) error {
	if !resourceIDPattern.MatchString(drive.ID) {
		return fmt.Errorf("%w: invalid drive ID %q", ErrInvalidConfiguration, drive.ID)
	}
	if !filepath.IsAbs(drive.PathOnHost) {
		return fmt.Errorf("%w: drive path must be absolute", ErrInvalidConfiguration)
	}
	return c.Put(ctx, "/drives/"+drive.ID, drive)
}

// PutNetworkInterface connects a guest network interface to an existing host TAP device.
func (c *Client) PutNetworkInterface(ctx context.Context, networkInterface NetworkInterface) error {
	if err := validateNetworkInterface(networkInterface); err != nil {
		return err
	}
	return c.Put(ctx, "/network-interfaces/"+networkInterface.InterfaceID, networkInterface)
}

// StartInstance asks Firecracker to boot the configured microVM.
func (c *Client) StartInstance(ctx context.Context) error {
	return c.Put(ctx, "/actions", instanceAction{ActionType: "InstanceStart"})
}

// ConfigureAndStart performs the minimal ordered boot sequence.
func (c *Client) ConfigureAndStart(ctx context.Context, config BootConfig) error {
	if err := validateBootConfig(config); err != nil {
		return err
	}

	if err := c.ConfigureMachine(ctx, MachineConfig{
		VCPUCount: config.VCPUCount,
		MemoryMiB: config.MemoryMiB,
	}); err != nil {
		return fmt.Errorf("configure machine: %w", err)
	}
	if err := c.SetBootSource(ctx, BootSource{
		KernelImagePath: config.KernelImagePath,
		BootArgs:        config.BootArgs,
	}); err != nil {
		return fmt.Errorf("configure boot source: %w", err)
	}
	if err := c.PutDrive(ctx, Drive{
		ID:           rootDriveID,
		PathOnHost:   config.RootFSPath,
		IsRootDevice: true,
		IsReadOnly:   false,
	}); err != nil {
		return fmt.Errorf("configure root drive: %w", err)
	}
	if config.NetworkInterface != nil {
		if err := c.PutNetworkInterface(ctx, *config.NetworkInterface); err != nil {
			return fmt.Errorf("configure network interface: %w", err)
		}
	}
	if err := c.StartInstance(ctx); err != nil {
		return fmt.Errorf("start instance: %w", err)
	}

	return nil
}

func validateBootConfig(config BootConfig) error {
	if config.VCPUCount < 1 {
		return fmt.Errorf("%w: vCPU count must be at least 1", ErrInvalidConfiguration)
	}
	if config.MemoryMiB < 1 {
		return fmt.Errorf("%w: memory must be at least 1 MiB", ErrInvalidConfiguration)
	}
	if !filepath.IsAbs(config.KernelImagePath) {
		return fmt.Errorf("%w: kernel image must be an absolute path", ErrInvalidConfiguration)
	}
	if !filepath.IsAbs(config.RootFSPath) {
		return fmt.Errorf("%w: rootfs must be an absolute path", ErrInvalidConfiguration)
	}
	if strings.TrimSpace(config.BootArgs) == "" {
		return fmt.Errorf("%w: boot arguments are required", ErrInvalidConfiguration)
	}
	if config.NetworkInterface != nil {
		if err := validateNetworkInterface(*config.NetworkInterface); err != nil {
			return err
		}
	}
	return nil
}

func validateNetworkInterface(networkInterface NetworkInterface) error {
	if !resourceIDPattern.MatchString(networkInterface.InterfaceID) {
		return fmt.Errorf("%w: invalid network interface ID %q", ErrInvalidConfiguration, networkInterface.InterfaceID)
	}
	if !hostInterfaceNamePattern.MatchString(networkInterface.HostDeviceName) {
		return fmt.Errorf("%w: invalid host device name %q", ErrInvalidConfiguration, networkInterface.HostDeviceName)
	}
	guestMAC, err := net.ParseMAC(networkInterface.GuestMAC)
	if err != nil || len(guestMAC) != 6 {
		return fmt.Errorf("%w: invalid guest MAC address %q", ErrInvalidConfiguration, networkInterface.GuestMAC)
	}
	if guestMAC[0]&1 != 0 {
		return fmt.Errorf("%w: guest MAC address must be unicast", ErrInvalidConfiguration)
	}
	return nil
}
