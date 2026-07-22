package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/httpapi"
	"github.com/stepandel/fire-fuse/internal/microvm"
	"github.com/stepandel/fire-fuse/internal/preflight"
	"github.com/stepandel/fire-fuse/internal/supervisor"
)

const shutdownTimeout = 5 * time.Second

func main() {
	listenAddress := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	configPath := flag.String("config", "config.json", "path to host configuration")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("could not load configuration", "path", *configPath, "error", err)
		os.Exit(1)
	}
	if err := preflight.Check(cfg); err != nil {
		logger.Error("host preflight failed", "error", err)
		os.Exit(1)
	}
	runtimeSupervisor, err := supervisor.New(cfg, os.Stdout)
	if err != nil {
		logger.Error("could not construct Firecracker supervisor", "error", err)
		os.Exit(1)
	}
	store, err := microvm.OpenSQLiteStore(cfg.StateDB)
	if err != nil {
		logger.Error("could not open lifecycle state database", "path", cfg.StateDB, "error", err)
		os.Exit(1)
	}
	if err := recoverPersistedRuntimes(context.Background(), store, runtimeSupervisor, time.Now); err != nil {
		logger.Error("could not recover persisted microVM runtimes", "error", err)
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("could not close lifecycle state database", "path", cfg.StateDB, "error", closeErr)
		}
		os.Exit(1)
	}
	if err := checkForOrphanedResources(store, runtimeSupervisor); err != nil {
		logger.Error("orphaned host resources prevent startup", "error", err)
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("could not close lifecycle state database", "path", cfg.StateDB, "error", closeErr)
		}
		os.Exit(1)
	}
	lifecycle, err := microvm.NewServiceWithSupervisorAndLimits(store, runtimeSupervisor, microvm.AdmissionLimits{
		MaxVMs:              cfg.Limits.MaxVMs,
		MaxTotalVCPUs:       cfg.Limits.MaxTotalVCPUs,
		MaxTotalMemoryMiB:   cfg.Limits.MaxTotalMemoryMiB,
		MaxConcurrentStarts: cfg.Limits.MaxConcurrentStarts,
	})
	if err != nil {
		logger.Error("could not configure lifecycle admission", "error", err)
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("could not close lifecycle state database", "path", cfg.StateDB, "error", closeErr)
		}
		os.Exit(1)
	}
	server := &http.Server{
		Addr: *listenAddress,
		Handler: httpapi.NewHandlerWithReadiness(lifecycle, func() error {
			return preflight.Check(cfg)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	signalContext, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("HTTP server listening", "address", server.Addr)
		serverErrors <- server.ListenAndServe()
	}()

	var serveErr error
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
			logger.Error("HTTP server stopped unexpectedly", "error", err)
		}
	case <-signalContext.Done():
		logger.Info("shutdown signal received")
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	shutdownFailed := serveErr != nil
	if err := server.Shutdown(shutdownContext); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		shutdownFailed = true
	}
	if err := lifecycle.TerminateAll(shutdownContext); err != nil {
		logger.Error("microVM shutdown incomplete", "error", err)
		shutdownFailed = true
	}
	if err := store.Close(); err != nil {
		logger.Error("could not close lifecycle state database", "path", cfg.StateDB, "error", err)
		shutdownFailed = true
	}
	if shutdownFailed {
		os.Exit(1)
	}

	logger.Info("HTTP server and microVMs stopped")
}

type runtimeRecoverer interface {
	Recover(context.Context, microvm.Machine, microvm.RuntimeCheckpoint) error
}

type orphanChecker interface {
	CheckForOrphans([]microvm.Machine) error
}

func checkForOrphanedResources(store microvm.Store, checker orphanChecker) error {
	machines, err := store.List()
	if err != nil {
		return fmt.Errorf("list persisted microVMs for orphan detection: %w", err)
	}
	if err := checker.CheckForOrphans(machines); err != nil {
		return fmt.Errorf("check fire-fuse resource ownership: %w", err)
	}
	return nil
}

// recoverPersistedRuntimes completes interrupted cleanup before the API starts.
func recoverPersistedRuntimes(
	ctx context.Context,
	store microvm.Store,
	recoverer runtimeRecoverer,
	now func() time.Time,
) error {
	machines, err := store.List()
	if err != nil {
		return fmt.Errorf("list persisted microVMs: %w", err)
	}
	for _, machine := range machines {
		if machine.Runtime == (microvm.RuntimeOwnership{}) {
			switch machine.State {
			case microvm.StateStarting:
				if _, err := store.Fail(
					machine.ID,
					microvm.Failure{Reason: microvm.FailureRuntimeStart},
					now().UTC(),
				); err != nil {
					return fmt.Errorf("fail interrupted microVM %s startup: %w", machine.ID, err)
				}
			case microvm.StateStopping:
				if _, err := store.Transition(machine.ID, microvm.StateTerminated, now().UTC()); err != nil {
					return fmt.Errorf("finish recovered microVM %s termination: %w", machine.ID, err)
				}
			}
			continue
		}

		if machine.State != microvm.StateStopping {
			machine, err = store.Transition(machine.ID, microvm.StateStopping, now().UTC())
			if err != nil {
				return fmt.Errorf("mark recovered microVM %s stopping: %w", machine.ID, err)
			}
		}
		checkpoint := func(ownership microvm.RuntimeOwnership) error {
			_, err := store.CheckpointRuntime(machine.ID, ownership, now().UTC())
			return err
		}
		if err := recoverer.Recover(ctx, machine, checkpoint); err != nil {
			return fmt.Errorf("recover microVM %s runtime: %w", machine.ID, err)
		}
		if _, err := store.Transition(machine.ID, microvm.StateTerminated, now().UTC()); err != nil {
			return fmt.Errorf("finish recovered microVM %s termination: %w", machine.ID, err)
		}
	}
	return nil
}
