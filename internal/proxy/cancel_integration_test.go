package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tally/internal/config"
	"tally/internal/ledger"
	"tally/internal/metering"
)

func TestCancellationIntegration(t *testing.T) {
	if os.Getenv("TALLY_TEST_DATABASE_URL") == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run proxy integration tests")
	}

	t.Run("disconnect before response headers", testDisconnectBeforeResponseHeaders)
	t.Run("disconnect during JSON read", testDisconnectDuringJSONRead)
}

func testDisconnectBeforeResponseHeaders(t *testing.T) {
	store := openProxyIntegrationStore(t)
	var upstreamRequests atomic.Int64
	var startedOnce, cancelledOnce sync.Once
	started := make(chan struct{})
	cancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		_, _ = io.ReadAll(request.Body)
		upstreamRequests.Add(1)
		startedOnce.Do(func() { close(started) })
		select {
		case <-request.Context().Done():
			cancelledOnce.Do(func() { close(cancelled) })
		case <-time.After(5 * time.Second):
		}
	}))
	defer upstream.Close()

	cfg := config.Config{
		Models: []config.Model{{
			Name: "mock-qwen", Provider: "mock", ProviderAccountScope: "local",
			BaseURL: upstream.URL + "/v1", APIKey: "test",
			TokenizerPath: "../../assets/tokenizers/qwen3.8-flash/tokenizer.json", MeteringVersion: "integration",
			DefaultOutput: 64, MaxOutput: 64,
		}},
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 1 << 20, MaxEventBytes: 65536,
		ConnectTimeout: time.Second, ResponseHeaderTimeout: 5 * time.Second,
		ReadIdleTimeout: 5 * time.Second, RequestTimeout: 10 * time.Second,
		AccountingTimeout: time.Second, ReconcileWindow: time.Hour, WriteTimeout: time.Second,
	}
	meter := metering.New(cfg.Models)
	if unavailable := meter.Unavailable(); len(unavailable) != 0 {
		t.Fatalf("metering unavailable: %v", unavailable)
	}
	handler := New(cfg, meter, store, slog.New(slog.NewTextHandler(io.Discard, nil)), context.Background())
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	body := []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"cancel"}],"stream":false,"max_completion_tokens":64}`)
	key := newRequestID()
	client := gateway.Client()
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, gateway.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	requestResult := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if response != nil {
			response.Body.Close()
		}
		requestResult <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive the request")
	}
	cancelRequest()
	if err := <-requestResult; err == nil {
		t.Fatal("cancelled client request unexpectedly returned a response")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not cancelled")
	}

	duplicateBody, status := proxyIntegrationRequest(t, client, http.MethodPost, gateway.URL+"/v1/chat/completions", body, key)
	if status != http.StatusConflict {
		t.Fatalf("duplicate status = %d, body = %s", status, duplicateBody)
	}
	var duplicate struct {
		LedgerURL string `json:"ledger_url"`
	}
	if err := json.Unmarshal(duplicateBody, &duplicate); err != nil {
		t.Fatal(err)
	}
	var view ledger.View
	for deadline := time.Now().Add(3 * time.Second); ; {
		ledgerBody, status := proxyIntegrationRequest(t, client, http.MethodGet, gateway.URL+duplicate.LedgerURL, nil, "")
		if status != http.StatusOK {
			t.Fatalf("ledger status = %d, body = %s", status, ledgerBody)
		}
		if err := json.Unmarshal(ledgerBody, &view); err != nil {
			t.Fatal(err)
		}
		if view.Status == ledger.StatusUncertain {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("request did not become uncertain: %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.ClientResult != ledger.ClientDisconnected {
		t.Fatalf("client result = %s, want %s", view.ClientResult, ledger.ClientDisconnected)
	}
	if upstreamRequests.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1", upstreamRequests.Load())
	}
}

func testDisconnectDuringJSONRead(t *testing.T) {
	store := openProxyIntegrationStore(t)
	params := reserveProxyIntegrationAttempt(t, store)
	handler := newProxyIntegrationHandler(store)
	handler.cfg.MaxResponseBytes = 1024
	clientCtx, cancelClient := context.WithCancel(context.Background())
	cancelClient()
	ctx, cancel := context.WithCancel(clientCtx)
	defer cancel()
	body := newBlockingReadCloser()
	response := &http.Response{Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
	recorder := httptest.NewRecorder()
	if !handler.proxyJSON(recorder, ctx, clientCtx, response, params.RequestID, params.AttemptID) {
		t.Fatal("proxyJSON() = false")
	}
	view, err := store.Get(context.Background(), params.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != ledger.StatusUncertain || view.ClientResult != ledger.ClientDisconnected {
		t.Fatalf("view = %+v", view)
	}
}

func proxyIntegrationRequest(t *testing.T, client *http.Client, method, url string, body []byte, idempotencyKey string) ([]byte, int) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data, response.StatusCode
}
