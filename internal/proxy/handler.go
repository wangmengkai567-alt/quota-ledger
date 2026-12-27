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
	"math"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"tally/internal/chat"
	"tally/internal/config"
	"tally/internal/ledger"
	"tally/internal/metering"
)

type Handler struct {
	cfg      config.Config
	models   map[string]config.Model
	metering *metering.Registry
	ledger   *ledger.Store
	client   *http.Client
	logger   *slog.Logger
	bootID   string
	runCtx   context.Context
}

func New(cfg config.Config, meter *metering.Registry, store *ledger.Store, logger *slog.Logger, runCtx context.Context) *Handler {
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
	return &Handler{cfg: cfg, models: models, metering: meter, ledger: store, client: client, logger: logger, bootID: store.BootID(), runCtx: runCtx}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/ledger/") {
		h.serveLedger(w, r)
		return
	}
	if r.URL.Path != "/v1/chat/completions" {
		writeError(w, http.StatusNotFound, "not_found", "route not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	h.serveChat(w, r)
}

func (h *Handler) serveChat(w http.ResponseWriter, r *http.Request) {
	requestID := newRequestID()
	w.Header().Set("X-Request-Id", requestID)
	clientResult := func(fallback string) string {
		if r.Context().Err() != nil {
			return ledger.ClientDisconnected
		}
		return fallback
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.RequestTimeout)
	defer cancel()
	stopInstanceCancellation := context.AfterFunc(h.runCtx, cancel)
	defer stopInstanceCancellation()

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
	idempotencyKey, err := requestIdempotencyKey(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	estimate, err := h.metering.Estimate(ctx, request.Model, request.EnableThinking, request.Messages)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "metering_unavailable", err.Error())
		return
	}
	reserved, err := reserveTokens(estimate.InputTokens, model.InputMargin, request.OutputTokens, model.OutputMargin)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	w.Header().Set("X-Input-Estimate", fmt.Sprintf("%d", estimate.InputTokens))
	w.Header().Set("X-Input-Content-Tokens", fmt.Sprintf("%d", estimate.ContentTokens))
	w.Header().Set("X-Input-Overhead-Tokens", fmt.Sprintf("%d", estimate.OverheadTokens))
	w.Header().Set("X-Reserved-Tokens", fmt.Sprintf("%d", reserved))

	attemptID := newRequestID()
	admission, err := h.ledger.Reserve(ctx, ledger.ReserveParams{
		RequestID: requestID, AttemptID: attemptID, BootID: h.bootID,
		IdempotencyKey: idempotencyKey, RequestDigest: request.Digest,
		Provider: model.Provider, ProviderAccountScope: model.ProviderAccountScope,
		Model: model.Name, RequestDeadline: time.Now().Add(h.cfg.RequestTimeout),
		MeteringVersion: model.MeteringVersion, InputContentTokens: estimate.ContentTokens,
		InputOverheadTokens: estimate.OverheadTokens, InputMarginTokens: model.InputMargin,
		OutputLimitTokens: request.OutputTokens, OutputMarginTokens: model.OutputMargin,
		ReservedTokens: reserved,
	})
	if errors.Is(err, ledger.ErrIdempotencyConflict) {
		writeDuplicate(w, admission, "idempotency_conflict", "idempotency key belongs to a different request", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		writeError(w, http.StatusPaymentRequired, "insufficient_quota", "available token quota is below the required reservation")
		return
	}
	if err != nil {
		h.logger.Error("reservation failed", "request_id", requestID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm token reservation")
		return
	}
	if admission.Existing {
		writeDuplicate(w, admission, "duplicate_request", "request with this idempotency key was already admitted", http.StatusConflict)
		return
	}
	requestID = admission.RequestID
	attemptID = admission.AttemptID
	accounted := false
	defer func() {
		if !accounted {
			if err := h.uncertain(requestID, attemptID, clientResult(ledger.ClientIncomplete)); err != nil && !errors.Is(err, ledger.ErrInvalidTransition) {
				h.logger.Error("cannot mark interrupted request uncertain", "request_id", requestID, "attempt_id", attemptID, "error", err)
			}
		}
	}()

	upstreamBody, err := request.UpstreamBody(model.Provider)
	if err != nil {
		if err := h.release(requestID, attemptID, clientResult(ledger.ClientFailed)); err == nil {
			accounted = true
		}
		writeError(w, http.StatusInternalServerError, "upstream_configuration_error", "cannot adapt upstream request")
		return
	}
	upstreamRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(model.BaseURL, "/")+"/chat/completions", bytes.NewReader(upstreamBody))
	if err != nil {
		if err := h.release(requestID, attemptID, clientResult(ledger.ClientFailed)); err == nil {
			accounted = true
		}
		writeError(w, http.StatusInternalServerError, "upstream_configuration_error", "cannot create upstream request")
		return
	}
	upstreamRequest.Body = io.NopCloser(bytes.NewReader(upstreamBody))
	upstreamRequest.GetBody = nil
	upstreamRequest.ContentLength = int64(len(upstreamBody))
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json, text/event-stream")
	upstreamRequest.Header.Set("Authorization", "Bearer "+model.APIKey)
	if model.Provider == "bailian" || model.Provider == "mock" {
		upstreamRequest.Header.Set("X-DashScope-Custom-Data", attemptID)
	}
	upstreamRequest.Header.Set("User-Agent", "tally-p5/1.0")

	if err := h.ledger.BeginInFlight(ctx, requestID, attemptID, h.bootID); err != nil {
		if releaseErr := h.release(requestID, attemptID, clientResult(ledger.ClientFailed)); releaseErr == nil {
			accounted = true
		} else if uncertainErr := h.uncertain(requestID, attemptID, clientResult(ledger.ClientFailed)); uncertainErr == nil {
			accounted = true
		} else if !errors.Is(uncertainErr, ledger.ErrInvalidTransition) {
			h.logger.Error("cannot close failed send permission", "request_id", requestID, "attempt_id", attemptID, "error", uncertainErr)
		}
		h.logger.Error("cannot acquire send permission", "request_id", requestID, "attempt_id", attemptID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm upstream send permission")
		return
	}

	if !h.ledger.Ready() {
		if err := h.uncertain(requestID, attemptID, clientResult(ledger.ClientFailed)); err == nil {
			accounted = true
		}
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "instance is no longer ready to send upstream")
		return
	}
	response, err := h.client.Do(upstreamRequest)
	if err != nil {
		result := clientResult(ledger.ClientIncomplete)
		var dialErr *net.OpError
		if errors.As(err, &dialErr) && dialErr.Op == "dial" {
			if releaseErr := h.release(requestID, attemptID, result); releaseErr != nil {
				h.logger.Error("dial-failed request release failed", "request_id", requestID, "attempt_id", attemptID, "error", releaseErr)
			} else {
				accounted = true
			}
		}
		if !accounted {
			if markErr := h.uncertain(requestID, attemptID, result); markErr == nil {
				accounted = true
			}
		}
		if r.Context().Err() == nil {
			var netErr net.Error
			timeout := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
			if !accounted {
				writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm accounting state")
			} else if timeout {
				writeError(w, http.StatusGatewayTimeout, "upstream_timeout", "upstream request timed out")
			} else {
				writeError(w, http.StatusBadGateway, "upstream_unavailable", "upstream request failed")
			}
			h.logger.Warn("upstream request failed", "request_id", requestID, "model", request.Model, "error", err)
		}
		return
	}
	defer response.Body.Close()
	if upstreamID := response.Header.Get("x-request-id"); upstreamID != "" {
		w.Header().Set("X-Upstream-Request-Id", upstreamID)
		h.recordProviderRequestID(attemptID, upstreamID)
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		if err := h.release(requestID, attemptID, clientResult(ledger.ClientFailed)); err != nil {
			writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm accounting state")
			return
		}
		accounted = true
		writeError(w, http.StatusBadGateway, "upstream_redirect", "upstream redirects are not followed")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			if err := h.release(requestID, attemptID, clientResult(ledger.ClientFailed)); err != nil {
				writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm accounting state")
				return
			}
		} else if err := h.uncertain(requestID, attemptID, clientResult(ledger.ClientFailed)); err != nil {
			writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm accounting state")
			return
		}
		accounted = true
		h.relayUpstreamError(w, ctx, response)
		return
	}
	if request.Stream {
		accounted = h.proxyStream(w, ctx, r.Context(), response, request, requestID, attemptID)
	} else {
		accounted = h.proxyJSON(w, ctx, r.Context(), response, requestID, attemptID)
	}
	h.logger.Info("request completed", "request_id", requestID, "attempt_id", attemptID, "model", request.Model, "stream", request.Stream, "input_estimate", estimate.InputTokens, "reserved_tokens", reserved, "duration", time.Since(started))
}

