package ledger

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"tally/internal/ledger/db"
)

//go:embed migrations/*.up.sql
var migrations embed.FS

var (
	ErrInsufficientFunds   = errors.New("insufficient token quota")
	ErrIdempotencyConflict = errors.New("idempotency key belongs to a different request")
	ErrNotFound            = errors.New("request not found")
	ErrInvalidTransition   = errors.New("invalid accounting state transition")
	ErrNotReady            = errors.New("gateway instance is not ready")
	ErrEvidenceConflict    = errors.New("usage evidence conflicts with the recorded attempt")
	ErrInvalidEvidence     = errors.New("invalid usage evidence")
	ErrUsageConflict       = errors.New("confirmed usage conflicts with the recorded usage")
)

const (
	StatusReserved     = "RESERVED"
	StatusInFlight     = "IN_FLIGHT"
	StatusUncertain    = "UNCERTAIN"
	StatusReleased     = "RELEASED"
	StatusSettled      = "SETTLED"
	StatusConservative = "CONSERVATIVE_SETTLED"
	ClientPending      = "PENDING"
	ClientCompleted    = "COMPLETED"
	ClientDisconnected = "DISCONNECTED"
	ClientIncomplete   = "INCOMPLETE"
	ClientFailed       = "FAILED"
)

type Store struct {
	pool              *pgxpool.Pool
	queries           *db.Queries
	projectID         string
	lockMu            sync.Mutex
	lockConn          *pgx.Conn
	lockLost          chan struct{}
	closing           atomic.Bool
	ready             atomic.Bool
	bootID            string
	reservationTiming timingMetric
	settlementTiming  timingMetric
	projectLockTiming timingMetric
}

type ReserveParams struct {
	RequestID            string
	AttemptID            string
	BootID               string
	IdempotencyKey       *string
	RequestDigest        string
	Provider             string
	ProviderAccountScope string
	Model                string
	RequestDeadline      time.Time
	MeteringVersion      string
	InputContentTokens   int64
	InputOverheadTokens  int64
	InputMarginTokens    int64
	OutputLimitTokens    int64
	OutputMarginTokens   int64
	ReservedTokens       int64
}

type Admission struct {
	RequestID string
	AttemptID string
	Status    string
	Existing  bool
}

type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

type Event struct {
	Sequence     int32     `json:"sequence"`
	Type         string    `json:"event_type"`
	FrozenDelta  int64     `json:"frozen_delta"`
	ChargedDelta int64     `json:"charged_delta"`
	EvidenceRef  *string   `json:"evidence_ref,omitempty"`
	Actor        string    `json:"actor"`
	CreatedAt    time.Time `json:"created_at"`
}

type Quota struct {
	BudgetTokens    int64 `json:"budget_tokens"`
	FrozenTokens    int64 `json:"frozen_tokens"`
	ChargedTokens   int64 `json:"charged_tokens"`
	NetTokens       int64 `json:"net_tokens"`
	AvailableTokens int64 `json:"available_tokens"`
	DebtTokens      int64 `json:"debt_tokens"`
}

type Reservation struct {
	InputContentTokens  int64 `json:"input_content_tokens"`
	InputOverheadTokens int64 `json:"input_overhead_tokens"`
	InputMarginTokens   int64 `json:"input_margin_tokens"`
	OutputLimitTokens   int64 `json:"output_limit_tokens"`
	OutputMarginTokens  int64 `json:"output_margin_tokens"`
	ReservedTokens      int64 `json:"reserved_tokens"`
}

type View struct {
	RequestID         string      `json:"request_id"`
	ClientResult      string      `json:"client_result"`
	Status            string      `json:"accounting_status"`
	RequestDigest     string      `json:"request_digest"`
	AttemptID         string      `json:"attempt_id"`
	BootID            string      `json:"boot_id"`
	Provider          string      `json:"provider"`
	AccountScope      string      `json:"provider_account_scope"`
	Model             string      `json:"model"`
	MeteringVersion   string      `json:"metering_version"`
	ProviderRequestID *string     `json:"provider_request_id"`
	ProviderStreamID  *string     `json:"provider_stream_id"`
	RequestDeadline   time.Time   `json:"request_deadline"`
	ReconcileDeadline *time.Time  `json:"reconcile_deadline"`
	Reservation       Reservation `json:"reservation"`
	Usage             *Usage      `json:"usage"`
	ChargedTokens     int64       `json:"charged_tokens"`
	CreatedAt         time.Time   `json:"created_at"`
	CompletedAt       *time.Time  `json:"completed_at"`
	Quota             Quota       `json:"quota"`
	Ledger            []Event     `json:"ledger"`
}

