package main

import (
	"context"
	"errors"
	"flag"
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
	store := microvm.NewMemoryStore()
	lifecycle := microvm.NewServiceWithSupervisor(store, runtimeSupervisor)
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
	if shutdownFailed {
		os.Exit(1)
	}

	logger.Info("HTTP server and microVMs stopped")
}
