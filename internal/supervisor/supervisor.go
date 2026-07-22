// Package supervisor assembles Firecracker host operations into microVM lifecycle behavior.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/firecracker"
	"github.com/stepandel/fire-fuse/internal/microvm"
	"github.com/stepandel/fire-fuse/internal/network"
)

const (
	rollbackStopTimeout = 5 * time.Second
	guestInterfaceID    = "eth0"
)

var (
	ErrProcessExitedDuringStart = errors.New("Firecracker process exited during startup")
	ErrStartupTimeout           = errors.New("microVM startup timed out")
	ErrOrphanedResources        = errors.New("orphaned fire-fuse resources detected")
)

type managedProcess interface {
	PID() int
	Done() <-chan struct{}
	Wait() error
	Stop(context.Context) error
}

type bootClient interface {
	ConfigureAndStart(context.Context, firecracker.BootConfig) error
	CloseIdleConnections()
}

type dependencies struct {
	newLayout        func(string, string, string) (firecracker.JailLayout, error)
	prepare          func(firecracker.JailLayout, string, string, int, int) error
	cleanup          func(firecracker.JailLayout) error
	launch           func(context.Context, firecracker.JailLayout) (managedProcess, error)
	processIdentity  func(int) (microvm.ProcessIdentity, error)
	terminateProcess func(context.Context, microvm.ProcessIdentity, time.Duration, time.Duration) (processTerminationResult, error)
	readJailRoot     func(string) ([]os.DirEntry, error)
	listInterfaces   func() ([]net.Interface, error)
	readTAPAlias     func(string) (string, error)
	listFirewall     func(context.Context) ([]network.OwnedFirewallRule, error)
	newClient        func(string) (bootClient, error)
	network          *networkDependencies
}

type networkDependencies struct {
	allocate         func(string) (network.Allocation, error)
	release          func(string) error
	createTAP        func(context.Context, string, network.Allocation, int, int) (string, error)
	deleteTAP        func(context.Context, string) error
	applyForwarding  func(context.Context, string, network.Allocation) error
	removeForwarding func(context.Context, string, network.Allocation) error
}

type instanceNetwork struct {
	addressAllocated bool
	tapOwned         bool
	forwardingOwned  bool
	tapName          string
	allocation       network.Allocation
}

type instance struct {
	layout          firecracker.JailLayout
	jailPrepared    bool
	process         managedProcess
	processIdentity microvm.ProcessIdentity
	network         *instanceNetwork
}

type operationSlot struct {
	mu       sync.Mutex
	instance *instance
}

// Supervisor owns the process and jail resources for configured microVMs.
type Supervisor struct {
	config config.Config
	deps   dependencies

	slotsMu sync.Mutex
	slots   map[string]*operationSlot
}

var _ microvm.Supervisor = (*Supervisor)(nil)

// New constructs a production Firecracker supervisor.
func New(cfg config.Config, output io.Writer) (*Supervisor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	launcher, err := firecracker.NewLauncher(newLauncherConfig(cfg, output))
	if err != nil {
		return nil, err
	}
	allocator, err := network.NewAddressAllocator(cfg.Network.AddressPool)
	if err != nil {
		return nil, err
	}
	tapManager, err := network.NewTAPManager(cfg.Network.IPBin)
	if err != nil {
		return nil, err
	}
	forwardingManager, err := network.NewForwardingManager(cfg.Network.IPTablesBin)
	if err != nil {
		return nil, err
	}

	return newSupervisorWithDependencies(cfg, dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare: func(layout firecracker.JailLayout, kernel, rootfs string, uid, gid int) error {
			return layout.PrepareAssets(kernel, rootfs, uid, gid)
		},
		cleanup: func(layout firecracker.JailLayout) error {
			return layout.Cleanup()
		},
		launch: func(ctx context.Context, layout firecracker.JailLayout) (managedProcess, error) {
			return launcher.Start(ctx, layout)
		},
		processIdentity:  readLinuxProcessIdentity,
		terminateProcess: terminateVerifiedLinuxProcess,
		readJailRoot:     os.ReadDir,
		listInterfaces:   net.Interfaces,
		readTAPAlias:     network.ReadTAPAlias,
		listFirewall:     forwardingManager.ListOwnedRules,
		newClient: func(socketPath string) (bootClient, error) {
			return firecracker.NewClient(socketPath)
		},
		network: &networkDependencies{
			allocate: allocator.Allocate,
			release:  allocator.Release,
			createTAP: func(ctx context.Context, vmID string, allocation network.Allocation, uid, gid int) (string, error) {
				hostAddress := netip.PrefixFrom(allocation.HostIP, allocation.Subnet.Bits())
				return tapManager.Create(ctx, vmID, hostAddress, uid, gid)
			},
			deleteTAP:        tapManager.Delete,
			applyForwarding:  forwardingManager.Apply,
			removeForwarding: forwardingManager.Remove,
		},
	}), nil
}

