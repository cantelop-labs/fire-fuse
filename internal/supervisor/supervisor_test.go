package supervisor

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os/exec"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/firecracker"
	"github.com/stepandel/fire-fuse/internal/microvm"
	"github.com/stepandel/fire-fuse/internal/network"
)

type fakeProcess struct {
	mu        sync.Mutex
	done      chan struct{}
	stopCalls int
	stopErr   error
	waitErr   error
	stayAlive bool
	onStop    func()
}

var discardRuntimeCheckpoint microvm.RuntimeCheckpoint = func(microvm.RuntimeOwnership) error {
	return nil
}

func newSupervisor(cfg config.Config, deps dependencies) *Supervisor {
	if deps.processIdentity == nil {
		deps.processIdentity = func(pid int) (microvm.ProcessIdentity, error) {
			return microvm.ProcessIdentity{
				PID:            pid,
				BootID:         "64f53e4c-a999-4d4a-a49f-a93c148fbb03",
				StartTimeTicks: 123,
			}, nil
		}
	}
	return newSupervisorWithDependencies(cfg, deps)
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan struct{})}
}

func (p *fakeProcess) PID() int { return 123 }

func (p *fakeProcess) Done() <-chan struct{} { return p.done }

func (p *fakeProcess) Wait() error {
	<-p.done
	return p.waitErr
}

func (p *fakeProcess) Stop(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopCalls++
	if p.onStop != nil {
		p.onStop()
	}
	if !p.stayAlive {
		select {
		case <-p.done:
		default:
			close(p.done)
		}
	}
	return p.stopErr
}

type fakeBootClient struct {
	bootConfig firecracker.BootConfig
	bootErr    error
	closed     bool
	onBoot     func()
}

func (c *fakeBootClient) ConfigureAndStart(_ context.Context, bootConfig firecracker.BootConfig) error {
	c.bootConfig = bootConfig
	if c.onBoot != nil {
		c.onBoot()
	}
	return c.bootErr
}

func (c *fakeBootClient) CloseIdleConnections() { c.closed = true }

