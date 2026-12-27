package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"tally/internal/chat"
	"tally/internal/config"
	"tally/internal/metering"
)

type Handler struct {
	cfg      config.Config
	models   map[string]config.Model
	metering *metering.Registry
	client   *http.Client
	logger   *slog.Logger
}

func New(cfg config.Config, meter *metering.Registry, logger *slog.Logger) *Handler {
	models := make(map[string]config.Model, len(cfg.Models))
	for _, model := range cfg.Models {
		models[model.Name] = model
	}
	dialer := &net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   cfg.ConnectTimeout,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
		ExpectContinueTimeout: time.Second,
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Handler{cfg: cfg, models: models, metering: meter, client: client, logger: logger}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" {
		writeError(w, http.StatusNotFound, "not_found", "route not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	requestID := newRequestID()
	w.Header().Set("X-Request-Id", requestID)
	started := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.RequestTimeout)
	defer cancel()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.cfg.MaxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds size limit")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		}
		return
	}
	var raw struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &raw)
	model, configured := h.models[raw.Model]
	if !configured {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "unknown model")
		return
	}
	if model.APIKey == "" {
		writeError(w, http.StatusServiceUnavailable, "model_unavailable", "model credentials are not configured")
		return
	}
	request, err := chat.Parse(body, model.DefaultOutput, model.MaxOutput)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	estimate, err := h.metering.Estimate(ctx, request.Model, request.EnableThinking, request.Messages)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "metering_unavailable", err.Error())
		return
	}
	w.Header().Set("X-Input-Estimate", fmt.Sprintf("%d", estimate.InputTokens))
	w.Header().Set("X-Input-Content-Tokens", fmt.Sprintf("%d", estimate.ContentTokens))
	w.Header().Set("X-Input-Overhead-Tokens", fmt.Sprintf("%d", estimate.OverheadTokens))

	upstreamRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(model.BaseURL, "/")+"/chat/completions", bytes.NewReader(request.Body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "upstream_configuration_error", "cannot create upstream request")
		return
	}
	upstreamRequest.Body = io.NopCloser(bytes.NewReader(request.Body))
	upstreamRequest.GetBody = nil
	upstreamRequest.ContentLength = int64(len(request.Body))
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json, text/event-stream")
	upstreamRequest.Header.Set("Authorization", "Bearer "+model.APIKey)
	upstreamRequest.Header.Set("X-DashScope-Custom-Data", requestID)
	upstreamRequest.Header.Set("User-Agent", "tally-p1/1.0")

	response, err := h.client.Do(upstreamRequest)
	if err != nil {
		if r.Context().Err() != nil {
			h.logger.Info("client cancelled before upstream response", "request_id", requestID, "model", request.Model)
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeError(w, http.StatusGatewayTimeout, "upstream_timeout", "upstream request timed out")
		} else {
			writeError(w, http.StatusBadGateway, "upstream_unavailable", "upstream request failed")
		}
		h.logger.Warn("upstream request failed", "request_id", requestID, "model", request.Model, "error", err)
		return
	}
	defer response.Body.Close()
	if upstreamID := response.Header.Get("x-request-id"); upstreamID != "" {
		w.Header().Set("X-Upstream-Request-Id", upstreamID)
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		writeError(w, http.StatusBadGateway, "upstream_redirect", "upstream redirects are not followed")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		h.relayUpstreamError(w, ctx, response)
		return
	}
	if request.Stream {
		h.proxyStream(w, ctx, response, requestID, request.Model)
	} else {
		h.proxyJSON(w, ctx, response, requestID, request.Model)
	}
	h.logger.Info("request completed", "request_id", requestID, "model", request.Model, "stream", request.Stream, "input_estimate", estimate.InputTokens, "duration", time.Since(started))
}

func (h *Handler) proxyJSON(w http.ResponseWriter, ctx context.Context, response *http.Response, requestID, model string) {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		writeError(w, http.StatusBadGateway, "invalid_upstream_response", "upstream did not return JSON")
		return
	}
	body, err := readLimited(ctx, response.Body, h.cfg.MaxResponseBytes, h.cfg.ReadIdleTimeout)
	if err != nil || !json.Valid(body) {
		writeError(w, http.StatusBadGateway, "invalid_upstream_response", "cannot read a valid bounded JSON response")
		h.logger.Warn("invalid upstream JSON", "request_id", requestID, "model", model, "error", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(h.cfg.WriteTimeout))
	_, err = w.Write(body)
	_ = controller.SetWriteDeadline(time.Time{})
	if err != nil {
		h.logger.Info("downstream JSON write failed", "request_id", requestID, "error", err)
	}
}

func (h *Handler) proxyStream(w http.ResponseWriter, ctx context.Context, response *http.Response, requestID, model string) {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/event-stream" {
		writeError(w, http.StatusBadGateway, "invalid_upstream_response", "upstream did not return an SSE stream")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	reader := newIdleReader(ctx, response.Body, h.cfg.ReadIdleTimeout)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), h.cfg.MaxEventBytes)
	scanner.Split(splitSSE)
	events := 0
	sawUsage := false
	sawDone := false
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		data, err := eventData(raw)
		if err != nil {
			h.logger.Warn("invalid SSE event", "request_id", requestID, "error", err)
			return
		}
		if strings.TrimSpace(data) == "[DONE]" {
			sawDone = true
		} else if data != "" {
			var envelope struct {
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal([]byte(data), &envelope) == nil && len(envelope.Usage) > 0 && string(envelope.Usage) != "null" {
				sawUsage = true
			}
		}
		event, err := normalizeEvent(raw)
		if err != nil {
			h.logger.Warn("invalid SSE encoding", "request_id", requestID, "error", err)
			return
		}
		if err := controller.SetWriteDeadline(time.Now().Add(h.cfg.WriteTimeout)); err != nil {
			return
		}
		_, writeErr := w.Write(event)
		if writeErr == nil {
			writeErr = controller.Flush()
		}
		_ = controller.SetWriteDeadline(time.Time{})
		if writeErr != nil {
			h.logger.Info("downstream stream closed", "request_id", requestID, "error", writeErr)
			return
		}
		events++
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		h.logger.Warn("upstream stream ended abnormally", "request_id", requestID, "model", model, "error", err)
	}
	h.logger.Info("stream summary", "request_id", requestID, "events", events, "usage_received", sawUsage, "done_received", sawDone)
}

func (h *Handler) relayUpstreamError(w http.ResponseWriter, ctx context.Context, response *http.Response) {
	body, err := readLimited(ctx, response.Body, h.cfg.MaxResponseBytes, h.cfg.ReadIdleTimeout)
	if err == nil && json.Valid(body) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(body)
		return
	}
	writeError(w, http.StatusBadGateway, "upstream_error", "upstream returned an unreadable error response")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": code, "code": code},
	})
}

func newRequestID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic(err)
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}