func newLauncherConfig(cfg config.Config, output io.Writer) firecracker.LauncherConfig {
	return firecracker.LauncherConfig{
		JailerBin:      cfg.JailerBin,
		FirecrackerBin: cfg.FirecrackerBin,
		UID:            cfg.JailerUID,
		GID:            cfg.JailerGID,
		SocketTimeout:  time.Duration(cfg.Timeouts.APISocket),
		ShutdownGrace:  time.Duration(cfg.Timeouts.ShutdownGrace),
		ShutdownForce:  time.Duration(cfg.Timeouts.ShutdownForce),
		Output:         output,
	}
}

func newSupervisorWithDependencies(cfg config.Config, deps dependencies) *Supervisor {
	return &Supervisor{
		config: cfg,
		deps:   deps,
		slots:  make(map[string]*operationSlot),
	}
}

// Validate checks caller-selected settings before lifecycle state is recorded.
func (s *Supervisor) Validate(spec microvm.CreateSpec) error {
	_, err := s.config.GetProfile(spec.Profile)
	return classifyProfileError(err)
}

// CheckForOrphans identifies resources in fire-fuse's reserved namespaces that
// have no durable owner. It never mutates or deletes the discovered resources.
func (s *Supervisor) CheckForOrphans(machines []microvm.Machine) error {
	if s.deps.readJailRoot == nil || s.deps.listInterfaces == nil ||
		s.deps.readTAPAlias == nil || s.deps.listFirewall == nil {
		return errors.New("inspect orphaned resources: inventory dependencies are unavailable")
	}

	expectedJails := make(map[string]struct{})
	expectedTAPs := make(map[string]string)
	expectedFirewall := make(map[string]struct{})
	jailRoot := filepath.Join(s.config.RuntimeDir, filepath.Base(s.config.FirecrackerBin))
	for _, machine := range machines {
		if err := machine.Runtime.Validate(); err != nil {
			return fmt.Errorf("validate runtime ownership for orphan detection: %w", err)
		}
		if machine.Runtime.JailPrepared {
			if err := firecracker.ValidateVMID(machine.ID); err != nil {
				return fmt.Errorf("derive owned jail for orphan detection: %w", err)
			}
			expectedJails[machine.ID] = struct{}{}
		}
		if machine.Runtime.TAPCreated {
			tapName, err := network.TAPName(machine.ID)
			if err != nil {
				return fmt.Errorf("derive owned TAP name for orphan detection: %w", err)
			}
			if machine.Runtime.TAPName != tapName {
				return fmt.Errorf(
					"validate TAP ownership for orphan detection: persisted name %q does not match %q",
					machine.Runtime.TAPName,
					tapName,
				)
			}
			alias, err := network.TAPAlias(machine.ID)
			if err != nil {
				return fmt.Errorf("derive owned TAP alias for orphan detection: %w", err)
			}
			expectedTAPs[tapName] = alias
		}
		if machine.Runtime.ForwardingApplied {
			expectedFirewall[network.FirewallOwnershipComment(machine.Runtime.TAPName)] = struct{}{}
		}
	}

	var orphanJails []string
	entries, err := s.deps.readJailRoot(jailRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inventory fire-fuse jail root: %w", err)
	}
	for _, entry := range entries {
		_, expected := expectedJails[entry.Name()]
		safeDirectory := entry.IsDir() && entry.Type()&os.ModeSymlink == 0
		validManifest := false
		if safeDirectory {
			layout, layoutErr := firecracker.NewJailLayout(
				s.config.RuntimeDir,
				s.config.FirecrackerBin,
				entry.Name(),
			)
			validManifest = layoutErr == nil && layout.ValidateRuntimeManifest() == nil
		}
		if !expected || !safeDirectory || !validManifest {
			orphanJails = append(orphanJails, filepath.Join(jailRoot, entry.Name()))
		}
	}

	interfaces, err := s.deps.listInterfaces()
	if err != nil {
		return fmt.Errorf("inventory host network interfaces: %w", err)
	}
	var orphanTAPs []string
	for _, hostInterface := range interfaces {
		if !network.IsManagedTAPName(hostInterface.Name) {
			continue
		}
		alias, err := s.deps.readTAPAlias(hostInterface.Name)
		if err != nil {
			return fmt.Errorf("inventory TAP %s ownership alias: %w", hostInterface.Name, err)
		}
		expectedAlias, expected := expectedTAPs[hostInterface.Name]
		if expected && alias == expectedAlias {
			continue
		}
		classification := "ambiguous"
		if !expected && network.ValidateTAPOwnership(hostInterface.Name, alias) == nil {
			classification = "owned-orphan"
		}
		orphanTAPs = append(orphanTAPs, fmt.Sprintf("%s(alias=%q,%s)", hostInterface.Name, alias, classification))
	}
	firewallRules, err := s.deps.listFirewall(context.Background())
	if err != nil {
		return fmt.Errorf("inventory fire-fuse firewall rules: %w", err)
	}
	var orphanFirewall []string
	for _, rule := range firewallRules {
		if _, expected := expectedFirewall[rule.Comment]; !expected {
			orphanFirewall = append(orphanFirewall, fmt.Sprintf("%s/%s:%s", rule.Table, rule.Chain, rule.Comment))
		}
	}

	if len(orphanJails) == 0 && len(orphanTAPs) == 0 && len(orphanFirewall) == 0 {
		return nil
	}
	sort.Strings(orphanJails)
	sort.Strings(orphanTAPs)
	sort.Strings(orphanFirewall)
	return fmt.Errorf(
		"%w: jail paths [%s]; TAP names [%s]; firewall rules [%s]",
		ErrOrphanedResources,
		strings.Join(orphanJails, ", "),
		strings.Join(orphanTAPs, ", "),
		strings.Join(orphanFirewall, ", "),
	)
}