func TestSupervisorStartAndStop(t *testing.T) {
	cfg := testConfig()
	machine := testMachine()
	process := newFakeProcess()
	client := &fakeBootClient{}
	var prepared bool
	var cleaned int
	var launched int
	var clientSocket string
	var allocated, tapCreated, forwardingApplied, forwardingRemoved, tapDeleted, released int
	var identityPID int
	var checkpoints []microvm.RuntimeOwnership
	processIdentity := microvm.ProcessIdentity{
		PID:            process.PID(),
		BootID:         "8f648680-7a89-4d7e-8d89-9bc9f919cb2d",
		StartTimeTicks: 456,
	}
	supervisor := newSupervisor(cfg, dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare: func(layout firecracker.JailLayout, kernel, rootfs string, uid, gid int) error {
			prepared = true
			if kernel != "/images/vmlinux" || rootfs != "/images/rootfs.ext4" {
				t.Errorf("profile assets = %q/%q", kernel, rootfs)
			}
			if uid != 1000 || gid != 1001 {
				t.Errorf("jail identity = %d:%d", uid, gid)
			}
			return nil
		},
		cleanup: func(firecracker.JailLayout) error { cleaned++; return nil },
		launch: func(context.Context, firecracker.JailLayout) (managedProcess, error) {
			launched++
			return process, nil
		},
		processIdentity: func(pid int) (microvm.ProcessIdentity, error) {
			identityPID = pid
			return processIdentity, nil
		},
		newClient: func(socket string) (bootClient, error) {
			clientSocket = socket
			return client, nil
		},
		network: &networkDependencies{
			allocate: func(vmID string) (network.Allocation, error) {
				allocated++
				if vmID != machine.ID {
					t.Errorf("allocate VM ID = %q, want %q", vmID, machine.ID)
				}
				return testAllocation(), nil
			},
			release: func(vmID string) error {
				released++
				return nil
			},
			createTAP: func(_ context.Context, vmID string, allocation network.Allocation, uid, gid int) (string, error) {
				tapCreated++
				if vmID != machine.ID || !reflect.DeepEqual(allocation, testAllocation()) {
					t.Errorf("create TAP input = %q/%#v", vmID, allocation)
				}
				if uid != cfg.JailerUID || gid != cfg.JailerGID {
					t.Errorf("TAP identity = %d:%d, want %d:%d", uid, gid, cfg.JailerUID, cfg.JailerGID)
				}
				return "ff0123456789abc", nil
			},
			deleteTAP: func(_ context.Context, vmID string) error {
				tapDeleted++
				return nil
			},
			applyForwarding: func(_ context.Context, tapName string, allocation network.Allocation) error {
				forwardingApplied++
				if tapName != "ff0123456789abc" || !reflect.DeepEqual(allocation, testAllocation()) {
					t.Errorf("apply forwarding input = %q/%#v", tapName, allocation)
				}
				return nil
			},
			removeForwarding: func(_ context.Context, tapName string, allocation network.Allocation) error {
				forwardingRemoved++
				return nil
			},
		},
	})

	runtime, err := supervisor.Start(context.Background(), machine, func(ownership microvm.RuntimeOwnership) error {
		checkpoints = append(checkpoints, ownership)
		return nil
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	networkAssignment := microvm.NetworkAssignment{
		GuestIP:   "172.16.0.2",
		GatewayIP: "172.16.0.1",
		Subnet:    "172.16.0.0/30",
		GuestMAC:  "02:fc:ac:10:00:02",
	}
	wantOwnership := microvm.RuntimeOwnership{
		JailPrepared:      true,
		AddressAllocated:  true,
		TAPCreated:        true,
		ForwardingApplied: true,
		TAPName:           "ff0123456789abc",
		Network:           networkAssignment,
		Process:           processIdentity,
	}
	wantRuntime := microvm.RuntimeInfo{
		Network:   networkAssignment,
		Ownership: wantOwnership,
	}
	if runtime != wantRuntime {
		t.Errorf("Start() runtime = %#v, want %#v", runtime, wantRuntime)
	}
	wantCheckpoints := []microvm.RuntimeOwnership{
		{JailPrepared: true},
		{
			JailPrepared:     true,
			AddressAllocated: true,
			Network:          networkAssignment,
		},
		{
			JailPrepared:     true,
			AddressAllocated: true,
			TAPCreated:       true,
			TAPName:          "ff0123456789abc",
			Network:          networkAssignment,
		},
		{
			JailPrepared:      true,
			AddressAllocated:  true,
			TAPCreated:        true,
			ForwardingApplied: true,
			TAPName:           "ff0123456789abc",
			Network:           networkAssignment,
		},
		wantOwnership,
	}
	if !reflect.DeepEqual(checkpoints, wantCheckpoints) {
		t.Errorf("runtime checkpoints = %#v, want %#v", checkpoints, wantCheckpoints)
	}
	if identityPID != process.PID() {
		t.Errorf("process identity PID = %d, want %d", identityPID, process.PID())
	}
	if !prepared || launched != 1 {
		t.Errorf("prepared = %t, launch count = %d", prepared, launched)
	}
	if clientSocket != "/runtime/firecracker/vm-test/root/run/firecracker.socket" {
		t.Errorf("client socket = %q", clientSocket)
	}
	wantBoot := firecracker.BootConfig{
		VCPUCount:       2,
		MemoryMiB:       512,
		KernelImagePath: "/vmlinux",
		RootFSPath:      "/rootfs.ext4",
		BootArgs: "console=ttyS0 reboot=k panic=1 " +
			"ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off",
		NetworkInterface: &firecracker.NetworkInterface{
			InterfaceID:    "eth0",
			GuestMAC:       "02:fc:ac:10:00:02",
			HostDeviceName: "ff0123456789abc",
		},
	}
	if !reflect.DeepEqual(client.bootConfig, wantBoot) {
		t.Errorf("boot config = %#v, want %#v", client.bootConfig, wantBoot)
	}
	if !client.closed {
		t.Error("API client idle connections were not closed")
	}
	if !supervisor.IsRunning(machine.ID) {
		t.Error("IsRunning() = false after successful start")
	}
	done, exists := supervisor.RuntimeDone(machine.ID)
	if !exists {
		t.Fatal("RuntimeDone() did not find started process")
	}
	select {
	case <-done:
		t.Fatal("RuntimeDone() was closed while process was running")
	default:
	}

	secondRuntime, err := supervisor.Start(context.Background(), machine, discardRuntimeCheckpoint)
	if err != nil {
		t.Fatalf("second Start() error = %v", err)
	}
	if secondRuntime != runtime {
		t.Errorf("second Start() runtime = %#v, want %#v", secondRuntime, runtime)
	}
	if launched != 1 {
		t.Errorf("second Start() launched another process; count = %d", launched)
	}
	var releaseCheckpoints []microvm.RuntimeOwnership
	if err := supervisor.Stop(context.Background(), machine, func(ownership microvm.RuntimeOwnership) error {
		releaseCheckpoints = append(releaseCheckpoints, ownership)
		return nil
	}); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	wantReleaseCheckpoints := []microvm.RuntimeOwnership{
		{
			JailPrepared:      true,
			AddressAllocated:  true,
			TAPCreated:        true,
			ForwardingApplied: true,
			TAPName:           "ff0123456789abc",
			Network:           networkAssignment,
		},
		{
			JailPrepared:     true,
			AddressAllocated: true,
			TAPCreated:       true,
			TAPName:          "ff0123456789abc",
			Network:          networkAssignment,
		},
		{
			JailPrepared:     true,
			AddressAllocated: true,
			Network:          networkAssignment,
		},
		{JailPrepared: true},
		{},
	}
	if !reflect.DeepEqual(releaseCheckpoints, wantReleaseCheckpoints) {
		t.Errorf("release checkpoints = %#v, want %#v", releaseCheckpoints, wantReleaseCheckpoints)
	}
	if process.stopCalls != 1 || cleaned != 1 || allocated != 1 || tapCreated != 1 ||
		forwardingApplied != 1 || forwardingRemoved != 1 || tapDeleted != 1 || released != 1 {
		t.Errorf(
			"lifecycle counts: stop=%d jail=%d allocate=%d createTAP=%d applyForwarding=%d removeForwarding=%d deleteTAP=%d release=%d, want all 1",
			process.stopCalls, cleaned, allocated, tapCreated, forwardingApplied, forwardingRemoved, tapDeleted, released,
		)
	}
	if supervisor.IsRunning(machine.ID) {
		t.Error("IsRunning() = true after stop")
	}
	select {
	case <-done:
	default:
		t.Error("RuntimeDone() remained open after stop")
	}
	if err := supervisor.Stop(context.Background(), machine, discardRuntimeCheckpoint); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if process.stopCalls != 1 || cleaned != 1 || forwardingRemoved != 1 || tapDeleted != 1 || released != 1 {
		t.Errorf("idempotent Stop changed lifecycle counts")
	}
}

func TestSupervisorDetectsUnexpectedProcessExit(t *testing.T) {
	process := newFakeProcess()
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return &fakeBootClient{}, nil },
	})

	if _, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	close(process.done)
	if supervisor.IsRunning(testMachine().ID) {
		t.Error("IsRunning() = true after unexpected process exit")
	}
	exit, exists := supervisor.RuntimeExit(testMachine().ID)
	if !exists {
		t.Fatal("RuntimeExit() did not find exited process")
	}
	if exit.PID != process.PID() || exit.ExitCode != 0 || exit.Signal != "" {
		t.Errorf("RuntimeExit() = %#v, want PID %d and exit code 0", exit, process.PID())
	}
}

