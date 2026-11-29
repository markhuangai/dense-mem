-- Lock/rewrite impact: nullable columns without defaults and their trigger use brief DDL locks.
-- Backfill commits primary-key batches, skips matching rows, and generates WAL for changed rows.
-- Build and retire indexes concurrently. Allow disk and WAL for both index sets during build.
-- RLS impact: keep operation_logs forced RLS and use its existing system policy for backfill.
-- The durable cursor also has enabled and forced RLS and a system-only policy.
-- Backward compatibility: attrs and history stay intact. Quiesce application services per
-- ADR 0021 and switch readers once Goose records both valid replacements.
-- Rollback: verify an offline backup before upgrading. Restore it before reopening writes
-- or use forward recovery after writes reopen. Resume committed batches and repair invalid
-- builds while services remain quiesced.

-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log filter projections require the application executor'; END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log filter projection migration requires forward recovery'; END $$;
-- +goose StatementEnd