// Recover safely releases host resources recorded by a previous fire-fuse
// process. The caller must first move the persisted lifecycle state to stopping.
func (s *Supervisor) Recover(
	ctx context.Context,
	machine microvm.Machine,
	checkpoint microvm.RuntimeCheckpoint,
) error {
	ownership := machine.Runtime
	if ownership == (microvm.RuntimeOwnership{}) {
		return nil
	}
	if machine.State != microvm.StateStopping {
		return fmt.Errorf("recover runtime ownership: machine state is %s, want stopping", machine.State)
	}
	if err := ownership.Validate(); err != nil {
		return fmt.Errorf("validate recovered runtime ownership: %w", err)
	}

	layout, err := s.deps.newLayout(s.config.RuntimeDir, s.config.FirecrackerBin, machine.ID)
	if err != nil {
		return fmt.Errorf("derive recovered Firecracker jail layout: %w", err)
	}
	owned := &instance{
		layout:          layout,
		jailPrepared:    ownership.JailPrepared,
		processIdentity: ownership.Process,
	}
	if ownership.AddressAllocated {
		if s.deps.network == nil {
			return errors.New("recover network ownership: network dependencies are unavailable")
		}
		allocation, err := recoveredNetworkAllocation(ownership.Network, s.config.Network.AddressPool)
		if err != nil {
			return err
		}
		if ownership.TAPCreated {
			expectedTAPName, err := network.TAPName(machine.ID)
			if err != nil {
				return fmt.Errorf("derive recovered TAP name: %w", err)
			}
			if ownership.TAPName != expectedTAPName {
				return fmt.Errorf(
					"recover TAP ownership: persisted name %q does not match derived name %q",
					ownership.TAPName,
					expectedTAPName,
				)
			}
		}
		owned.network = &instanceNetwork{
			addressAllocated: ownership.AddressAllocated,
			tapOwned:         ownership.TAPCreated,
			forwardingOwned:  ownership.ForwardingApplied,
			tapName:          ownership.TAPName,
			allocation:       allocation,
		}
	}

	if owned.processIdentity != (microvm.ProcessIdentity{}) {
		if s.deps.terminateProcess == nil {
			return errors.New("recover Firecracker process: pidfd termination is unavailable")
		}
		if _, err := s.deps.terminateProcess(
			ctx,
			owned.processIdentity,
			time.Duration(s.config.Timeouts.ShutdownGrace),
			time.Duration(s.config.Timeouts.ShutdownForce),
		); err != nil {
			return fmt.Errorf("terminate recovered Firecracker process: %w", err)
		}
		identity := owned.processIdentity
		owned.processIdentity = microvm.ProcessIdentity{}
		if err := checkpointOwnership(checkpoint, owned, "recovering the Firecracker process"); err != nil {
			owned.processIdentity = identity
			return err
		}
	}

	if err := s.cleanupInstance(ctx, machine.ID, owned, checkpoint); err != nil {
		return fmt.Errorf("clean up recovered Firecracker runtime: %w", err)
	}
	return nil
}