func TestNewRuntimeExitClassifiesExitCodeAndSignal(t *testing.T) {
	exitCodeErr := exec.Command("sh", "-c", "exit 23").Run()
	exitCodeProcess := newFakeProcess()
	exitCodeProcess.waitErr = exitCodeErr
	close(exitCodeProcess.done)
	if exit := newRuntimeExit(exitCodeProcess); exit.ExitCode != 23 || exit.Signal != "" {
		t.Errorf("exit-code result = %#v, want exit code 23", exit)
	}

	signalErr := exec.Command("sh", "-c", "kill -TERM $$").Run()
	signalProcess := newFakeProcess()
	signalProcess.waitErr = signalErr
	close(signalProcess.done)
	if exit := newRuntimeExit(signalProcess); exit.Signal != syscall.SIGTERM.String() {
		t.Errorf("signal result = %#v, want signal %q", exit, syscall.SIGTERM.String())
	}
}

func TestSupervisorStartRollsBackBootFailure(t *testing.T) {
	wantErr := errors.New("boot rejected")
	process := newFakeProcess()
	client := &fakeBootClient{bootErr: wantErr}
	var operations []string
	process.onStop = func() { operations = append(operations, "stop process") }
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup: func(firecracker.JailLayout) error {
			operations = append(operations, "delete jail")
			return nil
		},
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return client, nil },
		network: &networkDependencies{
			allocate: func(string) (network.Allocation, error) {
				return testAllocation(), nil
			},
			release: func(string) error {
				operations = append(operations, "release address")
				return nil
			},
			createTAP: func(context.Context, string, network.Allocation, int, int) (string, error) {
				return "ff0123456789abc", nil
			},
			deleteTAP: func(context.Context, string) error {
				operations = append(operations, "delete TAP")
				return nil
			},
			applyForwarding: func(context.Context, string, network.Allocation) error { return nil },
			removeForwarding: func(context.Context, string, network.Allocation) error {
				operations = append(operations, "remove forwarding")
				return nil
			},
		},
	})

	_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want boot error", err)
	}
	wantOperations := []string{"stop process", "remove forwarding", "delete TAP", "release address", "delete jail"}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Errorf("rollback operations = %#v, want %#v", operations, wantOperations)
	}
	if !client.closed {
		t.Error("failed boot client was not closed")
	}
}

