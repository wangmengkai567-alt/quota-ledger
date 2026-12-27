package main

import (
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"tally/internal/mockupstream"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	delay, _ := strconv.Atoi(os.Getenv("MOCK_CHUNK_DELAY_MS"))
	chunkBytes, _ := strconv.Atoi(os.Getenv("MOCK_CHUNK_BYTES"))
	settings := mockupstream.Settings{Scenario: os.Getenv("MOCK_SCENARIO"), ChunkDelayMS: delay, ChunkBytes: chunkBytes}
	if settings.Scenario == "" {
		settings.Scenario = "normal"
	}
	apiKey := os.Getenv("MOCK_API_KEY")
	if apiKey == "" {
		apiKey = "mock-key"
	}
	addr := os.Getenv("MOCK_ADDR")
	if addr == "" {
		addr = ":18081"
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           mockupstream.New(apiKey, settings),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       90 * time.Second,
	}
	logger.Info("mock upstream listening", "addr", addr)
	if err := server.ListenAndServe(); err != nil {
		logger.Error("mock upstream stopped", "error", err)
		os.Exit(1)
	}
}