func recoveredNetworkAllocation(
	assignment microvm.NetworkAssignment,
	configuredPool string,
) (network.Allocation, error) {
	subnet, subnetErr := netip.ParsePrefix(assignment.Subnet)
	hostIP, hostErr := netip.ParseAddr(assignment.GatewayIP)
	guestIP, guestErr := netip.ParseAddr(assignment.GuestIP)
	if subnetErr != nil || hostErr != nil || guestErr != nil {
		return network.Allocation{}, errors.New("parse recovered network assignment")
	}
	pool, err := netip.ParsePrefix(configuredPool)
	if err != nil {
		return network.Allocation{}, fmt.Errorf("parse configured network pool for recovery: %w", err)
	}
	lastAddress := guestIP.Next()
	if !pool.Contains(subnet.Addr()) || !pool.Contains(lastAddress) {
		return network.Allocation{}, fmt.Errorf(
			"recover network assignment: subnet %s is outside configured pool %s",
			subnet,
			pool,
		)
	}
	return network.Allocation{
		Subnet:   subnet,
		HostIP:   hostIP,
		GuestIP:  guestIP,
		GuestMAC: assignment.GuestMAC,
	}, nil
}

// Start prepares, launches, configures, and registers one Firecracker microVM.
func (s *Supervisor) Start(
	ctx context.Context,
	machine microvm.Machine,
	checkpoint microvm.RuntimeCheckpoint,
) (microvm.RuntimeInfo, error) {
	startupCtx, cancel := context.WithTimeoutCause(
		ctx,
		time.Duration(s.config.Timeouts.Startup),
		ErrStartupTimeout,
	)
	defer cancel()

	runtime, err := s.start(startupCtx, machine, checkpoint)
	if err != nil && errors.Is(context.Cause(startupCtx), ErrStartupTimeout) {
		return runtime, errors.Join(ErrStartupTimeout, err)
	}
	return runtime, err
}

