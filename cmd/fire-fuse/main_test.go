package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
)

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
