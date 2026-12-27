package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"tally/internal/ledger"
)

func (h *Handler) ServeReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	requestID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/ledger/"), "/reconcile")
	if requestID == "" || strings.Contains(requestID, "/") || !strings.HasSuffix(r.URL.Path, "/reconcile") {
		writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
		return
	}
	var evidence ledger.Evidence
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&evidence); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_evidence", "evidence must be one valid JSON object with known fields")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeError(w, http.StatusUnprocessableEntity, "invalid_evidence", "evidence body must contain exactly one JSON object")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	result, err := h.ledger.Reconcile(ctx, requestID, evidence)
	switch {
	case errors.Is(err, ledger.ErrInvalidEvidence):
		writeError(w, http.StatusUnprocessableEntity, "invalid_evidence", err.Error())
	case errors.Is(err, ledger.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "ledger request not found")
	case errors.Is(err, ledger.ErrEvidenceConflict), errors.Is(err, ledger.ErrUsageConflict), errors.Is(err, ledger.ErrInvalidTransition):
		h.logger.Warn("evidence rejected", "request_id", requestID, "attempt_id", evidence.AttemptID, "error", err)
		writeError(w, http.StatusConflict, "evidence_conflict", "evidence ownership or confirmed usage conflicts with the recorded attempt")
	case err != nil:
		h.logger.Error("evidence import failed", "request_id", requestID, "attempt_id", evidence.AttemptID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot confirm evidence import")
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			ledger.ReconcileResult
			LedgerURL string `json:"ledger_url"`
		}{ReconcileResult: result, LedgerURL: "/api/ledger/" + result.RequestID})
	}
}

func (h *Handler) ServeMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.AccountingTimeout)
	defer cancel()
	metrics, err := h.ledger.GetAccountingMetrics(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounting_unavailable", "cannot read accounting metrics")
		return
	}
	timings := h.ledger.TimingMetrics()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w,
		"tally_reservation_duration_seconds_sum %.9f\n"+
			"tally_reservation_duration_seconds_count %d\n"+
			"tally_settlement_duration_seconds_sum %.9f\n"+
			"tally_settlement_duration_seconds_count %d\n"+
			"tally_project_lock_wait_seconds_sum %.9f\n"+
			"tally_project_lock_wait_seconds_count %d\n"+
			"tally_confirmed_charged_tokens %d\n"+
			"tally_conservative_charged_tokens %d\n"+
			"tally_unclosed_frozen_tokens %d\n"+
			"tally_budget_tokens %d\n"+
			"tally_frozen_tokens %d\n"+
			"tally_charged_tokens %d\n"+
			"tally_net_tokens %d\n"+
			"tally_available_tokens %d\n"+
			"tally_debt_tokens %d\n",
		float64(timings.ReservationNanoseconds)/1e9, timings.ReservationCount,
		float64(timings.SettlementNanoseconds)/1e9, timings.SettlementCount,
		float64(timings.ProjectLockNanoseconds)/1e9, timings.ProjectLockCount,
		metrics.ConfirmedChargedTokens, metrics.ConservativeChargedTokens, metrics.UnclosedFrozenTokens,
		metrics.Quota.BudgetTokens, metrics.Quota.FrozenTokens, metrics.Quota.ChargedTokens,
		metrics.Quota.NetTokens, metrics.Quota.AvailableTokens, metrics.Quota.DebtTokens,
	)
}