func (s *Supervisor) start(
	ctx context.Context,
	machine microvm.Machine,
	checkpoint microvm.RuntimeCheckpoint,
) (microvm.RuntimeInfo, error) {
	slot := s.slotFor(machine.ID)
	slot.mu.Lock()
	defer slot.mu.Unlock()

	if slot.instance != nil {
		if slot.instance.process != nil && !processExited(slot.instance.process) {
			if err := checkpointOwnership(checkpoint, slot.instance, "finding an existing runtime"); err != nil {
				return microvm.RuntimeInfo{}, err
			}
			return runtimeInfo(slot.instance), nil
		}
		if slot.instance.processIdentity != (microvm.ProcessIdentity{}) {
			identity := slot.instance.processIdentity
			slot.instance.processIdentity = microvm.ProcessIdentity{}
			if err := checkpointOwnership(checkpoint, slot.instance, "observing an exited Firecracker process"); err != nil {
				slot.instance.processIdentity = identity
				return microvm.RuntimeInfo{}, err
			}
		}
		if err := s.cleanupInstance(context.Background(), machine.ID, slot.instance, checkpoint); err != nil {
			return microvm.RuntimeInfo{}, fmt.Errorf("clean up exited microVM before restart: %w", err)
		}
		slot.instance = nil
	}

	profile, err := s.config.GetProfile(machine.Profile)
	if err != nil {
		return microvm.RuntimeInfo{}, classifyProfileError(err)
	}
	layout, err := s.deps.newLayout(s.config.RuntimeDir, s.config.FirecrackerBin, machine.ID)
	if err != nil {
		return microvm.RuntimeInfo{}, fmt.Errorf("derive Firecracker jail layout: %w", err)
	}
	if err := s.deps.prepare(
		layout,
		profile.KernelImage,
		profile.RootFSImage,
		s.config.JailerUID,
		s.config.JailerGID,
	); err != nil {
		return microvm.RuntimeInfo{}, fmt.Errorf("prepare Firecracker jail: %w", err)
	}

	owned := &instance{layout: layout, jailPrepared: true}
	if err := checkpointOwnership(checkpoint, owned, "preparing the jail"); err != nil {
		return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, err)
	}
	var networkInterface *firecracker.NetworkInterface
	bootArgs := profile.BootArgs
	if s.deps.network != nil {
		allocation, err := s.deps.network.allocate(machine.ID)
		if err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, fmt.Errorf("allocate network addresses: %w", err))
		}
		owned.network = &instanceNetwork{
			addressAllocated: true,
			allocation:       allocation,
		}
		if err := checkpointOwnership(checkpoint, owned, "allocating network addresses"); err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, err)
		}
		kernelIPArgument, err := network.KernelIPArgument(allocation, guestInterfaceID)
		if err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, fmt.Errorf("build guest network boot argument: %w", err))
		}
		bootArgs += " " + kernelIPArgument
		owned.network.tapOwned = true
		tapName, err := s.deps.network.createTAP(
			ctx,
			machine.ID,
			allocation,
			s.config.JailerUID,
			s.config.JailerGID,
		)
		if err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, fmt.Errorf("create TAP device: %w", err))
		}
		owned.network.tapName = tapName
		if err := checkpointOwnership(checkpoint, owned, "creating the TAP device"); err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, err)
		}
		owned.network.forwardingOwned = true
		if err := s.deps.network.applyForwarding(ctx, tapName, allocation); err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, fmt.Errorf("apply network forwarding: %w", err))
		}
		if err := checkpointOwnership(checkpoint, owned, "applying network forwarding"); err != nil {
			return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, err)
		}
		networkInterface = &firecracker.NetworkInterface{
			InterfaceID:    guestInterfaceID,
			GuestMAC:       allocation.GuestMAC,
			HostDeviceName: tapName,
		}
	}

	process, err := s.deps.launch(ctx, layout)
	if err != nil {
		return microvm.RuntimeInfo{}, s.cleanupStartFailure(slot, machine.ID, owned, checkpoint, fmt.Errorf("launch Firecracker: %w", err))
	}
	owned.process = process
	identity, err := s.deps.processIdentity(process.PID())
	if err != nil {
		return microvm.RuntimeInfo{}, s.rollback(slot, machine.ID, owned, checkpoint, fmt.Errorf("capture Firecracker process identity: %w", err))
	}
	owned.processIdentity = identity
	if err := checkpointOwnership(checkpoint, owned, "launching the Firecracker process"); err != nil {
		return microvm.RuntimeInfo{}, s.rollback(slot, machine.ID, owned, checkpoint, err)
	}
	client, err := s.deps.newClient(layout.HostAPISocket)
	if err != nil {
		return microvm.RuntimeInfo{}, s.rollback(slot, machine.ID, owned, checkpoint, fmt.Errorf("create Firecracker API client: %w", err))
	}

	bootErr := client.ConfigureAndStart(ctx, firecracker.BootConfig{
		VCPUCount:        machine.VCPUs,
		MemoryMiB:        machine.MemoryMiB,
		KernelImagePath:  layout.JailedKernel,
		RootFSPath:       layout.JailedRootFS,
		BootArgs:         bootArgs,
		NetworkInterface: networkInterface,
	})
	client.CloseIdleConnections()
	if bootErr != nil {
		return microvm.RuntimeInfo{}, s.rollback(slot, machine.ID, owned, checkpoint, fmt.Errorf("configure and start Firecracker: %w", bootErr))
	}
	if processExited(process) {
		return microvm.RuntimeInfo{}, s.rollback(slot, machine.ID, owned, checkpoint, ErrProcessExitedDuringStart)
	}

	slot.instance = owned
	return runtimeInfo(owned), nil
}

func runtimeInfo(owned *instance) microvm.RuntimeInfo {
	if owned == nil {
		return microvm.RuntimeInfo{}
	}
	return microvm.RuntimeInfo{
		Network:   networkAssignment(owned.network),
		Ownership: runtimeOwnership(owned),
	}
}

