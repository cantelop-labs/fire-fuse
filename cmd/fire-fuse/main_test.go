package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
)

func TestValidateListenAddressAcceptsLoopbackIPs(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1:8080",
		"127.255.255.254:1",
		"[::1]:8080",
		"[::ffff:127.0.0.1]:8080",
	} {
		t.Run(address, func(t *testing.T) {
			if err := validateListenAddress(address); err != nil {
				t.Errorf("validateListenAddress(%q) error = %v", address, err)
			}
		})
	}
}

func TestValidateListenAddressRejectsRemoteOrAmbiguousEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		address string
	}{
		{name: "IPv4 wildcard", address: "0.0.0.0:8080"},
		{name: "IPv6 wildcard", address: "[::]:8080"},
		{name: "private interface", address: "192.168.1.10:8080"},
		{name: "hostname", address: "localhost:8080"},
		{name: "missing host", address: ":8080"},
		{name: "missing port", address: "127.0.0.1"},
		{name: "zero port", address: "127.0.0.1:0"},
		{name: "service port", address: "127.0.0.1:http"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := validateListenAddress(test.address); err == nil {
				t.Errorf("validateListenAddress(%q) succeeded, want error", test.address)
			}
		})
	}
}

func Example_validateListenAddress() {
	fmt.Println(validateListenAddress("127.0.0.1:8080"))
	fmt.Println(validateListenAddress("0.0.0.0:8080"))
	// Output:
	// <nil>
	// IP must be a loopback address
}

func TestNewHTTPServerUsesConfiguredReadDeadlines(t *testing.T) {
	handler := http.NewServeMux()
	server := newHTTPServer("127.0.0.1:8080", handler, config.TimeoutsConfig{
		HTTPRequestRead: config.Duration(11 * time.Second),
		HTTPIdle:        config.Duration(37 * time.Second),
	})

	if server.Addr != "127.0.0.1:8080" || server.Handler != handler {
		t.Fatalf("server address/handler = %q/%T", server.Addr, server.Handler)
	}
	if server.ReadHeaderTimeout != httpReadHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %s, want %s", server.ReadHeaderTimeout, httpReadHeaderTimeout)
	}
	if server.ReadTimeout != 11*time.Second {
		t.Errorf("ReadTimeout = %s, want 11s", server.ReadTimeout)
	}
	if server.IdleTimeout != 37*time.Second {
		t.Errorf("IdleTimeout = %s, want 37s", server.IdleTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %s, want zero for synchronous VM operations", server.WriteTimeout)
	}
}

type fakeShutdownServer struct {
	shutdown func(context.Context) error
	close    func() error
}

func (f fakeShutdownServer) Shutdown(ctx context.Context) error { return f.shutdown(ctx) }

func (f fakeShutdownServer) Close() error { return f.close() }

type terminateRuntimesFunc func(context.Context) error

func (f terminateRuntimesFunc) TerminateAll(ctx context.Context) error { return f(ctx) }

func TestShutdownServicesUsesIndependentConfiguredDeadlines(t *testing.T) {
	serverFailure := errors.New("server drain failed")
	runtimeFailure := errors.New("runtime cleanup failed")
	timeouts := config.TimeoutsConfig{
		ServerShutdown: config.Duration(2 * time.Second),
		ShutdownGrace:  config.Duration(3 * time.Second),
		ShutdownForce:  config.Duration(4 * time.Second),
		Cleanup:        config.Duration(5 * time.Second),
	}
	serverCalled := false
	serverClosed := false
	runtimesCalled := false

	serverErr, runtimeErr := shutdownServices(
		fakeShutdownServer{
			shutdown: func(ctx context.Context) error {
				serverCalled = true
				assertDeadlineNear(t, ctx, 2*time.Second)
				return serverFailure
			},
			close: func() error {
				serverClosed = true
				return nil
			},
		},
		terminateRuntimesFunc(func(ctx context.Context) error {
			runtimesCalled = true
			assertDeadlineNear(t, ctx, 12*time.Second)
			return runtimeFailure
		}),
		timeouts,
	)
	if !serverCalled || !serverClosed || !runtimesCalled {
		t.Fatalf(
			"shutdown calls server/close/runtimes = %v/%v/%v, want all",
			serverCalled,
			serverClosed,
			runtimesCalled,
		)
	}
	if !errors.Is(serverErr, serverFailure) || !errors.Is(runtimeErr, runtimeFailure) {
		t.Fatalf("shutdown errors = %v/%v, want independent failures", serverErr, runtimeErr)
	}
}

func TestRuntimeShutdownBudgetSaturatesOnOverflow(t *testing.T) {
	const maximumDuration = time.Duration(1<<63 - 1)
	got := runtimeShutdownBudget(config.TimeoutsConfig{
		ShutdownGrace: config.Duration(maximumDuration),
		ShutdownForce: config.Duration(time.Second),
		Cleanup:       config.Duration(time.Second),
	})
	if got != maximumDuration {
		t.Fatalf("runtimeShutdownBudget() = %s, want saturation at %s", got, maximumDuration)
	}
}

func assertDeadlineNear(t *testing.T, ctx context.Context, want time.Duration) {
	t.Helper()
	deadline, exists := ctx.Deadline()
	if !exists {
		t.Fatal("shutdown context has no deadline")
	}
	remaining := time.Until(deadline)
	if remaining < want-time.Second || remaining > want+time.Second {
		t.Fatalf("shutdown deadline remaining = %s, want approximately %s", remaining, want)
	}
}
