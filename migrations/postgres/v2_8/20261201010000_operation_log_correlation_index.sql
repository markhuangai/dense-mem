-- Lock/rewrite impact: build the derived index concurrently with a bounded lock wait and no table rewrite.
-- RLS impact: existing forced RLS policies and log data remain unchanged.
-- Backfill: no row backfill; resume an interrupted index build through the application executor.
-- Backward compatibility: quiesce services and take a verified backup before upgrading.
-- Rollback: Down removes only the derived index; recover forward after writes reopen.

-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log correlation index requires the application executor'; END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log correlation index requires the application executor'; END $$;
-- +goose StatementEnd