func runtimeOwnership(owned *instance) microvm.RuntimeOwnership {
	if owned == nil {
		return microvm.RuntimeOwnership{}
	}
	ownership := microvm.RuntimeOwnership{
		JailPrepared: owned.jailPrepared,
		Process:      owned.processIdentity,
	}
	if owned.network != nil {
		ownership.AddressAllocated = owned.network.addressAllocated
		ownership.TAPCreated = owned.network.tapOwned
		ownership.ForwardingApplied = owned.network.forwardingOwned
		ownership.TAPName = owned.network.tapName
		if owned.network.addressAllocated {
			ownership.Network = networkAssignment(owned.network)
		}
	}
	return ownership
}

func networkAssignment(owned *instanceNetwork) microvm.NetworkAssignment {
	if owned == nil || !owned.addressAllocated {
		return microvm.NetworkAssignment{}
	}
	allocation := owned.allocation
	return microvm.NetworkAssignment{
		GuestIP:   allocation.GuestIP.String(),
		GatewayIP: allocation.HostIP.String(),
		Subnet:    allocation.Subnet.String(),
		GuestMAC:  allocation.GuestMAC,
	}
}

func checkpointOwnership(
	checkpoint microvm.RuntimeCheckpoint,
	owned *instance,
	action string,
) error {
	if checkpoint == nil {
		return errors.New("checkpoint runtime ownership: callback is nil")
	}
	if err := checkpoint(runtimeOwnership(owned)); err != nil {
		return fmt.Errorf("checkpoint runtime ownership after %s: %w", action, err)
	}
	return nil
}

func classifyProfileError(err error) error {
	if errors.Is(err, config.ErrProfileNotFound) {
		return errors.Join(microvm.ErrUnknownProfile, err)
	}
	return err
}

// Stop terminates a tracked process and releases its network and jail resources.
func (s *Supervisor) Stop(
	ctx context.Context,
	machine microvm.Machine,
	checkpoint microvm.RuntimeCheckpoint,
) error {
	slot := s.slotFor(machine.ID)
	slot.mu.Lock()
	defer slot.mu.Unlock()

	if slot.instance == nil {
		return nil
	}
	var stopErr error
	if slot.instance.process != nil && !processExited(slot.instance.process) {
		stopErr = slot.instance.process.Stop(ctx)
		if !processExited(slot.instance.process) {
			return stopErr
		}
	}
	if slot.instance.processIdentity != (microvm.ProcessIdentity{}) {
		identity := slot.instance.processIdentity
		slot.instance.processIdentity = microvm.ProcessIdentity{}
		if err := checkpointOwnership(checkpoint, slot.instance, "stopping the Firecracker process"); err != nil {
			slot.instance.processIdentity = identity
			return errors.Join(wrapStopError(stopErr), err)
		}
	}
	cleanupErr := s.cleanupInstance(ctx, machine.ID, slot.instance, checkpoint)
	if cleanupErr == nil {
		slot.instance = nil
	}
	return errors.Join(
		wrapStopError(stopErr),
		cleanupErr,
	)
}

// IsRunning reports whether an ID has a tracked process that has not exited.
func (s *Supervisor) IsRunning(id string) bool {
	s.slotsMu.Lock()
	slot, exists := s.slots[id]
	s.slotsMu.Unlock()
	if !exists {
		return false
	}

	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.instance != nil &&
		slot.instance.process != nil &&
		!processExited(slot.instance.process)
}

// RuntimeDone returns the completion signal for a tracked process.
func (s *Supervisor) RuntimeDone(id string) (<-chan struct{}, bool) {
	s.slotsMu.Lock()
	slot, exists := s.slots[id]
	s.slotsMu.Unlock()
	if !exists {
		return nil, false
	}

	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.instance == nil || slot.instance.process == nil {
		return nil, false
	}
	return slot.instance.process.Done(), true
}

// RuntimeExit returns sanitized exit information for a completed process.
func (s *Supervisor) RuntimeExit(id string) (microvm.RuntimeExit, bool) {
	s.slotsMu.Lock()
	slot, exists := s.slots[id]
	s.slotsMu.Unlock()
	if !exists {
		return microvm.RuntimeExit{}, false
	}

	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.instance == nil || slot.instance.process == nil || !processExited(slot.instance.process) {
		return microvm.RuntimeExit{}, false
	}
	return newRuntimeExit(slot.instance.process), true
}

func newRuntimeExit(process managedProcess) microvm.RuntimeExit {
	exit := microvm.RuntimeExit{PID: process.PID()}
	err := process.Wait()
	if err == nil {
		return exit
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		exit.ExitCode = -1
		return exit
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		exit.Signal = status.Signal().String()
		return exit
	}
	exit.ExitCode = exitErr.ExitCode()
	return exit
}

