package proxy

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"tally/internal/chat"
	"tally/internal/config"
	"tally/internal/ledger"
	"tally/internal/metering"
)

func TestUpstreamRejectionReleaseIntegration(t *testing.T) {
	if os.Getenv("TALLY_TEST_DATABASE_URL") == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run proxy integration tests")
	}

	for _, test := range []struct {
		name           string
		status         int
		reconcileAfter bool
	}{
		{name: "400 releases frozen", status: http.StatusBadRequest},
		{name: "401 releases frozen", status: http.StatusUnauthorized},
		{name: "429 releases frozen", status: http.StatusTooManyRequests},
		{name: "redirect releases frozen", status: http.StatusTemporaryRedirect},
		{name: "503 stays uncertain then conservative", status: http.StatusServiceUnavailable, reconcileAfter: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openProxyIntegrationStore(t)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", r.URL.Path)
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(`{"error":{"message":"rejected"}}`))
			}))
			defer upstream.Close()

			gateway := newReleaseTestGateway(t, store, upstream.URL+"/v1", 60*time.Millisecond)
			defer gateway.Close()

			body := []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"release test"}],"stream":false}`)
			req, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/chat/completions", strings.NewReader(string(body)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := gateway.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			requestID := resp.Header.Get("X-Request-Id")
			if requestID == "" {
				t.Fatal("missing X-Request-Id response header")
			}

			view, err := store.Get(context.Background(), requestID)
			if err != nil {
				t.Fatal(err)
			}
			reserved := view.Reservation.ReservedTokens
			if !test.reconcileAfter {
				if view.Status != ledger.StatusReleased || view.Quota.FrozenTokens != 0 || view.Quota.ChargedTokens != 0 || view.Quota.NetTokens != 1000 {
					t.Fatalf("immediately after response: status=%s quota=%+v", view.Status, view.Quota)
				}
			} else if view.Status != ledger.StatusUncertain || view.Quota.FrozenTokens != reserved || view.Quota.ChargedTokens != 0 {
				t.Fatalf("503 should stay uncertain with frozen reservation: status=%s quota=%+v", view.Status, view.Quota)
			}

			time.Sleep(80 * time.Millisecond)
			if err := store.RecoverDue(context.Background(), 60*time.Millisecond, 0); err != nil {
				t.Fatal(err)
			}
			view, err = store.Get(context.Background(), requestID)
			if err != nil {
				t.Fatal(err)
			}
			if !test.reconcileAfter {
				if view.Status != ledger.StatusReleased || view.Quota.FrozenTokens != 0 || view.Quota.ChargedTokens != 0 || view.Quota.NetTokens != 1000 {
					t.Fatalf("after reconcile window: status=%s quota=%+v", view.Status, view.Quota)
				}
			} else if view.Status != ledger.StatusConservative || view.Quota.FrozenTokens != 0 || view.Quota.ChargedTokens != reserved {
				t.Fatalf("503 after reconcile window: status=%s quota=%+v", view.Status, view.Quota)
			}
		})
	}

	t.Run("abrupt close after request sent stays uncertain", func(t *testing.T) {
		store := openProxyIntegrationStore(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		}))
		defer upstream.Close()

		gateway := newReleaseTestGateway(t, store, upstream.URL+"/v1", time.Hour)
		defer gateway.Close()

		body := []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"abrupt close"}]}`)
		resp, err := gateway.Client().Post(gateway.URL+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		requestID := resp.Header.Get("X-Request-Id")
		view, err := store.Get(context.Background(), requestID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != ledger.StatusUncertain || view.Quota.FrozenTokens != view.Reservation.ReservedTokens || view.Quota.ChargedTokens != 0 {
			t.Fatalf("view status=%s quota=%+v, want UNCERTAIN with retained reservation", view.Status, view.Quota)
		}
	})

	t.Run("connection refused before write releases frozen", func(t *testing.T) {
		store := openProxyIntegrationStore(t)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedURL := "http://" + listener.Addr().String() + "/v1"
		_ = listener.Close()

		gateway := newReleaseTestGateway(t, store, closedURL, time.Hour)
		defer gateway.Close()

		body := []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"dial fail"}]}`)
		resp, err := gateway.Client().Post(gateway.URL+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("gateway status = %d, want 502 or 504", resp.StatusCode)
		}
		requestID := resp.Header.Get("X-Request-Id")
		view, err := store.Get(context.Background(), requestID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != ledger.StatusReleased || view.Quota.FrozenTokens != 0 || view.Quota.ChargedTokens != 0 || view.Quota.NetTokens != 1000 {
			t.Fatalf("view = %+v, quota = %+v", view.Status, view.Quota)
		}
	})
}

func TestStreamGatewayCancelAndStreamIDIntegration(t *testing.T) {
	if os.Getenv("TALLY_TEST_DATABASE_URL") == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run proxy integration tests")
	}

	t.Run("gateway context cancel is not client disconnect", func(t *testing.T) {
		store := openProxyIntegrationStore(t)
		params := reserveProxyIntegrationAttempt(t, store)
		handler := newProxyIntegrationHandler(store)
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		response := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}
		downstream := newIntegrationStreamWriter()
		ctx, cancelGateway := context.WithCancel(context.Background())
		defer cancelGateway()
		done := make(chan bool, 1)
		go func() {
			done <- handler.proxyStream(downstream, ctx, context.Background(), response, chat.Request{Stream: true}, params.RequestID, params.AttemptID)
		}()
		if _, err := io.WriteString(writer, `data: {"id":"stream-a","choices":[{"delta":{"content":"part"}}]}`+"\n\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-downstream.writes:
		case <-time.After(time.Second):
			t.Fatal("initial content was not forwarded")
		}
		cancelGateway()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("proxyStream did not stop on gateway context cancel")
		}
		close(downstream.writes)
		view, err := store.Get(context.Background(), params.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != ledger.StatusUncertain || view.ClientResult != ledger.ClientIncomplete {
			t.Fatalf("view = %+v, want UNCERTAIN with INCOMPLETE client result", view)
		}
	})

	t.Run("stream ID recorded once and conflict rejected", func(t *testing.T) {
		store := openProxyIntegrationStore(t)
		params := reserveProxyIntegrationAttempt(t, store)
		handler := newProxyIntegrationHandler(store)
		events := []string{
			`data: {"id":"stream-a","choices":[{"delta":{"content":"a"}}]}`,
			`data: {"id":"stream-a","choices":[{"delta":{"content":"b"}}]}`,
			`data: {"id":"stream-b","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
			`data: [DONE]`,
		}
		body := io.NopCloser(strings.NewReader(strings.Join(events, "\n\n") + "\n\n"))
		response := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}
		downstream := newIntegrationStreamWriter()
		if !handler.proxyStream(downstream, context.Background(), context.Background(), response, chat.Request{Stream: true, UsageRequested: true}, params.RequestID, params.AttemptID) {
			t.Fatal("proxyStream() = false")
		}
		view, err := store.Get(context.Background(), params.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != ledger.StatusSettled || view.ProviderStreamID == nil || *view.ProviderStreamID != "stream-a" {
			t.Fatalf("view status=%s stream_id=%v", view.Status, view.ProviderStreamID)
		}
	})
}

