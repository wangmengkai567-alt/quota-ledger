package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"tally/internal/config"
	"tally/internal/ledger"
	"tally/internal/metering"
	"tally/internal/proxy"
)

var consoleTestDBOnce sync.Once
var consoleTestDBURL string
var consoleTestDBErr error

func openConsoleIntegrationStore(t *testing.T) *ledger.Store {
	t.Helper()
	base := os.Getenv("TALLY_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run console integration tests")
	}
	consoleTestDBOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			consoleTestDBErr = err
			return
		}
		defer conn.Close(ctx)
		var exists bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'tally_console_test')").Scan(&exists); err != nil {
			consoleTestDBErr = err
			return
		}
		if !exists {
			if _, err := conn.Exec(ctx, "CREATE DATABASE tally_console_test"); err != nil {
				consoleTestDBErr = err
				return
			}
		}
		parsed, err := url.Parse(base)
		if err != nil {
			consoleTestDBErr = err
			return
		}
		parsed.Path = "/tally_console_test"
		consoleTestDBURL = parsed.String()
	})
	if consoleTestDBErr != nil {
		t.Fatalf("prepare console test database: %v", consoleTestDBErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store, err := ledger.Open(ctx, consoleTestDBURL, "console-test", 100000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if _, err := store.AcquireInstanceLock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkReady(); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestConsoleEndToEndWithRealGatewayAndLedger(t *testing.T) {
	store := openConsoleIntegrationStore(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-DashScope-Custom-Data") == "" {
			t.Errorf("attempt ID audit header missing")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-request-id", "up-12345")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":9,"total_tokens":21}}`)
	}))
	defer upstream.Close()

	model := config.Model{
		Name: "mock-qwen", Provider: "mock", ProviderAccountScope: "mock-test-scope",
		BaseURL: upstream.URL, APIKey: "mock-key", TokenizerPath: "../../assets/tokenizers/qwen3.8-flash/tokenizer.json",
		MeteringVersion: "test-metering-v1", BaseOverhead: 3, UserOverhead: 3,
		InputMargin: 32, OutputMargin: 10, DefaultOutput: 128, MaxOutput: 1024,
	}
	cfg := config.Config{
		MaintenanceToken: "maint", BusinessToken: "biz", AccountingTimeout: 5 * time.Second,
		RequestTimeout: 10 * time.Second, ReconcileWindow: time.Hour,
		ConnectTimeout: 2 * time.Second, ResponseHeaderTimeout: 5 * time.Second,
		ReadIdleTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 4 << 20, MaxEventBytes: 1 << 20,
		Models: []config.Model{model},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	meter := metering.New(cfg.Models)
	gateway := proxy.New(cfg, meter, store, slog.New(slog.NewTextHandler(io.Discard, nil)), ctx)
	mux := http.NewServeMux()
	New(cfg, store, gateway, nil).RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	doReq := func(method, path, token string, payload any) (*http.Response, []byte) {
		t.Helper()
		var body io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	resp, body := doReq(http.MethodPost, "/console/api/chat/completions", "maint", map[string]any{
		"model": "mock-qwen", "messages": []map[string]any{{"role": "user", "content": "hello tally"}},
		"stream": false, "max_completion_tokens": 64,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d body = %s", resp.StatusCode, body)
	}
	requestID := resp.Header.Get("X-Request-Id")
	if requestID == "" {
		t.Fatal("chat response missing X-Request-Id")
	}

	resp, body = doReq(http.MethodGet, "/console/api/ledger/"+requestID, "maint", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ledger status = %d body = %s", resp.StatusCode, body)
	}
	var view ledger.View
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if view.Status != ledger.StatusSettled || view.Usage == nil || view.Usage.TotalTokens != 21 || view.ChargedTokens != 21 {
		t.Fatalf("ledger view = %+v", view)
	}

	resp, body = doReq(http.MethodGet, "/console/api/requests?status=SETTLED&q="+requestID, "maint", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(requestID)) {
		t.Fatalf("requests search failed: status=%d body=%s", resp.StatusCode, body)
	}

	resp, body = doReq(http.MethodGet, "/console/api/overview", "maint", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"project_id":"console-test"`)) {
		t.Fatalf("overview failed: status=%d body=%s", resp.StatusCode, body)
	}

	resp, _ = doReq(http.MethodGet, "/console/api/overview", "biz", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("business token accepted on console API: %d", resp.StatusCode)
	}
}
