-- +goose Up
-- +goose StatementBegin
-- Lock/rewrite impact: offline, ACCESS EXCLUSIVE on both altered tables in
-- the installer fence, 5s lock timeout. Metadata drops, no table rewrite.
-- RLS impact: keep forced policies. The Go transition reads legacy provider
-- settings and retires affected authorizations under transaction-local system RLS.
-- Backfill: none. Only live authorization rows on affected installations change.
-- Backward compatibility: old servers require both removed columns. Stop all
-- writers and finish transfers before upgrading both hosts.
-- Rollback: restore the verified backup before reopening, repair forward after.
DROP INDEX public.idx_sso_providers_active_oauth_issuer_unique;
ALTER TABLE public.sso_providers DROP CONSTRAINT sso_providers_protected_resource_object,
    DROP COLUMN protected_resource_config;
ALTER TABLE public.team_transfer_identity_mappings DROP COLUMN incoming_membership;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'external MCP OAuth retirement is irreversible'; END $$;
-- +goose StatementEnd
