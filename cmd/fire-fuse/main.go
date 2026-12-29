package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/stepandel/fire-fuse/internal/config"
	"github.com/stepandel/fire-fuse/internal/httpapi"
	"github.com/stepandel/fire-fuse/internal/microvm"
	"github.com/stepandel/fire-fuse/internal/preflight"
	"github.com/stepandel/fire-fuse/internal/recovery"
	"github.com/stepandel/fire-fuse/internal/supervisor"
)

const defaultConfigPath = "/etc/fire-fuse/config.json"
const httpReadHeaderTimeout = 5 * time.Second

func main() {
	listenAddress := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	configPath := flag.String("config", defaultConfigPath, "absolute path to trusted host configuration")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := validateListenAddress(*listenAddress); err != nil {
		logger.Error("invalid HTTP listen address", "address", *listenAddress, "error", err)
		os.Exit(1)
	}
	cfg, err := config.LoadTrusted(*configPath)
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
	store, err := microvm.OpenFileStore(cfg.RuntimeDir)
	if err != nil {
		logger.Error("could not open lifecycle state", "runtime_dir", cfg.RuntimeDir, "error", err)
		os.Exit(1)
	}
	if err := recovery.Reconcile(context.Background(), store, runtimeSupervisor, time.Now); err != nil {
		logger.Error("could not recover persisted microVM runtimes", "error", err)
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("could not close lifecycle state", "runtime_dir", cfg.RuntimeDir, "error", closeErr)
		}
		os.Exit(1)
	}
	if err := recovery.CheckForOrphans(store, runtimeSupervisor); err != nil {
		logger.Error("orphaned host resources prevent startup", "error", err)
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("could not close lifecycle state", "runtime_dir", cfg.RuntimeDir, "error", closeErr)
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
			logger.Error("could not close lifecycle state", "runtime_dir", cfg.RuntimeDir, "error", closeErr)
		}
		os.Exit(1)
	}
	server := newHTTPServer(
		*listenAddress,
		httpapi.NewHandlerWithReadinessAndLogger(lifecycle, func() error {
			return errors.Join(store.Ready(), preflight.Check(cfg))
		}, logger),
		cfg.Timeouts,
	)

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

	shutdownFailed := serveErr != nil
	serverShutdownErr, runtimeShutdownErr := shutdownServices(server, lifecycle, cfg.Timeouts)
	if serverShutdownErr != nil {
		logger.Error("graceful shutdown failed", "error", serverShutdownErr)
		shutdownFailed = true
	}
	if runtimeShutdownErr != nil {
		logger.Error("microVM shutdown incomplete", "error", runtimeShutdownErr)
		shutdownFailed = true
	}
	if err := store.Close(); err != nil {
		logger.Error("could not close lifecycle state", "runtime_dir", cfg.RuntimeDir, "error", err)
		shutdownFailed = true
	}
	if shutdownFailed {
		os.Exit(1)
	}

	logger.Info("HTTP server and microVMs stopped")
}

func newHTTPServer(address string, handler http.Handler, timeouts config.TimeoutsConfig) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       time.Duration(timeouts.HTTPRequestRead),
		IdleTimeout:       time.Duration(timeouts.HTTPIdle),
	}
}

func validateListenAddress(address string) error {
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parse numeric IP and port: %w", err)
	}
	if endpoint.Port() == 0 {
		return errors.New("port must be greater than zero")
	}
	if !endpoint.Addr().Unmap().IsLoopback() {
		return errors.New("IP must be a loopback address")
	}
	return nil
}

type serverShutdowner interface {
	Shutdown(context.Context) error
	Close() error
}

type runtimeTerminator interface {
	TerminateAll(context.Context) error
}

func shutdownServices(
	server serverShutdowner,
	runtimes runtimeTerminator,
	timeouts config.TimeoutsConfig,
) (serverErr, runtimeErr error) {
	serverCtx, cancelServer := context.WithTimeout(
		context.Background(),
		time.Duration(timeouts.ServerShutdown),
	)
	serverErr = server.Shutdown(serverCtx)
	cancelServer()
	if serverErr != nil {
		serverErr = errors.Join(serverErr, server.Close())
	}

	runtimeCtx, cancelRuntimes := context.WithTimeout(
		context.Background(),
		runtimeShutdownBudget(timeouts),
	)
	runtimeErr = runtimes.TerminateAll(runtimeCtx)
	cancelRuntimes()
	return serverErr, runtimeErr
}

func runtimeShutdownBudget(timeouts config.TimeoutsConfig) time.Duration {
	const maximumDuration = time.Duration(1<<63 - 1)
	budget := time.Duration(timeouts.ShutdownGrace)
	for _, duration := range []config.Duration{timeouts.ShutdownForce, timeouts.Cleanup} {
		addition := time.Duration(duration)
		if addition > maximumDuration-budget {
			return maximumDuration
		}
		budget += addition
	}
	return budget
}
