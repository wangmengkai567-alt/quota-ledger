package proxy

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"tally/internal/chat"
	"tally/internal/config"
	"tally/internal/ledger"
)

type integrationStreamWriter struct {
	header http.Header
	writes chan []byte
}

func newIntegrationStreamWriter() *integrationStreamWriter {
	return &integrationStreamWriter{header: make(http.Header), writes: make(chan []byte, 8)}
}

func (w *integrationStreamWriter) Header() http.Header { return w.header }
func (w *integrationStreamWriter) WriteHeader(int)     {}
func (w *integrationStreamWriter) Flush()              {}
func (w *integrationStreamWriter) SetWriteDeadline(time.Time) error {
	return nil
}
func (w *integrationStreamWriter) Write(data []byte) (int, error) {
	w.writes <- append([]byte(nil), data...)
	return len(data), nil
}

func TestStreamTrailerIntegration(t *testing.T) {
	if os.Getenv("TALLY_TEST_DATABASE_URL") == "" {
		t.Skip("set TALLY_TEST_DATABASE_URL to run proxy integration tests")
	}

	for _, test := range []struct {
		name     string
		trailers []string
	}{
		{name: "usage then done", trailers: []string{`data: {"id":"stream","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, "data: [DONE]"}},
		{name: "done then usage", trailers: []string{"data: [DONE]", `data: {"id":"stream","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openProxyIntegrationStore(t)
			params := reserveProxyIntegrationAttempt(t, store)
			handler := newProxyIntegrationHandler(store)
			events := append([]string{`data: {"id":"stream","choices":[{"delta":{"content":"content"}}]}`}, test.trailers...)
			body := io.NopCloser(strings.NewReader(strings.Join(events, "\n\n") + "\n\n"))
			response := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}
			downstream := newIntegrationStreamWriter()
			if !handler.proxyStream(downstream, context.Background(), context.Background(), response, chat.Request{Stream: true, UsageRequested: true}, params.RequestID, params.AttemptID) {
				t.Fatal("proxyStream() = false")
			}
			close(downstream.writes)
			var output strings.Builder
			for event := range downstream.writes {
				output.Write(event)
			}
			for _, event := range events {
				if !strings.Contains(output.String(), strings.TrimPrefix(event, "data: ")) {
					t.Fatalf("downstream output is missing %q:\n%s", event, output.String())
				}
			}
			view, err := store.Get(context.Background(), params.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			if view.Status != ledger.StatusSettled || view.ClientResult != ledger.ClientCompleted || view.Usage == nil || view.Usage.TotalTokens != 2 {
				t.Fatalf("view = %+v", view)
			}
		})
	}

	t.Run("content after usage is rejected before EOF", func(t *testing.T) {
		store := openProxyIntegrationStore(t)
		params := reserveProxyIntegrationAttempt(t, store)
		handler := newProxyIntegrationHandler(store)
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		response := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}
		downstream := newIntegrationStreamWriter()
		done := make(chan bool, 1)
		go func() {
			done <- handler.proxyStream(downstream, context.Background(), context.Background(), response, chat.Request{Stream: true, UsageRequested: true}, params.RequestID, params.AttemptID)
		}()
		writeEvent := func(event string) {
			t.Helper()
			if _, err := io.WriteString(writer, event+"\n\n"); err != nil {
				t.Fatal(err)
			}
		}
		writeEvent(`data: {"id":"stream","choices":[{"delta":{"content":"before"}}]}`)
		select {
		case <-downstream.writes:
		case <-time.After(time.Second):
			t.Fatal("initial content was not forwarded")
		}
		writeEvent(`data: {"id":"stream","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		writeEvent(`data: {"id":"stream","choices":[{"delta":{"content":"after"}}]}`)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("proxyStream waited for EOF after an unexpected post-usage event")
		}
		close(downstream.writes)
		var output strings.Builder
		for event := range downstream.writes {
			output.Write(event)
		}
		if strings.Contains(output.String(), "after") {
			t.Fatalf("unexpected post-usage content was forwarded: %s", output.String())
		}
		view, err := store.Get(context.Background(), params.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != ledger.StatusUncertain || view.ClientResult != ledger.ClientIncomplete || view.Usage != nil {
			t.Fatalf("view = %+v", view)
		}
		if view.Quota.FrozenTokens != params.ReservedTokens || view.Quota.ChargedTokens != 0 {
			t.Fatalf("quota = %+v", view.Quota)
		}
	})
}

var (
	proxyTestDBOnce sync.Once
	proxyTestDBURL  string
	proxyTestDBErr  error
)

func openProxyIntegrationStore(t *testing.T) *ledger.Store {
	t.Helper()
	proxyTestDBOnce.Do(func() {
		base := os.Getenv("TALLY_TEST_DATABASE_URL")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			proxyTestDBErr = err
			return
		}
		defer conn.Close(ctx)
		var exists bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'tally_proxy_test')").Scan(&exists); err != nil {
			proxyTestDBErr = err
			return
		}
		if !exists {
			if _, err := conn.Exec(ctx, "CREATE DATABASE tally_proxy_test"); err != nil {
				proxyTestDBErr = err
				return
			}
		}
		parsed, err := url.Parse(base)
		if err != nil {
			proxyTestDBErr = err
			return
		}
		parsed.Path = "/tally_proxy_test"
		proxyTestDBURL = parsed.String()
	})
	if proxyTestDBErr != nil {
		t.Fatalf("prepare proxy test database: %v", proxyTestDBErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := ledger.Open(ctx, proxyTestDBURL, "proxy-"+newRequestID(), 1000)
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

func reserveProxyIntegrationAttempt(t *testing.T, store *ledger.Store) ledger.ReserveParams {
	t.Helper()
	params := ledger.ReserveParams{
		RequestID: newRequestID(), AttemptID: newRequestID(), BootID: store.BootID(),
		RequestDigest: "integration", Provider: "mock", ProviderAccountScope: "local", Model: "mock-qwen",
		RequestDeadline: time.Now().Add(time.Hour), MeteringVersion: "integration", ReservedTokens: 100,
	}
	if _, err := store.Reserve(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginInFlight(context.Background(), params.RequestID, params.AttemptID, store.BootID()); err != nil {
		t.Fatal(err)
	}
	return params
}

func newProxyIntegrationHandler(store *ledger.Store) *Handler {
	return &Handler{
		cfg: config.Config{
			AccountingTimeout: time.Second, ReconcileWindow: time.Hour, ReadIdleTimeout: time.Second,
			WriteTimeout: time.Second, MaxEventBytes: 65536,
		},
		ledger: store,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}