func (s *Supervisor) rollback(
	slot *operationSlot,
	vmID string,
	owned *instance,
	checkpoint microvm.RuntimeCheckpoint,
	cause error,
) error {
	stopCtx, cancel := context.WithTimeout(context.Background(), rollbackStopTimeout)
	defer cancel()
	stopErr := owned.process.Stop(stopCtx)
	if !processExited(owned.process) {
		slot.instance = owned
		return errors.Join(cause, wrapStopError(stopErr))
	}
	identity := owned.processIdentity
	owned.processIdentity = microvm.ProcessIdentity{}
	if checkpointErr := checkpointOwnership(checkpoint, owned, "stopping the Firecracker process"); checkpointErr != nil {
		owned.processIdentity = identity
		slot.instance = owned
		return errors.Join(cause, wrapStopError(stopErr), checkpointErr)
	}
	cleanupErr := s.cleanupInstance(stopCtx, vmID, owned, checkpoint)
	if cleanupErr != nil {
		slot.instance = owned
	}
	return errors.Join(cause, wrapStopError(stopErr), cleanupErr)
}

func (s *Supervisor) cleanupStartFailure(
	slot *operationSlot,
	vmID string,
	owned *instance,
	checkpoint microvm.RuntimeCheckpoint,
	cause error,
) error {
	cleanupErr := s.cleanupInstance(context.Background(), vmID, owned, checkpoint)
	if cleanupErr != nil {
		slot.instance = owned
	}
	return errors.Join(cause, cleanupErr)
}

func (s *Supervisor) cleanupInstance(
	ctx context.Context,
	vmID string,
	owned *instance,
	checkpoint microvm.RuntimeCheckpoint,
) error {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		time.Duration(s.config.Timeouts.Cleanup),
	)
	defer cancel()

	if owned.network != nil && s.deps.network != nil {
		if owned.network.forwardingOwned {
			if err := s.deps.network.removeForwarding(
				cleanupCtx,
				owned.network.tapName,
				owned.network.allocation,
			); err != nil {
				return wrapRemoveForwardingError(err)
			}
			owned.network.forwardingOwned = false
			if err := checkpointOwnership(checkpoint, owned, "removing network forwarding"); err != nil {
				owned.network.forwardingOwned = true
				return err
			}
		}
		if owned.network.tapOwned {
			if err := s.deps.network.deleteTAP(cleanupCtx, vmID); err != nil {
				return wrapDeleteTAPError(err)
			}
			tapName := owned.network.tapName
			owned.network.tapOwned = false
			owned.network.tapName = ""
			if err := checkpointOwnership(checkpoint, owned, "deleting the TAP device"); err != nil {
				owned.network.tapOwned = true
				owned.network.tapName = tapName
				return err
			}
		}
		if owned.network.addressAllocated {
			if err := s.deps.network.release(vmID); err != nil {
				return wrapReleaseAddressError(err)
			}
			owned.network.addressAllocated = false
			if err := checkpointOwnership(checkpoint, owned, "releasing network addresses"); err != nil {
				owned.network.addressAllocated = true
				return err
			}
		}
	}
	if owned.jailPrepared {
		if err := s.deps.cleanup(owned.layout); err != nil {
			return wrapCleanupError(err)
		}
		owned.jailPrepared = false
		if err := checkpointOwnership(checkpoint, owned, "cleaning up the Firecracker jail"); err != nil {
			owned.jailPrepared = true
			return err
		}
	}
	return nil
}

func (s *Supervisor) slotFor(id string) *operationSlot {
	s.slotsMu.Lock()
	defer s.slotsMu.Unlock()

	slot, exists := s.slots[id]
	if !exists {
		slot = &operationSlot{}
		s.slots[id] = slot
	}
	return slot
}

func processExited(process managedProcess) bool {
	select {
	case <-process.Done():
		return true
	default:
		return false
	}
}

func wrapStopError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("stop Firecracker process: %w", err)
}

func wrapCleanupError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("clean up Firecracker jail: %w", err)
}

func wrapDeleteTAPError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("delete TAP device: %w", err)
}

func wrapReleaseAddressError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("release network addresses: %w", err)
}

func wrapRemoveForwardingError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("remove network forwarding: %w", err)
}
