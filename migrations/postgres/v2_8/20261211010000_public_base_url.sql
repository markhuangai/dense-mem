-- Lock/rewrite impact: lock the small app_config table before its revision row;
-- retire only affected outstanding authorizations and their token families.
-- RLS impact: the application executor uses transaction-local system access.
-- Backfill: reconcile both old settings while the original issuer is still available.
-- Backward compatibility: drain older instances before cutover.
-- Rollback: restore the verified pre-upgrade backup before new writes, or recover forward.

-- +goose Up
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'public base URL migration requires the application executor'; END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'public base URL cutover requires forward recovery or the verified pre-upgrade backup'; END $$;
-- +goose StatementEnd