func TestSupervisorStartRollsBackTAPCreationFailure(t *testing.T) {
	wantErr := errors.New("TAP setup failed")
	var operations []string
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup: func(firecracker.JailLayout) error {
			operations = append(operations, "delete jail")
			return nil
		},
		launch: func(context.Context, firecracker.JailLayout) (managedProcess, error) {
			t.Fatal("launch called after TAP creation failed")
			return nil, nil
		},
		newClient: func(string) (bootClient, error) { return nil, nil },
		network: &networkDependencies{
			allocate: func(string) (network.Allocation, error) {
				return testAllocation(), nil
			},
			release: func(string) error {
				operations = append(operations, "release address")
				return nil
			},
			createTAP: func(context.Context, string, network.Allocation, int, int) (string, error) {
				return "", wantErr
			},
			deleteTAP: func(context.Context, string) error {
				operations = append(operations, "retry TAP deletion")
				return nil
			},
			applyForwarding:  func(context.Context, string, network.Allocation) error { return nil },
			removeForwarding: func(context.Context, string, network.Allocation) error { return nil },
		},
	})

	_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want TAP setup error", err)
	}
	wantOperations := []string{"retry TAP deletion", "release address", "delete jail"}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Errorf("rollback operations = %#v, want %#v", operations, wantOperations)
	}
}

func TestSupervisorStartRollsBackForwardingFailure(t *testing.T) {
	wantErr := errors.New("forwarding setup failed")
	var operations []string
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup: func(firecracker.JailLayout) error {
			operations = append(operations, "delete jail")
			return nil
		},
		launch: func(context.Context, firecracker.JailLayout) (managedProcess, error) {
			t.Fatal("launch called after forwarding setup failed")
			return nil, nil
		},
		newClient: func(string) (bootClient, error) { return nil, nil },
		network: &networkDependencies{
			allocate: func(string) (network.Allocation, error) { return testAllocation(), nil },
			release: func(string) error {
				operations = append(operations, "release address")
				return nil
			},
			createTAP: func(context.Context, string, network.Allocation, int, int) (string, error) {
				return "ff0123456789abc", nil
			},
			deleteTAP: func(context.Context, string) error {
				operations = append(operations, "delete TAP")
				return nil
			},
			applyForwarding: func(context.Context, string, network.Allocation) error { return wantErr },
			removeForwarding: func(context.Context, string, network.Allocation) error {
				operations = append(operations, "retry forwarding removal")
				return nil
			},
		},
	})

	_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want forwarding setup error", err)
	}
	wantOperations := []string{"retry forwarding removal", "delete TAP", "release address", "delete jail"}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Errorf("rollback operations = %#v, want %#v", operations, wantOperations)
	}
}