func newReleaseTestGateway(t *testing.T, store *ledger.Store, baseURL string, reconcileWindow time.Duration) *httptest.Server {
	t.Helper()
	cfg := config.Config{
		Models: []config.Model{{
			Name: "mock-qwen", Provider: "mock", ProviderAccountScope: "local",
			BaseURL: baseURL, APIKey: "test",
			TokenizerPath: "../../assets/tokenizers/qwen3.8-flash/tokenizer.json", MeteringVersion: "integration",
			DefaultOutput: 64, MaxOutput: 64,
		}},
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 1 << 20, MaxEventBytes: 65536,
		ConnectTimeout: time.Second, ResponseHeaderTimeout: 5 * time.Second,
		ReadIdleTimeout: 5 * time.Second, RequestTimeout: 10 * time.Second,
		AccountingTimeout: 2 * time.Second, ReconcileWindow: reconcileWindow, WriteTimeout: time.Second,
	}
	meter := metering.New(cfg.Models)
	if unavailable := meter.Unavailable(); len(unavailable) != 0 {
		t.Fatalf("metering unavailable: %v", unavailable)
	}
	handler := New(cfg, meter, store, slog.New(slog.NewTextHandler(io.Discard, nil)), context.Background())
	return httptest.NewServer(handler)
}
