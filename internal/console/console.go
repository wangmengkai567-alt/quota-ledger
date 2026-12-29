package console

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tally/internal/auth"
	"tally/internal/config"
	"tally/internal/ledger"
)

//go:embed static/index.html static/app.css static/app.js
var staticFiles embed.FS

type Store interface {
	GetAccountingMetrics(ctx context.Context) (ledger.AccountingMetrics, error)
	TimingMetrics() ledger.TimingMetrics
	ListRequests(ctx context.Context, filter ledger.RequestFilter) (ledger.RequestPage, error)
	StatusCounts(ctx context.Context) (map[string]int64, error)
	RecentEvents(ctx context.Context, limit int) ([]ledger.RecentEvent, error)
	Get(ctx context.Context, requestID string) (ledger.View, error)
	Ready() bool
	BootID() string
	ProjectID() string
}

type Gateway interface {
	http.Handler
	ServeReconcile(http.ResponseWriter, *http.Request)
}

type Handler struct {
	cfg      config.Config
	store    Store
	gateway  Gateway
	logger   *slog.Logger
	sessions *browserSessions
}

func New(cfg config.Config, store Store, gateway Gateway, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{cfg: cfg, store: store, gateway: gateway, logger: logger, sessions: newBrowserSessions()}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	index := h.staticHandler("static/index.html", "text/html; charset=utf-8")
	mux.Handle("GET /{$}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.sessions.issue(w, r)
		index.ServeHTTP(w, r)
	}))
	mux.Handle("GET /static/app.css", h.staticHandler("static/app.css", "text/css; charset=utf-8"))
	mux.Handle("GET /static/app.js", h.staticHandler("static/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="8" fill="#0f172a"/><path d="M8 10h16v4H18v10h-4V14H8z" fill="#38bdf8"/></svg>`))
	})
	bearer := auth.Bearer(h.cfg.MaintenanceToken, http.HandlerFunc(h.serveAPI))
	mux.Handle("/console/api/", withAPIHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.sessions.valid(r) {
			if !trustedConsoleRequest(r) {
				writeError(w, http.StatusForbidden, "browser_request_untrusted", "cross-site or untrusted console request")
				return
			}
			h.serveAPI(w, r)
			return
		}
		bearer.ServeHTTP(w, r)
	})))
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
}

func withAPIHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) staticHandler(name, contentType string) http.Handler {
	data, err := staticFiles.ReadFile(name)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		w.Header().Set("Cache-Control", "no-cache")
		if name == "static/index.html" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if err != nil {
			http.Error(w, "static asset unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", contentType)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
}

type modelInfo struct {
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	Available     bool   `json:"available"`
	DefaultOutput int64  `json:"default_output_tokens"`
	MaxOutput     int64  `json:"max_output_tokens"`
	InputMargin   int64  `json:"input_margin_tokens"`
	OutputMargin  int64  `json:"output_margin_tokens"`
}

type timingView struct {
	Count        uint64  `json:"count"`
	TotalSeconds float64 `json:"total_seconds"`
	AvgMillis    float64 `json:"avg_ms"`
}

type overviewResponse struct {
	ProjectID    string                   `json:"project_id"`
	BootID       string                   `json:"boot_id"`
	Ready        bool                     `json:"ready"`
	ServerTime   time.Time                `json:"server_time"`
	Accounting   ledger.AccountingMetrics `json:"accounting"`
	Timings      map[string]timingView    `json:"timings"`
	StatusCounts map[string]int64         `json:"status_counts"`
	RecentEvents []ledger.RecentEvent     `json:"recent_events"`
	Models       []modelInfo              `json:"models"`
}

func (h *Handler) modelsInfo() []modelInfo {
	items := make([]modelInfo, 0, len(h.cfg.Models))
	for _, model := range h.cfg.Models {
		items = append(items, modelInfo{
			Name: model.Name, Provider: model.Provider, Available: model.APIKey != "",
			DefaultOutput: model.DefaultOutput, MaxOutput: model.MaxOutput,
			InputMargin: model.InputMargin, OutputMargin: model.OutputMargin,
		})
	}
	return items
}

func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/console/api/overview":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		h.handleOverview(w, r)
	case r.URL.Path == "/console/api/models":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": h.modelsInfo()})
	case r.URL.Path == "/console/api/requests":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		h.handleListRequests(w, r)
	case strings.HasPrefix(r.URL.Path, "/console/api/ledger/"):
		rest := strings.TrimPrefix(r.URL.Path, "/console/api/ledger/")
		if strings.HasSuffix(rest, "/reconcile") {
			if !requireMethod(w, r, http.MethodPost) {
				return
			}
			requestID := strings.TrimSuffix(rest, "/reconcile")
			if requestID == "" || strings.Contains(requestID, "/") {
				writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
				return
			}
			h.handleReconcile(w, r, requestID)
			return
		}
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		if rest == "" || strings.Contains(rest, "/") {
			writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
			return
		}
		h.handleGetLedger(w, r, rest)
	case r.URL.Path == "/console/api/chat/completions":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		h.handleChat(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "route not found")
	}
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return false
	}
	return true
}