func (h *Handler) proxyJSON(w http.ResponseWriter, ctx, clientCtx context.Context, response *http.Response, requestID, attemptID string) bool {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return h.rejectWithUncertain(w, requestID, attemptID, "upstream did not return JSON")
	}
	body, err := readLimited(ctx, response.Body, h.cfg.MaxResponseBytes, h.cfg.ReadIdleTimeout)
	if err != nil || !json.Valid(body) {
		h.logger.Warn("invalid upstream JSON", "request_id", requestID, "error", err)
		result := ledger.ClientFailed
		if clientCtx.Err() != nil {
			result = ledger.ClientDisconnected
		}
		return h.rejectWithUncertainResult(w, requestID, attemptID, "cannot read a valid bounded JSON response", result)
	}
	var envelope struct {
		ID    string          `json:"id"`
		Usage json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(body, &envelope)
	h.recordProviderStreamID(attemptID, envelope.ID)
	usage, present, valid := parseUsage(envelope.Usage)
	if present && valid {
		if err := h.settle(requestID, attemptID, usage); err != nil {
			h.logger.Error("JSON settlement failed", "request_id", requestID, "error", err)
			writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm usage settlement")
			return false
		}
	} else {
		if err := h.uncertain(requestID, attemptID, ledger.ClientPending); err != nil {
			writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm uncertain accounting state")
			return false
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(h.cfg.WriteTimeout))
	_, err = w.Write(body)
	_ = controller.SetWriteDeadline(time.Time{})
	result := ledger.ClientCompleted
	if err != nil {
		result = ledger.ClientDisconnected
		h.logger.Info("downstream JSON write failed", "request_id", requestID, "error", err)
	}
	h.setClientResult(requestID, result)
	return true
}

type pendingEvent struct {
	raw      []byte
	data     string
	isDone   bool
	hasUsage bool
}

func (h *Handler) proxyStream(w http.ResponseWriter, ctx, clientCtx context.Context, response *http.Response, request chat.Request, requestID, attemptID string) bool {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/event-stream" {
		return h.rejectWithUncertain(w, requestID, attemptID, "upstream did not return an SSE stream")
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
	var usage *ledger.Usage
	usageInvalid := false
	sawUsage := false
	sawDone := false
	holding := false
	invalidTail := false
	disconnected := false
	lastStreamID := ""
	pending := make([]pendingEvent, 0, 2)
	for scanner.Scan() {
		raw := bytes.Clone(scanner.Bytes())
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		data, err := eventData(raw)
		if err != nil {
			h.logger.Warn("invalid SSE event", "request_id", requestID, "error", err)
			break
		}
		item := pendingEvent{raw: raw, data: data}
		if strings.TrimSpace(data) == "[DONE]" {
			item.isDone = true
		} else if data != "" {
			var envelope struct {
				ID    string          `json:"id"`
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal([]byte(data), &envelope) == nil {
				if envelope.ID != "" && envelope.ID != lastStreamID {
					if err := h.recordProviderStreamID(attemptID, envelope.ID); err == nil || errors.Is(err, ledger.ErrEvidenceConflict) {
						lastStreamID = envelope.ID
					}
				}
				parsed, present, valid := parseUsage(envelope.Usage)
				if present {
					item.hasUsage = true
					if !valid {
						usageInvalid = true
					} else if usage != nil && *usage != parsed {
						usageInvalid = true
					} else {
						copy := parsed
						usage = &copy
					}
				}
			}
		}
		if holding {
			secondTrailer := item.isDone && !sawDone || item.hasUsage && !sawUsage
			if !secondTrailer {
				usageInvalid = true
				invalidTail = true
				h.logger.Warn("unexpected SSE event after final trailer", "request_id", requestID, "attempt_id", attemptID)
				break
			}
		}
		if item.isDone {
			sawDone = true
			holding = true
		}
		if item.hasUsage {
			sawUsage = true
			holding = true
		}
		if holding {
			pending = append(pending, item)
			continue
		}
		event, err := normalizeEvent(raw)
		if err != nil {
			h.logger.Warn("invalid SSE encoding", "request_id", requestID, "error", err)
			break
		}
		if err := writeStreamEvent(controller, w, event, h.cfg.WriteTimeout); err != nil {
			disconnected = true
			h.logger.Info("downstream stream closed", "request_id", requestID, "error", err)
			break
		}
		events++
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		h.logger.Warn("upstream stream ended abnormally", "request_id", requestID, "error", err)
	}
	if clientCtx.Err() != nil {
		disconnected = true
	}
	if usage != nil && !usageInvalid {
		if err := h.settle(requestID, attemptID, *usage); err != nil {
			h.logger.Error("stream settlement failed", "request_id", requestID, "error", err)
			h.writeStreamAccountingError(w, controller, requestID)
			return false
		}
	} else {
		if err := h.uncertain(requestID, attemptID, ledger.ClientPending); err != nil {
			h.logger.Error("stream uncertain transition failed", "request_id", requestID, "error", err)
			h.writeStreamAccountingError(w, controller, requestID)
			return false
		}
	}
	writeFailed := disconnected
	for _, item := range pending {
		if writeFailed {
			break
		}
		raw := item.raw
		if item.hasUsage && !request.UsageRequested && !item.isDone {
			var err error
			raw, err = withoutUsage(raw)
			if err != nil {
				h.logger.Warn("cannot remove upstream usage", "request_id", requestID, "error", err)
				writeFailed = true
				break
			}
		}
		event, err := normalizeEvent(raw)
		if err == nil {
			err = writeStreamEvent(controller, w, event, h.cfg.WriteTimeout)
		}
		if err != nil {
			writeFailed = true
			disconnected = true
			break
		}
		events++
	}
	result := ledger.ClientCompleted
	if writeFailed || !sawDone || invalidTail {
		result = ledger.ClientIncomplete
	}
	if disconnected || clientCtx.Err() != nil {
		result = ledger.ClientDisconnected
	}
	h.setClientResult(requestID, result)
	h.logger.Info("stream summary", "request_id", requestID, "events", events, "usage_received", usage != nil && !usageInvalid, "done_received", sawDone)
	return true
}

func (h *Handler) serveLedger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	requestID := strings.TrimPrefix(r.URL.Path, "/api/ledger/")
	if requestID == "" || strings.Contains(requestID, "/") {
		writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	view, err := h.ledger.Get(ctx, requestID)
	if errors.Is(err, ledger.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read ledger")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(view)
}

func (h *Handler) rejectWithUncertain(w http.ResponseWriter, requestID, attemptID, message string) bool {
	return h.rejectWithUncertainResult(w, requestID, attemptID, message, ledger.ClientFailed)
}

func (h *Handler) rejectWithUncertainResult(w http.ResponseWriter, requestID, attemptID, message, clientResult string) bool {
	if err := h.uncertain(requestID, attemptID, clientResult); err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm accounting state")
		return false
	}
	writeError(w, http.StatusBadGateway, "invalid_upstream_response", message)
	return true
}

func (h *Handler) settle(requestID, attemptID string, usage ledger.Usage) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	return h.ledger.Settle(ctx, requestID, attemptID, usage)
}

func (h *Handler) uncertain(requestID, attemptID, result string) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	return h.ledger.MarkUncertain(ctx, requestID, attemptID, result, time.Now().Add(h.cfg.ReconcileWindow))
}

