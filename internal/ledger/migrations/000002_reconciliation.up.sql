CREATE TABLE IF NOT EXISTS provider_usage_evidence (
    provider TEXT NOT NULL,
    provider_account_scope TEXT NOT NULL,
    provider_request_id TEXT NOT NULL,
    attempt_id TEXT NOT NULL REFERENCES request_attempt(attempt_id),
    source TEXT NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL,
    input_tokens BIGINT NOT NULL CHECK (input_tokens >= 0),
    output_tokens BIGINT NOT NULL CHECK (output_tokens >= 0),
    total_tokens BIGINT NOT NULL CHECK (total_tokens >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, provider_account_scope, provider_request_id),
    CHECK (total_tokens = input_tokens + output_tokens)
);

CREATE INDEX IF NOT EXISTS ix_attempt_open_recovery
    ON request_attempt (status, request_deadline)
    INCLUDE (attempt_id, reconcile_deadline)
    WHERE status IN ('RESERVED', 'IN_FLIGHT', 'UNCERTAIN');
