package ledger

import (
	"context"
	"errors"
	"time"

	"tally/internal/ledger/db"
)

type AccountingMetrics struct {
	ConfirmedChargedTokens    int64 `json:"confirmed_charged_tokens"`
	ConservativeChargedTokens int64 `json:"conservative_charged_tokens"`
	UnclosedFrozenTokens      int64 `json:"unclosed_frozen_tokens"`
	Quota                     Quota `json:"quota"`
}

func (s *Store) RecoverStartup(ctx context.Context, reconcileWindow, finalizeGrace time.Duration) error {
	attempts, err := s.queries.ListStartupAttempts(ctx, db.ListStartupAttemptsParams{ProjectID: s.projectID, BootID: s.bootID})
	if err != nil {
		return err
	}
	for _, attempt := range attempts {
		if attempt.Status == StatusUncertain {
			continue
		}
		if err := s.recoverAttempt(ctx, attempt.RequestID, attempt.AttemptID, attempt.Status, reconcileWindow); err != nil {
			return err
		}
	}
	return s.RecoverDue(ctx, reconcileWindow, finalizeGrace)
}

func (s *Store) RecoverDue(ctx context.Context, reconcileWindow, finalizeGrace time.Duration) error {
	attempts, err := s.queries.ListDueAttempts(ctx, db.ListDueAttemptsParams{
		ProjectID: s.projectID, Column2: finalizeGrace.Microseconds(),
	})
	if err != nil {
		return err
	}
	var result error
	for _, attempt := range attempts {
		err := s.recoverAttempt(ctx, attempt.RequestID, attempt.AttemptID, attempt.Status, reconcileWindow)
		if err != nil && !errors.Is(err, ErrInvalidTransition) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Store) recoverAttempt(ctx context.Context, requestID, attemptID, status string, reconcileWindow time.Duration) error {
	switch status {
	case StatusReserved:
		return s.Release(ctx, requestID, attemptID, ClientFailed)
	case StatusInFlight:
		return s.MarkUncertain(ctx, requestID, attemptID, ClientIncomplete, time.Now().Add(reconcileWindow))
	case StatusUncertain:
		return s.ConservativeSettle(ctx, requestID, attemptID)
	default:
		return nil
	}
}

func (s *Store) ConservativeSettle(ctx context.Context, requestID, attemptID string) error {
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, attemptID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if attempt.Status == StatusConservative {
		return nil
	}
	if attempt.Status != StatusUncertain {
		return ErrInvalidTransition
	}
	if _, err := q.SettleQuota(ctx, db.SettleQuotaParams{
		ProjectID: s.projectID, FrozenTokens: attempt.ReservedTokens, ChargedTokens: attempt.ReservedTokens,
	}); err != nil {
		return err
	}
	if _, err := q.ConservativeSettleAttempt(ctx, attemptID); err != nil {
		return err
	}
	if err := appendEventActor(ctx, q, attemptID, "CONSERVATIVE_SETTLED", -attempt.ReservedTokens, attempt.ReservedTokens, "", "recovery"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) GetAccountingMetrics(ctx context.Context) (AccountingMetrics, error) {
	row, err := s.queries.GetAccountingMetrics(ctx, s.projectID)
	if err != nil {
		return AccountingMetrics{}, err
	}
	quota, err := s.GetQuota(ctx)
	if err != nil {
		return AccountingMetrics{}, err
	}
	return AccountingMetrics{
		ConfirmedChargedTokens: row.ConfirmedChargedTokens, ConservativeChargedTokens: row.ConservativeChargedTokens,
		UnclosedFrozenTokens: row.UnclosedFrozenTokens, Quota: quota,
	}, nil
}
