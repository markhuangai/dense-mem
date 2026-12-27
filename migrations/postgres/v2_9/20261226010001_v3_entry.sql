-- Lock/rewrite impact: bounded exclusive application fence while writers and DDL are stopped.
-- RLS impact: preserve the reference policies, including forced RLS.
-- Backfill: no copy. The application executor checks the origin and existing history.
-- Backward compatibility: v3 authority is required after this transaction.
-- Rollback: restore the verified offline backup before reopening writes. Repair forward afterwards.

-- +goose Up
-- +goose StatementBegin
-- Reference: v2.9.9 with PostgreSQL 18.4 and pgvector 0.8.2.
-- Goose owns its own relations. The executor creates the dated log partitions
-- through the installed partition function and publishes the authority receipt.
-- v3schema SHA256 cbe341f5111b3db54981ed0bf0e6ca0e61ec668a90ac61f6f494d7d7921ae1f4
SET LOCAL search_path = public;
SET LOCAL check_function_bodies = on;
SET LOCAL app.tx_mode = 'system';
INSERT INTO public.app_config(key,value) VALUES
    ('SSO_ENTITLEMENT_CACHE_TTL_SECONDS', ''),
    ('SSO_SESSION_TTL_SECONDS', ''),
    ('SSO_STATE_TTL_SECONDS', ''),
    ('SSO_HTTP_TIMEOUT_SECONDS', ''),
    ('SSO_COOKIE_SECURE', ''),
    ('OPERATION_LOG_RETENTION_DAYS', '30'),
    ('APP_TIMEZONE', 'Local'),
    ('RECALL_FEEDBACK_ENABLED', 'false'),
    ('RECALL_FEEDBACK_RETENTION_DAYS', '30'),
    ('SCIM_PUBLIC_BASE_URL', ''),
    ('CONTROL_PUBLIC_BASE_URL', ''),
    ('TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS', ''),
    ('TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS', ''),
    ('TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS', ''),
    ('PRIVATE_MEMORY_RETENTION_DAYS', '0'),
    ('TELEMETRY_COST_MODEL_PRICES_JSON', ''),
    ('TOPIC_MAINTENANCE_ENABLED', 'false'),
    ('OPERATION_LOG_MAX_MIB', '1024'),
    ('PUBLIC_BASE_URL', ''),
    ('update_time', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'));
INSERT INTO public.security_settings DEFAULT VALUES;
INSERT INTO public.topic_maintenance_state DEFAULT VALUES;
INSERT INTO public.heading_maintenance DEFAULT VALUES;
-- Preserve the guard returned by preflight before any tables existed.
INSERT INTO public.private_memory_migration_state(planner_version,phase,source_fingerprint)
VALUES ('v3-fresh','complete','sha256:3d916e523d26eda801105206b1208178304465aec565e82eed123e36b63759ff');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'v3 entry is irreversible'; END $$;
-- +goose StatementEnd
