package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tally/internal/ledger/db"
)

type Evidence struct {
	AttemptID            string    `json:"attempt_id"`
	Provider             string    `json:"provider"`
	ProviderAccountScope string    `json:"provider_account_scope"`
	Model                string    `json:"model"`
	ProviderRequestID    string    `json:"provider_request_id"`
	Source               string    `json:"source"`
	RecordedAt           time.Time `json:"recorded_at"`
	Usage
}

type ReconcileResult struct {
	RequestID        string `json:"request_id"`
	AttemptID        string `json:"attempt_id"`
	Status           string `json:"accounting_status"`
	ChargedTokens    int64  `json:"charged_tokens"`
	AdjustmentTokens int64  `json:"adjustment_tokens"`
	Duplicate        bool   `json:"duplicate"`
}

func (s *Store) Reconcile(ctx context.Context, requestID string, evidence Evidence) (ReconcileResult, error) {
	if !s.ready.Load() {
		return ReconcileResult{}, ErrNotReady
	}
	if err := validateEvidence(evidence); err != nil {
		return ReconcileResult{}, err
	}
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, evidence.AttemptID)
	if errors.Is(err, pgx.ErrNoRows) {
		_, lookupErr := s.queries.FindAdmissionByRequestID(ctx, db.FindAdmissionByRequestIDParams{ProjectID: s.projectID, RequestID: requestID})
		if lookupErr == nil {
			return ReconcileResult{}, ErrEvidenceConflict
		}
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			return ReconcileResult{}, ErrNotFound
		}
		return ReconcileResult{}, lookupErr
	}
	if err != nil {
		return ReconcileResult{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if attempt.Provider != evidence.Provider || attempt.ProviderAccountScope != evidence.ProviderAccountScope || attempt.Model != evidence.Model ||
		(attempt.ProviderRequestID.Valid && attempt.ProviderRequestID.String != evidence.ProviderRequestID) {
		return ReconcileResult{}, ErrEvidenceConflict
	}
	lookup := db.GetProviderEvidenceParams{
		Provider: evidence.Provider, ProviderAccountScope: evidence.ProviderAccountScope, ProviderRequestID: evidence.ProviderRequestID,
	}
	existing, err := q.GetProviderEvidence(ctx, lookup)
	if err == nil {
		if existing.AttemptID != evidence.AttemptID || existing.Source != evidence.Source ||
			!existing.RecordedAt.Time.Equal(evidence.RecordedAt) || existing.InputTokens != evidence.InputTokens ||
			existing.OutputTokens != evidence.OutputTokens || existing.TotalTokens != evidence.TotalTokens {
			return ReconcileResult{}, ErrEvidenceConflict
		}
		return ReconcileResult{
			RequestID: requestID, AttemptID: evidence.AttemptID, Status: attempt.Status,
			ChargedTokens: attempt.ChargedTokens, Duplicate: true,
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ReconcileResult{}, err
	}
	if attempt.Status == StatusReserved || attempt.Status == StatusReleased {
		return ReconcileResult{}, ErrEvidenceConflict
	}
	adjustment, err := s.applyUsage(ctx, q, attempt, evidence.Usage, evidence.Source+":"+evidence.ProviderRequestID, "maintainer")
	if err != nil {
		return ReconcileResult{}, err
	}
	if err := q.InsertProviderEvidence(ctx, db.InsertProviderEvidenceParams{
		Provider: evidence.Provider, ProviderAccountScope: evidence.ProviderAccountScope,
		ProviderRequestID: evidence.ProviderRequestID, AttemptID: evidence.AttemptID,
		Source: evidence.Source, RecordedAt: timestamp(evidence.RecordedAt), InputTokens: evidence.InputTokens,
		OutputTokens: evidence.OutputTokens, TotalTokens: evidence.TotalTokens,
	}); err != nil {
		return ReconcileResult{}, err
	}
	if _, err := q.BindProviderRequestID(ctx, db.BindProviderRequestIDParams{AttemptID: evidence.AttemptID, ProviderRequestID: text(evidence.ProviderRequestID)}); err != nil {
		return ReconcileResult{}, ErrEvidenceConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return ReconcileResult{}, err
	}
	return ReconcileResult{
		RequestID: requestID, AttemptID: evidence.AttemptID, Status: StatusSettled,
		ChargedTokens: evidence.TotalTokens, AdjustmentTokens: adjustment,
	}, nil
}

func validateEvidence(evidence Evidence) error {
	for name, value := range map[string]string{
		"attempt_id": evidence.AttemptID, "provider": evidence.Provider,
		"provider_account_scope": evidence.ProviderAccountScope, "model": evidence.Model,
		"provider_request_id": evidence.ProviderRequestID, "source": evidence.Source,
	} {
		if value == "" || strings.TrimSpace(value) != value {
			return fmt.Errorf("%w: %s must be a non-empty trimmed string", ErrInvalidEvidence, name)
		}
	}
	if evidence.Source != "provider_audit" {
		return fmt.Errorf("%w: unsupported evidence source", ErrInvalidEvidence)
	}
	if evidence.RecordedAt.IsZero() {
		return fmt.Errorf("%w: recorded_at is required", ErrInvalidEvidence)
	}
	if !validUsage(evidence.Usage) {
		return fmt.Errorf("%w: token counts must be non-negative integers and total_tokens must equal input_tokens + output_tokens", ErrInvalidEvidence)
	}
	return nil
}
