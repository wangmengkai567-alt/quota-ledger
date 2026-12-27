-- name: InitializeProject :exec
INSERT INTO project_quota (project_id, budget_tokens)
VALUES ($1, $2)
ON CONFLICT (project_id) DO NOTHING;

-- name: LockProjectQuota :one
SELECT * FROM project_quota WHERE project_id = $1 FOR UPDATE;

-- name: FindAdmissionByKey :one
SELECT r.request_id, r.request_digest, a.attempt_id, a.status
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1 AND r.idempotency_key = $2
FOR UPDATE OF r, a;

-- name: FindAdmissionByRequestID :one
SELECT r.request_id, r.request_digest, a.attempt_id, a.status
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1 AND r.request_id = $2;

-- name: ReserveFrozen :one
UPDATE project_quota
SET frozen_tokens = frozen_tokens + $2
WHERE project_id = $1 AND $2 > 0
  AND CASE
      WHEN charged_tokens <= budget_tokens - frozen_tokens
      THEN $2 <= budget_tokens - frozen_tokens - charged_tokens
      ELSE FALSE
  END
RETURNING frozen_tokens;

-- name: InsertRequest :exec
INSERT INTO llm_request (
    request_id, project_id, idempotency_key, request_digest
) VALUES ($1, $2, $3, $4);

-- name: InsertAttempt :exec
INSERT INTO request_attempt (
    attempt_id, request_id, boot_id, provider, provider_account_scope, model,
    request_deadline, metering_version, input_content_tokens, input_overhead_tokens,
    input_margin_tokens, output_limit_tokens, output_margin_tokens, reserved_tokens
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10,
    $11, $12, $13, $14
);

-- name: LockRequest :one
SELECT * FROM llm_request WHERE project_id = $1 AND request_id = $2 FOR UPDATE;

-- name: LockAttempt :one
SELECT * FROM request_attempt WHERE request_id = $1 AND attempt_id = $2 FOR UPDATE;

-- name: NextEventSequence :one
SELECT COALESCE(MAX(event_seq), 0) + 1 AS next_seq
FROM quota_ledger WHERE attempt_id = $1;

-- name: AppendLedger :exec
INSERT INTO quota_ledger (
    attempt_id, event_seq, event_type, frozen_delta, charged_delta, evidence_ref, actor
) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: MarkInFlight :one
UPDATE request_attempt
SET status = 'IN_FLIGHT', updated_at = now()
WHERE attempt_id = $1 AND boot_id = $2 AND status = 'RESERVED' AND request_deadline > now()
RETURNING attempt_id;

-- name: MarkUncertain :one
UPDATE request_attempt
SET status = 'UNCERTAIN', reconcile_deadline = COALESCE(reconcile_deadline, $2), updated_at = now()
WHERE attempt_id = $1 AND status = 'IN_FLIGHT'
RETURNING attempt_id;

-- name: ReleaseAttempt :one
UPDATE request_attempt
SET status = 'RELEASED', updated_at = now()
WHERE attempt_id = $1 AND status IN ('RESERVED', 'IN_FLIGHT')
RETURNING attempt_id;

-- name: ReleaseFrozen :one
UPDATE project_quota
SET frozen_tokens = frozen_tokens - $2
WHERE project_id = $1 AND frozen_tokens >= $2
RETURNING project_id;

-- name: SettleAttempt :one
UPDATE request_attempt
SET status = 'SETTLED', input_tokens = $2, output_tokens = $3,
    actual_tokens = $4, charged_tokens = $4, updated_at = now()
WHERE attempt_id = $1 AND status IN ('IN_FLIGHT', 'UNCERTAIN')
RETURNING attempt_id;

-- name: SettleQuota :one
UPDATE project_quota
SET frozen_tokens = frozen_tokens - $2, charged_tokens = charged_tokens + $3
WHERE project_id = $1 AND frozen_tokens >= $2
  AND $3 >= 0 AND charged_tokens <= 9223372036854775807 - $3
RETURNING project_id;

-- name: RecordProviderRequestID :one
UPDATE request_attempt
SET provider_request_id = $2, updated_at = now()
WHERE attempt_id = $1 AND (provider_request_id IS NULL OR provider_request_id = $2)
RETURNING attempt_id;

-- name: RecordProviderStreamID :one
UPDATE request_attempt
SET provider_stream_id = $2, updated_at = now()
WHERE attempt_id = $1 AND (provider_stream_id IS NULL OR provider_stream_id = $2)
RETURNING attempt_id;

