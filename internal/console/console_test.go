package console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tally/internal/config"
	"tally/internal/ledger"
)

type fakeStore struct {
	view    ledger.View
	getErr  error
	lastReq ledger.RequestFilter
}

func (f *fakeStore) GetAccountingMetrics(context.Context) (ledger.AccountingMetrics, error) {
	return ledger.AccountingMetrics{
		ConfirmedChargedTokens: 21, UnclosedFrozenTokens: 100,
		Quota: ledger.Quota{BudgetTokens: 100000, FrozenTokens: 100, ChargedTokens: 21, NetTokens: 99879, AvailableTokens: 99879},
	}, nil
}

func (f *fakeStore) TimingMetrics() ledger.TimingMetrics {
	return ledger.TimingMetrics{ReservationCount: 4, ReservationNanoseconds: 8 * int64(time.Millisecond), SettlementCount: 2, SettlementNanoseconds: 6 * int64(time.Millisecond)}
}

func (f *fakeStore) ListRequests(_ context.Context, filter ledger.RequestFilter) (ledger.RequestPage, error) {
	f.lastReq = filter
	return ledger.RequestPage{Items: []ledger.RequestSummary{}, Total: 0, Limit: filter.Limit, Offset: filter.Offset}, nil
}

func (f *fakeStore) StatusCounts(context.Context) (map[string]int64, error) {
	return map[string]int64{"SETTLED": 1, "UNCERTAIN": 1}, nil
}

func (f *fakeStore) RecentEvents(context.Context, int) ([]ledger.RecentEvent, error) {
	return []ledger.RecentEvent{}, nil
}

func (f *fakeStore) Get(_ context.Context, id string) (ledger.View, error) {
	if f.getErr != nil {
		return ledger.View{}, f.getErr
	}
	v := f.view
	v.RequestID = id
	return v, nil
}

func (f *fakeStore) Ready() bool       { return true }
func (f *fakeStore) BootID() string    { return "boot-123456" }
func (f *fakeStore) ProjectID() string { return "default" }

type fakeGateway struct {
	lastMethod string
	lastPath   string
	lastAuth   string
	lastKey    string
	lastBody   string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.lastMethod, g.lastPath, g.lastAuth, g.lastKey, g.lastBody = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), string(body)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Request-Id", "req-test")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	if !ok {
		panic("response writer does not support flush")
	}
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
	flusher.Flush()
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

func (g *fakeGateway) ServeReconcile(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.lastMethod, g.lastPath, g.lastBody = r.Method, r.URL.Path, string(body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"request_id":"req-1","accounting_status":"SETTLED"}`))
}

func newTestMux(store Store, gw Gateway) *http.ServeMux {
	cfg := config.Config{
		MaintenanceToken: "maint-secret", BusinessToken: "biz-secret",
		AccountingTimeout: 5 * time.Second,
		Models: []config.Model{
			{Name: "mock-qwen", Provider: "mock", APIKey: "upstream-secret-key", DefaultOutput: 1024, MaxOutput: 32768},
			{Name: "qwen3.8-flash", Provider: "bailian", APIKey: "", DefaultOutput: 1024, MaxOutput: 32768},
		},
	}
	mux := http.NewServeMux()
	New(cfg, store, gw, nil).RegisterRoutes(mux)
	return mux
}

func TestStaticPagesServeWithoutAuthWithSecurityHeaders(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	for path, wantType := range map[string]string{"/": "text/html", "/static/app.css": "text/css", "/static/app.js": "text/javascript"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), wantType) {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing security headers on %s", path)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nonexistent-route", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown static path status = %d, want 404", rec.Code)
	}
}

func TestConsoleAPIRequiresMaintenanceBearer(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	for _, authz := range []string{"", "Bearer wrong", "Bearer biz-secret"} {
		req := httptest.NewRequest(http.MethodGet, "/console/api/overview", nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Authorization %q status = %d, want 401", authz, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("missing API security headers on unauthorized response: %v", rec.Header())
		}
	}
}

func TestOverviewAndModelsNeverLeakSecrets(t *testing.T) {
	mux := newTestMux(&fakeStore{}, &fakeGateway{})
	for _, path := range []string{"/console/api/overview", "/console/api/models"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer maint-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body %s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") || rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("missing API security headers on %s: %v", path, rec.Header())
		}
		for _, secret := range []string{"biz-secret", "maint-secret", "upstream-secret-key", "api_key"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("%s leaked %q in %s", path, secret, rec.Body.String())
			}
		}
	}
}

func TestListRequestsAndLedgerEndpoints(t *testing.T) {
	store := &fakeStore{view: ledger.View{Status: ledger.StatusSettled}}
	mux := newTestMux(store, &fakeGateway{})

	req := httptest.NewRequest(http.MethodGet, "/console/api/requests?status=UNCERTAIN&limit=25&offset=50&q=abc", nil)
	req.Header.Set("Authorization", "Bearer maint-secret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || store.lastReq.Status != "UNCERTAIN" || store.lastReq.Limit != 25 || store.lastReq.Offset != 50 || store.lastReq.Search != "abc" {
		t.Fatalf("list filter forwarding mismatch: code=%d filter=%+v", rec.Code, store.lastReq)
	}

	req = httptest.NewRequest(http.MethodGet, "/console/api/requests?limit=bad", nil)
	req.Header.Set("Authorization", "Bearer maint-secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad limit status = %d, want 400", rec.Code)
	}

	store.getErr = ledger.ErrNotFound
	req = httptest.NewRequest(http.MethodGet, "/console/api/ledger/missing", nil)
	req.Header.Set("Authorization", "Bearer maint-secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing ledger status = %d, want 404", rec.Code)
	}
}

func TestChatDelegationInjectsBusinessTokenAndStreams(t *testing.T) {
	gw := &fakeGateway{}
	mux := newTestMux(&fakeStore{}, gw)
	body := `{"model":"mock-qwen","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/console/api/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer maint-secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-1")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !rec.Flushed {
		t.Fatalf("stream status=%d flushed=%v", rec.Code, rec.Flushed)
	}
	if gw.lastPath != "/v1/chat/completions" || gw.lastAuth != "Bearer biz-secret" || gw.lastKey != "idem-1" || gw.lastBody != body {
		t.Fatalf("delegated chat mismatch: path=%s auth=%s key=%s body=%s", gw.lastPath, gw.lastAuth, gw.lastKey, gw.lastBody)
	}
	if !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream body not forwarded: %s", rec.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/console/api/chat/completions", nil)
	getReq.Header.Set("Authorization", "Bearer maint-secret")
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET chat status = %d, want 405", getRec.Code)
	}
}

func TestReconcileDelegationRewritesPath(t *testing.T) {
	gw := &fakeGateway{}
	mux := newTestMux(&fakeStore{}, gw)
	payload := map[string]any{"input_tokens": 10, "output_tokens": 5}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/console/api/ledger/req-1/reconcile", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer maint-secret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gw.lastPath != "/api/ledger/req-1/reconcile" || !strings.Contains(gw.lastBody, `"input_tokens":10`) {
		t.Fatalf("reconcile delegation mismatch: code=%d path=%s body=%s", rec.Code, gw.lastPath, gw.lastBody)
	}

	req = httptest.NewRequest(http.MethodPost, "/console/api/ledger/a/b/reconcile", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer maint-secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nested request id reconcile status = %d, want 404", rec.Code)
	}
}
