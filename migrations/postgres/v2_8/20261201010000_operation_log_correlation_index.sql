-- Build the derived index concurrently with a bounded lock wait and resume an interrupted build.
-- The existing forced RLS and log data are unchanged. Quiesce services and take a verified backup.
-- A down migration removes only the derived index; forward repair is required after writes reopen.

-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log correlation index requires the application executor'; END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'operation log correlation index requires the application executor'; END $$;
-- +goose StatementEnd