func TestSupervisorDoesNotDeleteTAPUntilForwardingIsRemoved(t *testing.T) {
	removeErr := errors.New("firewall busy")
	process := newFakeProcess()
	removeCalls := 0
	deleteCalls := 0
	releaseCalls := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return &fakeBootClient{}, nil },
		network: &networkDependencies{
			allocate: func(string) (network.Allocation, error) { return testAllocation(), nil },
			release: func(string) error {
				releaseCalls++
				return nil
			},
			createTAP: func(context.Context, string, network.Allocation, int, int) (string, error) {
				return "ff0123456789abc", nil
			},
			deleteTAP: func(context.Context, string) error {
				deleteCalls++
				return nil
			},
			applyForwarding: func(context.Context, string, network.Allocation) error { return nil },
			removeForwarding: func(context.Context, string, network.Allocation) error {
				removeCalls++
				if removeCalls == 1 {
					return removeErr
				}
				return nil
			},
		},
	})
	if _, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); !errors.Is(err, removeErr) {
		t.Fatalf("first Stop() error = %v, want forwarding removal error", err)
	}
	if deleteCalls != 0 || releaseCalls != 0 {
		t.Fatalf("delete/release calls = %d/%d while rules remain, want 0/0", deleteCalls, releaseCalls)
	}
	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if removeCalls != 2 || deleteCalls != 1 || releaseCalls != 1 {
		t.Errorf("remove/delete/release calls = %d/%d/%d, want 2/1/1", removeCalls, deleteCalls, releaseCalls)
	}
}

func TestSupervisorDoesNotReleaseAddressUntilTAPIsDeleted(t *testing.T) {
	deleteErr := errors.New("TAP busy")
	process := newFakeProcess()
	deleteCalls := 0
	releaseCalls := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return &fakeBootClient{}, nil },
		network: &networkDependencies{
			allocate: func(string) (network.Allocation, error) { return testAllocation(), nil },
			release: func(string) error {
				releaseCalls++
				return nil
			},
			createTAP: func(context.Context, string, network.Allocation, int, int) (string, error) {
				return "ff0123456789abc", nil
			},
			deleteTAP: func(context.Context, string) error {
				deleteCalls++
				if deleteCalls == 1 {
					return deleteErr
				}
				return nil
			},
			applyForwarding:  func(context.Context, string, network.Allocation) error { return nil },
			removeForwarding: func(context.Context, string, network.Allocation) error { return nil },
		},
	})
	if _, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); !errors.Is(err, deleteErr) {
		t.Fatalf("first Stop() error = %v, want TAP deletion error", err)
	}
	if releaseCalls != 0 {
		t.Fatalf("release calls = %d while TAP still exists, want 0", releaseCalls)
	}
	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if deleteCalls != 2 || releaseCalls != 1 {
		t.Errorf("delete/release calls = %d/%d, want 2/1", deleteCalls, releaseCalls)
	}
}

func TestSupervisorCleanupUsesConfiguredTimeout(t *testing.T) {
	cfg := testConfig()
	cfg.Timeouts.Cleanup = config.Duration(2 * time.Second)
	wantErr := errors.New("stop after observing cleanup context")
	supervisor := newSupervisor(cfg, dependencies{
		network: &networkDependencies{
			removeForwarding: func(ctx context.Context, _ string, _ network.Allocation) error {
				deadline, exists := ctx.Deadline()
				if !exists {
					t.Error("cleanup context has no deadline")
					return wantErr
				}
				remaining := time.Until(deadline)
				if remaining < time.Second || remaining > 3*time.Second {
					t.Errorf("cleanup deadline remaining = %s, want approximately 2s", remaining)
				}
				return wantErr
			},
		},
	})
	owned := &instance{
		network: &instanceNetwork{
			forwardingOwned: true,
			tapName:         "ff0000000000000",
			allocation:      testAllocation(),
		},
	}

	err := supervisor.cleanupInstance(
		context.Background(),
		"vm-test",
		owned,
		discardRuntimeCheckpoint,
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("cleanupInstance() error = %v, want observed cleanup error", err)
	}
}