func (h *Handler) release(requestID, attemptID, clientResult string) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	if err := h.ledger.Release(ctx, requestID, attemptID, clientResult); err != nil {
		h.logger.Error("reservation release failed", "request_id", requestID, "attempt_id", attemptID, "error", err)
		return err
	}
	return nil
}

func (h *Handler) setClientResult(requestID, result string) {
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	if err := h.ledger.SetClientResult(ctx, requestID, result); err != nil {
		h.logger.Error("client result update failed", "request_id", requestID, "error", err)
	}
}

func (h *Handler) recordProviderRequestID(attemptID, value string) {
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	if err := h.ledger.RecordProviderRequestID(ctx, attemptID, value); err != nil {
		h.logger.Warn("provider request ID save failed", "attempt_id", attemptID, "error", err)
	}
}

func (h *Handler) recordProviderStreamID(attemptID, value string) error {
	if value == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.AccountingTimeout)
	defer cancel()
	if err := h.ledger.RecordProviderStreamID(ctx, attemptID, value); err != nil {
		h.logger.Warn("provider stream ID save failed", "attempt_id", attemptID, "error", err)
		return err
	}
	return nil
}

func (h *Handler) writeStreamAccountingError(w http.ResponseWriter, controller *http.ResponseController, requestID string) {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": "accounting state could not be confirmed", "type": "accounting_unavailable",
			"request_id": requestID, "retryable": false,
		},
	})
	event := append([]byte("data: "), payload...)
	event = append(event, '\n', '\n')
	_ = writeStreamEvent(controller, w, event, h.cfg.WriteTimeout)
}

