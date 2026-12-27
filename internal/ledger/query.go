package ledger

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	DefaultRequestPageSize = 50
	MaxRequestPageSize     = 200
)

type RequestFilter struct {
	Status       string
	ClientResult string
	Model        string
	Search       string
	Limit        int
	Offset       int
}

type RequestSummary struct {
	RequestID         string     `json:"request_id"`
	IdempotencyKey    *string    `json:"idempotency_key"`
	Model             string     `json:"model"`
	Provider          string     `json:"provider"`
	AccountingStatus  string     `json:"accounting_status"`
	ClientResult      string     `json:"client_result"`
	ReservedTokens    int64      `json:"reserved_tokens"`
	ChargedTokens     int64      `json:"charged_tokens"`
	ActualTokens      *int64     `json:"actual_tokens"`
	ReconcileDeadline *time.Time `json:"reconcile_deadline"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	CompletedAt       *time.Time `json:"completed_at"`
}

type RequestPage struct {
	Items  []RequestSummary `json:"items"`
	Total  int64            `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

type RecentEvent struct {
	RequestID    string    `json:"request_id"`
	AttemptID    string    `json:"attempt_id"`
	Model        string    `json:"model"`
	EventType    string    `json:"event_type"`
	FrozenDelta  int64     `json:"frozen_delta"`
	ChargedDelta int64     `json:"charged_delta"`
	Actor        string    `json:"actor"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *Store) ProjectID() string {
	return s.projectID
}

func (s *Store) ListRequests(ctx context.Context, filter RequestFilter) (RequestPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultRequestPageSize
	}
	if limit > MaxRequestPageSize {
		limit = MaxRequestPageSize
	}
	offset := max(filter.Offset, 0)
	filter.Status = strings.TrimSpace(filter.Status)
	filter.ClientResult = strings.TrimSpace(filter.ClientResult)
	filter.Model = strings.TrimSpace(filter.Model)
	filter.Search = strings.TrimSpace(filter.Search)

	const countQuery = `
SELECT count(*)::bigint
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1
  AND ($2 = '' OR a.status = $2)
  AND ($3 = '' OR r.client_result = $3)
  AND ($4 = '' OR a.model = $4)
  AND ($5 = '' OR r.request_id ILIKE '%' || $5 || '%' OR COALESCE(r.idempotency_key, '') ILIKE '%' || $5 || '%')`
	var total int64
	if err := s.pool.QueryRow(ctx, countQuery, s.projectID, filter.Status, filter.ClientResult, filter.Model, filter.Search).Scan(&total); err != nil {
		return RequestPage{}, err
	}

	const listQuery = `
SELECT r.request_id, r.idempotency_key, r.client_result, r.created_at, r.updated_at, r.completed_at,
       a.model, a.provider, a.status, a.reserved_tokens, a.charged_tokens, a.actual_tokens, a.reconcile_deadline
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1
  AND ($2 = '' OR a.status = $2)
  AND ($3 = '' OR r.client_result = $3)
  AND ($4 = '' OR a.model = $4)
  AND ($5 = '' OR r.request_id ILIKE '%' || $5 || '%' OR COALESCE(r.idempotency_key, '') ILIKE '%' || $5 || '%')
ORDER BY r.created_at DESC, r.request_id DESC
LIMIT $6 OFFSET $7`
	rows, err := s.pool.Query(ctx, listQuery, s.projectID, filter.Status, filter.ClientResult, filter.Model, filter.Search, limit, offset)
	if err != nil {
		return RequestPage{}, err
	}
	defer rows.Close()

	items := make([]RequestSummary, 0, limit)
	for rows.Next() {
		var item RequestSummary
		var key pgtype.Text
		var completed, reconcile pgtype.Timestamptz
		var actual pgtype.Int8
		var created, updated pgtype.Timestamptz
		if err := rows.Scan(&item.RequestID, &key, &item.ClientResult, &created, &updated, &completed,
			&item.Model, &item.Provider, &item.AccountingStatus, &item.ReservedTokens, &item.ChargedTokens, &actual, &reconcile); err != nil {
			return RequestPage{}, err
		}
		item.IdempotencyKey = stringPointer(key)
		item.CompletedAt = timePointer(completed)
		item.ReconcileDeadline = timePointer(reconcile)
		item.CreatedAt = created.Time
		item.UpdatedAt = updated.Time
		if actual.Valid {
			value := actual.Int64
			item.ActualTokens = &value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return RequestPage{}, err
	}
	return RequestPage{Items: items, Total: total, Limit: limit, Offset: offset}, nil
}

func (s *Store) StatusCounts(ctx context.Context) (map[string]int64, error) {
	const query = `
SELECT a.status, count(*)::bigint
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1
GROUP BY a.status`
	rows, err := s.pool.Query(ctx, query, s.projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int64)
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		counts[status] = count
	}
	return counts, rows.Err()
}

func (s *Store) RecentEvents(ctx context.Context, limit int) ([]RecentEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	const query = `
SELECT r.request_id, a.attempt_id, a.model, q.event_type, q.frozen_delta, q.charged_delta, q.actor, q.created_at
FROM quota_ledger q
JOIN request_attempt a ON a.attempt_id = q.attempt_id
JOIN llm_request r ON r.request_id = a.request_id
WHERE r.project_id = $1
ORDER BY q.ledger_id DESC
LIMIT $2`
	rows, err := s.pool.Query(ctx, query, s.projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]RecentEvent, 0, limit)
	for rows.Next() {
		var event RecentEvent
		if err := rows.Scan(&event.RequestID, &event.AttemptID, &event.Model, &event.EventType, &event.FrozenDelta, &event.ChargedDelta, &event.Actor, &event.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}