func TestSupervisorCleanupRetriesAfterCheckpointFailure(t *testing.T) {
	checkpointErr := errors.New("state store unavailable")
	var removeCalls, deleteCalls, releaseCalls, cleanupCalls int
	supervisor := newSupervisor(testConfig(), dependencies{
		cleanup: func(firecracker.JailLayout) error {
			cleanupCalls++
			return nil
		},
		network: &networkDependencies{
			removeForwarding: func(context.Context, string, network.Allocation) error {
				removeCalls++
				return nil
			},
			deleteTAP: func(context.Context, string) error {
				deleteCalls++
				return nil
			},
			release: func(string) error {
				releaseCalls++
				return nil
			},
		},
	})
	owned := &instance{
		jailPrepared: true,
		network: &instanceNetwork{
			addressAllocated: true,
			tapOwned:         true,
			forwardingOwned:  true,
			tapName:          "ff0123456789abc",
			allocation:       testAllocation(),
		},
	}

	err := supervisor.cleanupInstance(
		context.Background(),
		testMachine().ID,
		owned,
		func(microvm.RuntimeOwnership) error { return checkpointErr },
	)
	if !errors.Is(err, checkpointErr) {
		t.Fatalf("first cleanup error = %v, want checkpoint error", err)
	}
	if removeCalls != 1 || deleteCalls != 0 || releaseCalls != 0 || cleanupCalls != 0 {
		t.Fatalf(
			"first cleanup calls remove/delete/release/jail = %d/%d/%d/%d, want 1/0/0/0",
			removeCalls, deleteCalls, releaseCalls, cleanupCalls,
		)
	}
	if !owned.network.forwardingOwned {
		t.Fatal("forwarding ownership was not restored after checkpoint failure")
	}

	if err := supervisor.cleanupInstance(
		context.Background(),
		testMachine().ID,
		owned,
		discardRuntimeCheckpoint,
	); err != nil {
		t.Fatalf("second cleanup error = %v", err)
	}
	if removeCalls != 2 || deleteCalls != 1 || releaseCalls != 1 || cleanupCalls != 1 {
		t.Errorf(
			"retry cleanup calls remove/delete/release/jail = %d/%d/%d/%d, want 2/1/1/1",
			removeCalls, deleteCalls, releaseCalls, cleanupCalls,
		)
	}
	if runtimeOwnership(owned) != (microvm.RuntimeOwnership{}) {
		t.Errorf("ownership after retry = %#v, want empty", runtimeOwnership(owned))
	}
}

func TestSupervisorRetainsFailedRollbackForStopRetry(t *testing.T) {
	bootErr := errors.New("boot rejected")
	cleanupErr := errors.New("filesystem busy")
	process := newFakeProcess()
	cleanupCalls := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup: func(firecracker.JailLayout) error {
			cleanupCalls++
			if cleanupCalls == 1 {
				return cleanupErr
			}
			return nil
		},
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return &fakeBootClient{bootErr: bootErr}, nil },
	})

	_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
	if !errors.Is(err, bootErr) || !errors.Is(err, cleanupErr) {
		t.Fatalf("Start() error = %v, want boot and cleanup errors", err)
	}
	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("Stop() retry error = %v", err)
	}
	if cleanupCalls != 2 {
		t.Errorf("cleanup calls = %d, want 2", cleanupCalls)
	}
}

func TestSupervisorStartDoesNotCleanupFailedPreparation(t *testing.T) {
	wantErr := errors.New("jail already exists")
	cleaned := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return wantErr },
		cleanup:   func(firecracker.JailLayout) error { cleaned++; return nil },
		launch: func(context.Context, firecracker.JailLayout) (managedProcess, error) {
			t.Fatal("launch called after preparation failure")
			return nil, nil
		},
		newClient: func(string) (bootClient, error) { return nil, nil },
	})

	if _, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint); !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want preparation error", err)
	}
	if cleaned != 0 {
		t.Errorf("cleanup called %d times for an unowned existing jail", cleaned)
	}
}