-- name: UpdateClientResult :exec
UPDATE llm_request
SET client_result = $3,
    completed_at = CASE WHEN $3 = 'PENDING' THEN NULL ELSE now() END,
    updated_at = now()
WHERE project_id = $1 AND request_id = $2;

-- name: GetLedger :one
SELECT r.request_id, r.project_id, r.idempotency_key, r.request_digest,
       r.client_result, r.created_at, r.updated_at, r.completed_at,
       a.attempt_id, a.boot_id, a.provider, a.provider_account_scope, a.model,
       a.provider_request_id, a.provider_stream_id, a.status,
       a.request_deadline, a.reconcile_deadline, a.metering_version,
       a.input_content_tokens, a.input_overhead_tokens, a.input_margin_tokens,
       a.output_limit_tokens, a.output_margin_tokens, a.reserved_tokens,
       a.input_tokens, a.output_tokens, a.actual_tokens, a.charged_tokens,
       a.created_at AS attempt_created_at, a.updated_at AS attempt_updated_at
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1 AND r.request_id = $2;

-- name: ListLedgerEvents :many
SELECT ledger_id, attempt_id, event_seq, event_type, frozen_delta,
       charged_delta, evidence_ref, actor, created_at
FROM quota_ledger
WHERE attempt_id = $1
ORDER BY event_seq;

-- name: GetQuota :one
SELECT project_id, budget_tokens, frozen_tokens, charged_tokens,
       (budget_tokens - frozen_tokens - charged_tokens)::bigint AS net_tokens
FROM project_quota WHERE project_id = $1;

-- name: ConservativeSettleAttempt :one
UPDATE request_attempt
SET status = 'CONSERVATIVE_SETTLED', charged_tokens = reserved_tokens, updated_at = now()
WHERE attempt_id = $1 AND status = 'UNCERTAIN'
RETURNING attempt_id;

-- name: AdjustAttempt :one
UPDATE request_attempt
SET status = 'SETTLED', input_tokens = $2, output_tokens = $3,
    actual_tokens = $4, charged_tokens = $4, updated_at = now()
WHERE attempt_id = $1 AND status = 'CONSERVATIVE_SETTLED'
RETURNING attempt_id;

-- name: AdjustQuota :one
UPDATE project_quota
SET charged_tokens = charged_tokens + $2
WHERE project_id = $1 AND (
    ($2 >= 0 AND charged_tokens <= 9223372036854775807 - $2)
    OR ($2 < 0 AND charged_tokens >= -$2)
)
RETURNING project_id;

-- name: ListStartupAttempts :many
SELECT r.request_id, a.attempt_id, a.status
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1 AND a.boot_id <> $2
  AND a.status IN ('RESERVED', 'IN_FLIGHT', 'UNCERTAIN')
ORDER BY a.created_at, a.attempt_id;

-- name: ListDueAttempts :many
SELECT r.request_id, a.attempt_id, a.status
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1 AND (
    (a.status IN ('RESERVED', 'IN_FLIGHT')
        AND a.request_deadline + ($2::bigint * interval '1 microsecond') <= now())
    OR (a.status = 'UNCERTAIN' AND a.reconcile_deadline <= now())
)
ORDER BY a.created_at, a.attempt_id;

-- name: GetProviderEvidence :one
SELECT * FROM provider_usage_evidence
WHERE provider = $1 AND provider_account_scope = $2 AND provider_request_id = $3;

-- name: InsertProviderEvidence :exec
INSERT INTO provider_usage_evidence (
    provider, provider_account_scope, provider_request_id, attempt_id,
    source, recorded_at, input_tokens, output_tokens, total_tokens
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: BindProviderRequestID :one
UPDATE request_attempt
SET provider_request_id = $2, updated_at = now()
WHERE attempt_id = $1 AND (provider_request_id IS NULL OR provider_request_id = $2)
RETURNING attempt_id;

-- name: GetAccountingMetrics :one
SELECT
    COALESCE(sum(a.charged_tokens) FILTER (WHERE a.status = 'SETTLED'), 0)::bigint AS confirmed_charged_tokens,
    COALESCE(sum(a.charged_tokens) FILTER (WHERE a.status = 'CONSERVATIVE_SETTLED'), 0)::bigint AS conservative_charged_tokens,
    COALESCE(sum(a.reserved_tokens) FILTER (WHERE a.status IN ('RESERVED', 'IN_FLIGHT', 'UNCERTAIN')), 0)::bigint AS unclosed_frozen_tokens
FROM llm_request r
JOIN request_attempt a ON a.request_id = r.request_id
WHERE r.project_id = $1;
