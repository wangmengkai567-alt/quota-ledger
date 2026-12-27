package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tally/internal/auth"
	"tally/internal/config"
	"tally/internal/console"
	"tally/internal/ledger"
	"tally/internal/metering"
	"tally/internal/proxy"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("configuration failed: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	meter := metering.New(cfg.Models)
	for model, err := range meter.Unavailable() {
		logger.Error("model metering disabled", "model", model, "error", err)
	}
	startupCtx, startupCancel := context.WithTimeout(runCtx, 30*time.Second)
	store, err := ledger.Open(startupCtx, cfg.DatabaseURL, cfg.ProjectID, cfg.BudgetTokens)
	startupCancel()
	if err != nil {
		return fmt.Errorf("ledger initialization failed: %w", err)
	}
	defer store.Close()
	lockCtx, lockCancel := context.WithTimeout(runCtx, cfg.InstanceLockTimeout)
	bootID, err := store.AcquireInstanceLock(lockCtx)
	lockCancel()
	if err != nil {
		return fmt.Errorf("instance lock failed: %w", err)
	}
	recoveryCtx, recoveryCancel := context.WithTimeout(runCtx, 30*time.Second)
	err = store.RecoverStartup(recoveryCtx, cfg.ReconcileWindow, cfg.FinalizeGrace)
	recoveryCancel()
	if err != nil {
		return fmt.Errorf("startup recovery failed: %w", err)
	}
	if err := store.MarkReady(); err != nil {
		return err
	}

	gateway := proxy.New(cfg, meter, store, logger, runCtx)
	businessHandler := auth.Bearer(cfg.BusinessToken, gateway)
	mux := http.NewServeMux()
	mux.Handle("/v1/chat/completions", businessHandler)
	mux.Handle("/api/ledger/", businessHandler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "boot_id": bootID})
	})
	adminMux := http.NewServeMux()
	adminMux.Handle("/api/ledger/", auth.Bearer(cfg.MaintenanceToken, http.HandlerFunc(gateway.ServeReconcile)))
	adminMux.Handle("/metrics", auth.Bearer(cfg.MetricsToken, http.HandlerFunc(gateway.ServeMetrics)))
	console.New(cfg, store, gateway, logger).RegisterRoutes(adminMux)
	server := &http.Server{
		Addr: cfg.Addr, Handler: mux, ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout: 30 * time.Second, WriteTimeout: 0, IdleTimeout: 90 * time.Second,
	}
	adminServer := &http.Server{
		Addr: cfg.AdminAddr, Handler: adminMux, ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout: 0, WriteTimeout: 0, IdleTimeout: 90 * time.Second,
	}
	go runRecovery(runCtx, store, cfg, logger)
	serverErrors := make(chan error, 2)
	go func() { serverErrors <- server.ListenAndServe() }()
	go func() { serverErrors <- adminServer.ListenAndServe() }()
	logger.Info("gateway listening", "addr", cfg.Addr, "admin_addr", cfg.AdminAddr, "boot_id", bootID)

	var runErr error
	select {
	case <-ctx.Done():
	case <-store.LockLost():
		runErr = errors.New("PostgreSQL instance lock connection was lost")
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("HTTP server failed: %w", err)
		}
	}
	store.StopAdmission()
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownCancel()
	_ = server.Shutdown(shutdownCtx)
	_ = adminServer.Shutdown(shutdownCtx)
	return runErr
}

func runRecovery(ctx context.Context, store *ledger.Store, cfg config.Config, logger *slog.Logger) {
	ticker := time.NewTicker(cfg.RecoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recoveryCtx, cancel := context.WithTimeout(ctx, cfg.AccountingTimeout)
			if err := store.RecoverDue(recoveryCtx, cfg.ReconcileWindow, cfg.FinalizeGrace); err != nil && ctx.Err() == nil {
				logger.Error("scheduled recovery failed", "error", err)
			}
			cancel()
		}
	}
}