func TestSupervisorClassifiesUnknownProfile(t *testing.T) {
	machine := testMachine()
	machine.Profile = "missing"
	supervisor := newSupervisor(testConfig(), dependencies{})

	validateErr := supervisor.Validate(microvm.CreateSpec{Profile: machine.Profile})
	if !errors.Is(validateErr, microvm.ErrUnknownProfile) {
		t.Fatalf("Validate() error = %v, want microvm.ErrUnknownProfile", validateErr)
	}
	_, err := supervisor.Start(context.Background(), machine, discardRuntimeCheckpoint)
	if !errors.Is(err, microvm.ErrUnknownProfile) {
		t.Fatalf("Start() error = %v, want microvm.ErrUnknownProfile", err)
	}
	if !errors.Is(err, config.ErrProfileNotFound) {
		t.Errorf("Start() error = %v, want config.ErrProfileNotFound cause", err)
	}
}

func TestSupervisorStartRejectsProcessThatExitsDuringBoot(t *testing.T) {
	process := newFakeProcess()
	cleaned := 0
	client := &fakeBootClient{onBoot: func() { close(process.done) }}
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { cleaned++; return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return client, nil },
	})

	_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
	if !errors.Is(err, ErrProcessExitedDuringStart) {
		t.Fatalf("Start() error = %v, want ErrProcessExitedDuringStart", err)
	}
	if cleaned != 1 {
		t.Errorf("cleanup calls = %d, want 1", cleaned)
	}
}

func TestSupervisorConcurrentStartIsIdempotent(t *testing.T) {
	process := newFakeProcess()
	var mu sync.Mutex
	launches := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { return nil },
		launch: func(context.Context, firecracker.JailLayout) (managedProcess, error) {
			mu.Lock()
			launches++
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			return process, nil
		},
		newClient: func(string) (bootClient, error) { return &fakeBootClient{}, nil },
	})

	const callers = 20
	errorsByCaller := make(chan error, callers)
	for range callers {
		go func() {
			_, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint)
			errorsByCaller <- err
		}()
	}
	for range callers {
		if err := <-errorsByCaller; err != nil {
			t.Errorf("concurrent Start() error = %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if launches != 1 {
		t.Errorf("launches = %d, want 1", launches)
	}
}

func TestSupervisorStopDoesNotCleanupLiveProcess(t *testing.T) {
	wantErr := errors.New("could not stop")
	process := newFakeProcess()
	process.stopErr = wantErr
	process.stayAlive = true
	cleaned := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { cleaned++; return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return &fakeBootClient{}, nil },
	})
	if _, err := supervisor.Start(context.Background(), testMachine(), discardRuntimeCheckpoint); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := supervisor.Stop(context.Background(), testMachine(), discardRuntimeCheckpoint); !errors.Is(err, wantErr) {
		t.Fatalf("Stop() error = %v, want stop error", err)
	}
	if cleaned != 0 {
		t.Errorf("cleanup called %d times while process is alive", cleaned)
	}
}

func TestNewValidatesConfiguration(t *testing.T) {
	cfg := testConfig()
	cfg.JailerUID = 0
	if _, err := New(cfg, io.Discard); !errors.Is(err, config.ErrInvalid) {
		t.Fatalf("New() error = %v, want config.ErrInvalid", err)
	}
}

func TestLauncherConfigUsesConfiguredTimeouts(t *testing.T) {
	cfg := testConfig()
	cfg.Timeouts.APISocket = config.Duration(17 * time.Second)
	cfg.Timeouts.ShutdownGrace = config.Duration(19 * time.Second)
	cfg.Timeouts.ShutdownForce = config.Duration(23 * time.Second)

	launcher := newLauncherConfig(cfg, io.Discard)
	if launcher.SocketTimeout != 17*time.Second {
		t.Errorf("SocketTimeout = %s, want 17s", launcher.SocketTimeout)
	}
	if launcher.ShutdownGrace != 19*time.Second {
		t.Errorf("ShutdownGrace = %s, want 19s", launcher.ShutdownGrace)
	}
	if launcher.ShutdownForce != 23*time.Second {
		t.Errorf("ShutdownForce = %s, want 23s", launcher.ShutdownForce)
	}
}