func (h *Handler) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	metrics, err := h.store.GetAccountingMetrics(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read accounting metrics")
		return
	}
	counts, err := h.store.StatusCounts(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read status counts")
		return
	}
	events, err := h.store.RecentEvents(ctx, 20)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read recent ledger events")
		return
	}
	timings := h.store.TimingMetrics()
	writeJSON(w, http.StatusOK, overviewResponse{
		ProjectID: h.store.ProjectID(), BootID: h.store.BootID(), Ready: h.store.Ready(), ServerTime: time.Now(),
		Accounting: metrics,
		Timings: map[string]timingView{
			"reservation":  makeTiming(timings.ReservationCount, timings.ReservationNanoseconds),
			"settlement":   makeTiming(timings.SettlementCount, timings.SettlementNanoseconds),
			"project_lock": makeTiming(timings.ProjectLockCount, timings.ProjectLockNanoseconds),
		},
		StatusCounts: counts, RecentEvents: events, Models: h.modelsInfo(),
	})
}

func makeTiming(count uint64, nanoseconds int64) timingView {
	view := timingView{Count: count, TotalSeconds: float64(nanoseconds) / 1e9}
	if count > 0 {
		view.AvgMillis = view.TotalSeconds * 1000 / float64(count)
	}
	return view
}

func (h *Handler) handleListRequests(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit, err := optionalInt(query.Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "limit must be an integer")
		return
	}
	offset, err := optionalInt(query.Get("offset"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "offset must be an integer")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	page, err := h.store.ListRequests(ctx, ledger.RequestFilter{
		Status: query.Get("status"), ClientResult: query.Get("client_result"),
		Model: query.Get("model"), Search: query.Get("q"), Limit: limit, Offset: offset,
	})
	if err != nil {
		h.logger.Error("list ledger requests failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot list ledger requests")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) handleGetLedger(w http.ResponseWriter, r *http.Request, requestID string) {
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	view, err := h.store.Get(ctx, requestID)
	if errors.Is(err, ledger.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
		return
	}
	if err != nil {
		h.logger.Error("get ledger view failed", "request_id", requestID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read ledger")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) handleReconcile(w http.ResponseWriter, r *http.Request, requestID string) {
	r2, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/api/ledger/"+requestID+"/reconcile", r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot build reconcile request")
		return
	}
	r2.Header.Set("Content-Type", "application/json")
	r2.Header.Set("Authorization", "Bearer "+h.cfg.MaintenanceToken)
	r2.ContentLength = r.ContentLength
	h.gateway.ServeReconcile(w, r2)
}

func (h *Handler) handleChat(w http.ResponseWriter, r *http.Request) {
	r2, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/v1/chat/completions", r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot build chat request")
		return
	}
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	r2.Header.Set("Content-Type", contentType)
	r2.Header.Set("Authorization", "Bearer "+h.cfg.BusinessToken)
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		r2.Header.Set("Idempotency-Key", key)
	}
	r2.ContentLength = r.ContentLength
	h.gateway.ServeHTTP(w, r2)
}

func optionalInt(value string) (int, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	return strconv.Atoi(value)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": code, "code": code},
	})
}
