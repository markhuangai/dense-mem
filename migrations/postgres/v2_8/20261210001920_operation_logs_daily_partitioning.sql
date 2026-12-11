-- Lock/rewrite impact: bounded indexed copies retain the old heap until an atomic DDL swap.
-- RLS impact: preserve forced RLS on the parent and every child. Runtime maintenance
-- requires system transaction mode and explicit database permission.
-- Backfill: checkpoint the newest retained prefix under a durable offline write fence.
-- Reconcile identities, counts and contents before retiring the legacy heap.
-- Backward compatibility: quiesce old binaries before the primary key changes.
-- Rollback: validate the offline backup before upgrading. Restore it before reopening
-- writes or roll forward after writes reopen. Cutover permanently drops the old heap.

-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log partition migration requires the application executor'; END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log partition migration requires forward recovery'; END $$;
-- +goose StatementEnd