func TestSupervisorStartDeadlineCause(t *testing.T) {
	tests := []struct {
		name               string
		startupTimeout     time.Duration
		newContext         func() context.Context
		wantCause          error
		wantStartupTimeout bool
	}{
		{
			name:               "configured startup timeout",
			startupTimeout:     time.Nanosecond,
			newContext:         context.Background,
			wantCause:          context.DeadlineExceeded,
			wantStartupTimeout: true,
		},
		{
			name:           "caller cancellation",
			startupTimeout: time.Hour,
			newContext: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantCause: context.Canceled,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Timeouts.Startup = config.Duration(test.startupTimeout)
			var cleaned int
			supervisor := newSupervisor(cfg, dependencies{
				newLayout: firecracker.NewJailLayout,
				prepare: func(firecracker.JailLayout, string, string, int, int) error {
					return nil
				},
				cleanup: func(firecracker.JailLayout) error {
					cleaned++
					return nil
				},
				launch: func(ctx context.Context, _ firecracker.JailLayout) (managedProcess, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			})

			_, err := supervisor.Start(test.newContext(), testMachine(), discardRuntimeCheckpoint)
			if !errors.Is(err, test.wantCause) {
				t.Errorf("Start() error = %v, want cause %v", err, test.wantCause)
			}
			if got := errors.Is(err, ErrStartupTimeout); got != test.wantStartupTimeout {
				t.Errorf("Start() ErrStartupTimeout = %v, want %v; error = %v", got, test.wantStartupTimeout, err)
			}
			if cleaned != 1 {
				t.Errorf("cleanup calls = %d, want 1", cleaned)
			}
		})
	}
}

func testConfig() config.Config {
	return config.Config{
		FirecrackerBin: "/usr/bin/firecracker",
		JailerBin:      "/usr/bin/jailer",
		JailerUID:      1000,
		JailerGID:      1001,
		RuntimeDir:     "/runtime",
		StateDB:        "/runtime/state.db",
		Network: config.NetworkConfig{
			IPBin:       "/usr/sbin/ip",
			IPTablesBin: "/usr/sbin/iptables",
			AddressPool: "172.16.0.0/16",
		},
		Limits: config.LimitsConfig{
			MaxVMs:              32,
			MaxTotalVCPUs:       32,
			MaxTotalMemoryMiB:   32768,
			MaxConcurrentStarts: 2,
		},
		Timeouts: config.TimeoutsConfig{
			Startup:         config.Duration(30 * time.Second),
			APISocket:       config.Duration(5 * time.Second),
			ShutdownGrace:   config.Duration(5 * time.Second),
			ShutdownForce:   config.Duration(5 * time.Second),
			Cleanup:         config.Duration(5 * time.Second),
			HTTPRequestRead: config.Duration(10 * time.Second),
			HTTPIdle:        config.Duration(30 * time.Second),
			ServerShutdown:  config.Duration(5 * time.Second),
		},
		Profiles: map[string]config.Profile{
			"ubuntu-24": {
				KernelImage: "/images/vmlinux",
				RootFSImage: "/images/rootfs.ext4",
				BootArgs:    "console=ttyS0 reboot=k panic=1",
			},
		},
	}
}

func testMachine() microvm.Machine {
	return microvm.Machine{
		ID:        "vm-test",
		Profile:   "ubuntu-24",
		VCPUs:     2,
		MemoryMiB: 512,
		State:     microvm.StateStarting,
	}
}

func testAllocation() network.Allocation {
	return network.Allocation{
		Subnet:   netip.MustParsePrefix("172.16.0.0/30"),
		HostIP:   netip.MustParseAddr("172.16.0.1"),
		GuestIP:  netip.MustParseAddr("172.16.0.2"),
		GuestMAC: "02:fc:ac:10:00:02",
	}
}