func writeStreamEvent(controller *http.ResponseController, w http.ResponseWriter, event []byte, timeout time.Duration) error {
	if err := controller.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	_, err := w.Write(event)
	if err == nil {
		err = controller.Flush()
	}
	_ = controller.SetWriteDeadline(time.Time{})
	return err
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

func requestIdempotencyKey(r *http.Request) (*string, error) {
	value := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if value == "" {
		return nil, nil
	}
	if len(value) > 255 {
		return nil, errors.New("Idempotency-Key cannot exceed 255 bytes")
	}
	return &value, nil
}

func reserveTokens(values ...int64) (int64, error) {
	total := int64(0)
	for _, value := range values {
		if value < 0 || total > math.MaxInt64-value {
			return 0, errors.New("token reservation is invalid or overflows int64")
		}
		total += value
	}
	if total <= 0 {
		return 0, errors.New("token reservation must be positive")
	}
	return total, nil
}

func writeDuplicate(w http.ResponseWriter, admission ledger.Admission, code, message string, status int) {
	w.Header().Set("X-Request-Id", admission.RequestID)
	w.Header().Set("x-should-retry", "false")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":      map[string]any{"message": message, "type": code, "code": code},
		"request_id": admission.RequestID, "status": admission.Status,
		"ledger_url": "/api/ledger/" + admission.RequestID, "retryable": false,
	})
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
