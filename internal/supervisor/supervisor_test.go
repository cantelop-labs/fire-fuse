package supervisor

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/firecracker"
	"github.com/stepandel/fire-fuse/internal/microvm"
)

type fakeProcess struct {
	mu        sync.Mutex
	done      chan struct{}
	stopCalls int
	stopErr   error
	waitErr   error
	stayAlive bool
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
		newClient: func(socket string) (bootClient, error) {
			clientSocket = socket
			return client, nil
		},
	})

	if err := supervisor.Start(context.Background(), machine); err != nil {
		t.Fatalf("Start() error = %v", err)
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
		BootArgs:        "console=ttyS0 reboot=k panic=1",
	}
	if client.bootConfig != wantBoot {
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

	if err := supervisor.Start(context.Background(), machine); err != nil {
		t.Fatalf("second Start() error = %v", err)
	}
	if launched != 1 {
		t.Errorf("second Start() launched another process; count = %d", launched)
	}
	if err := supervisor.Stop(context.Background(), machine); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if process.stopCalls != 1 || cleaned != 1 {
		t.Errorf("stop calls = %d, cleanup calls = %d", process.stopCalls, cleaned)
	}
	if supervisor.IsRunning(machine.ID) {
		t.Error("IsRunning() = true after stop")
	}
	select {
	case <-done:
	default:
		t.Error("RuntimeDone() remained open after stop")
	}
	if err := supervisor.Stop(context.Background(), machine); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if process.stopCalls != 1 || cleaned != 1 {
		t.Errorf("idempotent Stop changed counts to %d/%d", process.stopCalls, cleaned)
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

	if err := supervisor.Start(context.Background(), testMachine()); err != nil {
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
	cleaned := 0
	supervisor := newSupervisor(testConfig(), dependencies{
		newLayout: firecracker.NewJailLayout,
		prepare:   func(firecracker.JailLayout, string, string, int, int) error { return nil },
		cleanup:   func(firecracker.JailLayout) error { cleaned++; return nil },
		launch:    func(context.Context, firecracker.JailLayout) (managedProcess, error) { return process, nil },
		newClient: func(string) (bootClient, error) { return client, nil },
	})

	err := supervisor.Start(context.Background(), testMachine())
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start() error = %v, want boot error", err)
	}
	if process.stopCalls != 1 || cleaned != 1 {
		t.Errorf("rollback stop/cleanup calls = %d/%d, want 1/1", process.stopCalls, cleaned)
	}
	if !client.closed {
		t.Error("failed boot client was not closed")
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

	err := supervisor.Start(context.Background(), testMachine())
	if !errors.Is(err, bootErr) || !errors.Is(err, cleanupErr) {
		t.Fatalf("Start() error = %v, want boot and cleanup errors", err)
	}
	if err := supervisor.Stop(context.Background(), testMachine()); err != nil {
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

	if err := supervisor.Start(context.Background(), testMachine()); !errors.Is(err, wantErr) {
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
	err := supervisor.Start(context.Background(), machine)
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

	err := supervisor.Start(context.Background(), testMachine())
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
			errorsByCaller <- supervisor.Start(context.Background(), testMachine())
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
	if err := supervisor.Start(context.Background(), testMachine()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := supervisor.Stop(context.Background(), testMachine()); !errors.Is(err, wantErr) {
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

func testConfig() config.Config {
	return config.Config{
		FirecrackerBin: "/usr/bin/firecracker",
		JailerBin:      "/usr/bin/jailer",
		JailerUID:      1000,
		JailerGID:      1001,
		RuntimeDir:     "/runtime",
		Network: config.NetworkConfig{
			IPBin:       "/usr/sbin/ip",
			AddressPool: "172.16.0.0/16",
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