func Open(ctx context.Context, databaseURL, projectID string, budget int64) (*Store, error) {
	if projectID == "" || budget < 0 {
		return nil, errors.New("invalid project or budget")
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("configure PostgreSQL pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("read ledger migrations: %w", err)
	}
	for _, entry := range entries {
		migration, readErr := migrations.ReadFile("migrations/" + entry.Name())
		if readErr != nil {
			pool.Close()
			return nil, fmt.Errorf("read ledger migration %s: %w", entry.Name(), readErr)
		}
		if _, execErr := pool.Exec(ctx, string(migration)); execErr != nil {
			pool.Close()
			return nil, fmt.Errorf("apply ledger migration %s: %w", entry.Name(), execErr)
		}
	}
	store := &Store{pool: pool, queries: db.New(pool), projectID: projectID, lockLost: make(chan struct{})}
	if err := store.queries.InitializeProject(ctx, db.InitializeProjectParams{ProjectID: projectID, BudgetTokens: budget}); err != nil {
		pool.Close()
		return nil, fmt.Errorf("initialize project quota: %w", err)
	}
	return store, nil
}

func (s *Store) Reserve(ctx context.Context, params ReserveParams) (Admission, error) {
	started := time.Now()
	defer func() { s.reservationTiming.observe(started) }()
	if !s.ready.Load() {
		return Admission{}, ErrNotReady
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Admission{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := s.queries.WithTx(tx)
	if err := s.lockProject(ctx, q); err != nil {
		return Admission{}, err
	}
	key := nullableText(params.IdempotencyKey)
	if key.Valid {
		existing, err := q.FindAdmissionByKey(ctx, db.FindAdmissionByKeyParams{ProjectID: s.projectID, IdempotencyKey: key})
		if err == nil {
			if existing.RequestDigest != params.RequestDigest {
				return Admission{RequestID: existing.RequestID, AttemptID: existing.AttemptID, Status: existing.Status, Existing: true}, ErrIdempotencyConflict
			}
			return Admission{RequestID: existing.RequestID, AttemptID: existing.AttemptID, Status: existing.Status, Existing: true}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Admission{}, err
		}
	}
	if _, err := q.ReserveFrozen(ctx, db.ReserveFrozenParams{ProjectID: s.projectID, FrozenTokens: params.ReservedTokens}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Admission{}, ErrInsufficientFunds
		}
		return Admission{}, err
	}
	if err := q.InsertRequest(ctx, db.InsertRequestParams{
		RequestID: params.RequestID, ProjectID: s.projectID,
		IdempotencyKey: key, RequestDigest: params.RequestDigest,
	}); err != nil {
		return Admission{}, err
	}
	if err := q.InsertAttempt(ctx, db.InsertAttemptParams{
		AttemptID: params.AttemptID, RequestID: params.RequestID, BootID: params.BootID,
		Provider: params.Provider, ProviderAccountScope: params.ProviderAccountScope,
		Model: params.Model, RequestDeadline: timestamp(params.RequestDeadline),
		MeteringVersion: params.MeteringVersion, InputContentTokens: params.InputContentTokens,
		InputOverheadTokens: params.InputOverheadTokens, InputMarginTokens: params.InputMarginTokens,
		OutputLimitTokens: params.OutputLimitTokens, OutputMarginTokens: params.OutputMarginTokens,
		ReservedTokens: params.ReservedTokens,
	}); err != nil {
		return Admission{}, err
	}
	if err := appendEvent(ctx, q, params.AttemptID, StatusReserved, params.ReservedTokens, 0, ""); err != nil {
		return Admission{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		lookupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		row, lookupErr := s.queries.FindAdmissionByRequestID(lookupCtx, db.FindAdmissionByRequestIDParams{ProjectID: s.projectID, RequestID: params.RequestID})
		if lookupErr == nil && row.RequestDigest == params.RequestDigest {
			return Admission{RequestID: row.RequestID, AttemptID: row.AttemptID, Status: row.Status}, nil
		}
		return Admission{}, fmt.Errorf("commit reservation: %w", err)
	}
	return Admission{RequestID: params.RequestID, AttemptID: params.AttemptID, Status: StatusReserved}, nil
}

func (s *Store) BeginInFlight(ctx context.Context, requestID, attemptID, bootID string) error {
	if !s.ready.Load() {
		return ErrNotReady
	}
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, attemptID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if attempt.Status != StatusReserved || attempt.BootID != bootID {
		return ErrInvalidTransition
	}
	if _, err := q.MarkInFlight(ctx, db.MarkInFlightParams{AttemptID: attemptID, BootID: bootID}); err != nil {
		return err
	}
	if err := appendEvent(ctx, q, attemptID, StatusInFlight, 0, 0, ""); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Release(ctx context.Context, requestID, attemptID, clientResult string) error {
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, attemptID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if attempt.Status == StatusReleased {
		return nil
	}
	if attempt.Status != StatusReserved && attempt.Status != StatusInFlight {
		return ErrInvalidTransition
	}
	if _, err := q.ReleaseFrozen(ctx, db.ReleaseFrozenParams{ProjectID: s.projectID, FrozenTokens: attempt.ReservedTokens}); err != nil {
		return err
	}
	if _, err := q.ReleaseAttempt(ctx, attemptID); err != nil {
		return err
	}
	if err := appendEvent(ctx, q, attemptID, StatusReleased, -attempt.ReservedTokens, 0, ""); err != nil {
		return err
	}
	if err := q.UpdateClientResult(ctx, db.UpdateClientResultParams{ProjectID: s.projectID, RequestID: requestID, ClientResult: clientResult}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) MarkUncertain(ctx context.Context, requestID, attemptID, clientResult string, reconcileDeadline time.Time) error {
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, attemptID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if attempt.Status == StatusUncertain {
		return s.updateClientResult(ctx, q, requestID, clientResult, tx)
	}
	if attempt.Status != StatusInFlight {
		return ErrInvalidTransition
	}
	if _, err := q.MarkUncertain(ctx, db.MarkUncertainParams{AttemptID: attemptID, ReconcileDeadline: timestamp(reconcileDeadline)}); err != nil {
		return err
	}
	if err := appendEvent(ctx, q, attemptID, StatusUncertain, 0, 0, ""); err != nil {
		return err
	}
	return s.updateClientResult(ctx, q, requestID, clientResult, tx)
}

func (s *Store) Settle(ctx context.Context, requestID, attemptID string, usage Usage) error {
	started := time.Now()
	defer func() { s.settlementTiming.observe(started) }()
	tx, attempt, q, err := s.lockAttempt(ctx, requestID, attemptID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := s.applyUsage(ctx, q, attempt, usage, "upstream_response", "gateway"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) applyUsage(ctx context.Context, q *db.Queries, attempt db.RequestAttempt, usage Usage, evidenceRef, actor string) (int64, error) {
	if !validUsage(usage) {
		return 0, ErrInvalidEvidence
	}
	if attempt.Status == StatusSettled {
		if !attempt.ActualTokens.Valid || attempt.InputTokens.Int64 != usage.InputTokens || attempt.OutputTokens.Int64 != usage.OutputTokens || attempt.ActualTokens.Int64 != usage.TotalTokens {
			return 0, ErrUsageConflict
		}
		return 0, nil
	}
	switch attempt.Status {
	case StatusInFlight, StatusUncertain:
		if _, err := q.SettleQuota(ctx, db.SettleQuotaParams{ProjectID: s.projectID, FrozenTokens: attempt.ReservedTokens, ChargedTokens: usage.TotalTokens}); err != nil {
			return 0, err
		}
		if _, err := q.SettleAttempt(ctx, db.SettleAttemptParams{
			AttemptID: attempt.AttemptID, InputTokens: nullableInt(usage.InputTokens),
			OutputTokens: nullableInt(usage.OutputTokens), ActualTokens: nullableInt(usage.TotalTokens),
		}); err != nil {
			return 0, err
		}
		return usage.TotalTokens, appendEventActor(ctx, q, attempt.AttemptID, "SETTLED_DIRECT", -attempt.ReservedTokens, usage.TotalTokens, evidenceRef, actor)
	case StatusConservative:
		adjustment := usage.TotalTokens - attempt.ReservedTokens
		if _, err := q.AdjustQuota(ctx, db.AdjustQuotaParams{ProjectID: s.projectID, ChargedTokens: adjustment}); err != nil {
			return 0, err
		}
		if _, err := q.AdjustAttempt(ctx, db.AdjustAttemptParams{
			AttemptID: attempt.AttemptID, InputTokens: nullableInt(usage.InputTokens),
			OutputTokens: nullableInt(usage.OutputTokens), ActualTokens: nullableInt(usage.TotalTokens),
		}); err != nil {
			return 0, err
		}
		return adjustment, appendEventActor(ctx, q, attempt.AttemptID, "ADJUSTED", 0, adjustment, evidenceRef, actor)
	default:
		return 0, ErrInvalidTransition
	}
}

func validUsage(usage Usage) bool {
	return usage.InputTokens >= 0 && usage.OutputTokens >= 0 && usage.TotalTokens >= 0 &&
		usage.InputTokens <= math.MaxInt64-usage.OutputTokens && usage.TotalTokens == usage.InputTokens+usage.OutputTokens
}

func (s *Store) SetClientResult(ctx context.Context, requestID, result string) error {
	return s.queries.UpdateClientResult(ctx, db.UpdateClientResultParams{ProjectID: s.projectID, RequestID: requestID, ClientResult: result})
}

func (s *Store) RecordProviderRequestID(ctx context.Context, attemptID, value string) error {
	if value == "" {
		return nil
	}
	_, err := s.queries.RecordProviderRequestID(ctx, db.RecordProviderRequestIDParams{AttemptID: attemptID, ProviderRequestID: text(value)})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEvidenceConflict
	}
	return err
}

func (s *Store) RecordProviderStreamID(ctx context.Context, attemptID, value string) error {
	if value == "" {
		return nil
	}
	_, err := s.queries.RecordProviderStreamID(ctx, db.RecordProviderStreamIDParams{AttemptID: attemptID, ProviderStreamID: text(value)})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEvidenceConflict
	}
	return err
}

func (s *Store) Get(ctx context.Context, requestID string) (View, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := s.queries.WithTx(tx)
	row, err := q.GetLedger(ctx, db.GetLedgerParams{ProjectID: s.projectID, RequestID: requestID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return View{}, ErrNotFound
		}
		return View{}, err
	}
	events, err := q.ListLedgerEvents(ctx, row.AttemptID)
	if err != nil {
		return View{}, err
	}
	quotaRow, err := q.GetQuota(ctx, s.projectID)
	if err != nil {
		return View{}, err
	}
	quota := quotaValues(quotaRow.BudgetTokens, quotaRow.FrozenTokens, quotaRow.ChargedTokens, quotaRow.NetTokens)
	if err := tx.Commit(ctx); err != nil {
		return View{}, err
	}
	view := View{
		RequestID: row.RequestID, ClientResult: row.ClientResult, Status: row.Status,
		RequestDigest: row.RequestDigest, AttemptID: row.AttemptID, BootID: row.BootID,
		Provider: row.Provider, AccountScope: row.ProviderAccountScope, Model: row.Model,
		MeteringVersion: row.MeteringVersion, ProviderRequestID: stringPointer(row.ProviderRequestID),
		ProviderStreamID: stringPointer(row.ProviderStreamID), RequestDeadline: row.RequestDeadline.Time,
		ReconcileDeadline: timePointer(row.ReconcileDeadline), Reservation: Reservation{
			InputContentTokens: row.InputContentTokens, InputOverheadTokens: row.InputOverheadTokens,
			InputMarginTokens: row.InputMarginTokens, OutputLimitTokens: row.OutputLimitTokens,
			OutputMarginTokens: row.OutputMarginTokens, ReservedTokens: row.ReservedTokens,
		},
		ChargedTokens: row.ChargedTokens, CreatedAt: row.CreatedAt.Time,
		CompletedAt: timePointer(row.CompletedAt), Quota: quota, Ledger: make([]Event, 0, len(events)),
	}
	if row.ActualTokens.Valid {
		view.Usage = &Usage{InputTokens: row.InputTokens.Int64, OutputTokens: row.OutputTokens.Int64, TotalTokens: row.ActualTokens.Int64}
	}
	for _, event := range events {
		view.Ledger = append(view.Ledger, Event{
			Sequence: event.EventSeq, Type: event.EventType, FrozenDelta: event.FrozenDelta,
			ChargedDelta: event.ChargedDelta, EvidenceRef: stringPointer(event.EvidenceRef),
			Actor: event.Actor, CreatedAt: event.CreatedAt.Time,
		})
	}
	return view, nil
}

func (s *Store) GetQuota(ctx context.Context) (Quota, error) {
	row, err := s.queries.GetQuota(ctx, s.projectID)
	if err != nil {
		return Quota{}, err
	}
	return quotaValues(row.BudgetTokens, row.FrozenTokens, row.ChargedTokens, row.NetTokens), nil
}

func quotaValues(budget, frozen, charged, netTokens int64) Quota {
	available, debt := netTokens, int64(0)
	if available < 0 {
		debt = -available
		available = 0
	}
	return Quota{
		BudgetTokens: budget, FrozenTokens: frozen,
		ChargedTokens: charged, NetTokens: netTokens,
		AvailableTokens: available, DebtTokens: debt,
	}
}

func (s *Store) lockProject(ctx context.Context, q *db.Queries) error {
	started := time.Now()
	_, err := q.LockProjectQuota(ctx, s.projectID)
	s.projectLockTiming.observe(started)
	return err
}

func (s *Store) lockAttempt(ctx context.Context, requestID, attemptID string) (pgx.Tx, db.RequestAttempt, *db.Queries, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, db.RequestAttempt{}, nil, err
	}
	q := s.queries.WithTx(tx)
	fail := func(err error) (pgx.Tx, db.RequestAttempt, *db.Queries, error) {
		_ = tx.Rollback(context.Background())
		return nil, db.RequestAttempt{}, nil, err
	}
	if err := s.lockProject(ctx, q); err != nil {
		return fail(err)
	}
	if _, err := q.LockRequest(ctx, db.LockRequestParams{ProjectID: s.projectID, RequestID: requestID}); err != nil {
		return fail(err)
	}
	attempt, err := q.LockAttempt(ctx, db.LockAttemptParams{RequestID: requestID, AttemptID: attemptID})
	if err != nil {
		return fail(err)
	}
	return tx, attempt, q, nil
}

func (s *Store) updateClientResult(ctx context.Context, q *db.Queries, requestID, result string, tx pgx.Tx) error {
	if err := q.UpdateClientResult(ctx, db.UpdateClientResultParams{ProjectID: s.projectID, RequestID: requestID, ClientResult: result}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func appendEvent(ctx context.Context, q *db.Queries, attemptID, eventType string, frozenDelta, chargedDelta int64, evidence string) error {
	return appendEventActor(ctx, q, attemptID, eventType, frozenDelta, chargedDelta, evidence, "gateway")
}

func appendEventActor(ctx context.Context, q *db.Queries, attemptID, eventType string, frozenDelta, chargedDelta int64, evidence, actor string) error {
	sequence, err := q.NextEventSequence(ctx, attemptID)
	if err != nil {
		return err
	}
	return q.AppendLedger(ctx, db.AppendLedgerParams{
		AttemptID: attemptID, EventSeq: sequence, EventType: eventType,
		FrozenDelta: frozenDelta, ChargedDelta: chargedDelta,
		EvidenceRef: nullableText(stringValue(evidence)), Actor: actor,
	})
}

func timestamp(value time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: value, Valid: true}
}

func text(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: true}
}

func nullableText(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return text(*value)
}

func nullableInt(value int64) pgtype.Int8 {
	return pgtype.Int8{Int64: value, Valid: true}
}

func stringValue(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func stringPointer(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func timePointer(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	result := value.Time
	return &result
}
