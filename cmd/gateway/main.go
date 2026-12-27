package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tally/internal/config"
	"tally/internal/ledger"
	"tally/internal/metering"
	"tally/internal/proxy"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("configuration failed", "error", err)
		os.Exit(1)
	}
	meter := metering.New(cfg.Models)
	for model, err := range meter.Unavailable() {
		logger.Error("model metering disabled", "model", model, "error", err)
	}
	startupCtx, startupCancel := context.WithTimeout(context.Background(), 30*time.Second)
	store, err := ledger.Open(startupCtx, cfg.DatabaseURL, cfg.ProjectID, cfg.BudgetTokens)
	startupCancel()
	if err != nil {
		logger.Error("ledger initialization failed", "error", err)
		os.Exit(1)
	}
	defer store.Close()
	mux := http.NewServeMux()
	gateway := proxy.New(cfg, meter, store, logger)
	mux.Handle("/v1/chat/completions", gateway)
	mux.Handle("/api/ledger/", gateway)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	})
	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       90 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	logger.Info("gateway listening", "addr", cfg.Addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
