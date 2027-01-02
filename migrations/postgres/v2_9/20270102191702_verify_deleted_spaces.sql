-- +goose Up
-- +goose StatementBegin
-- Lock/rewrite impact: stopped writers. The installer fences application tables
-- and takes ACCESS EXCLUSIVE on team_deletions. Update one row per deletion.
-- RLS impact: keep FORCE RLS. Only the installer can fill a missing checksum
-- during this transaction. Normal audit expiry never changes it.
-- Backfill: after the verified cleanup, group all surviving space receipts
-- once. A failed transaction rolls back and can restart at this boundary.
-- Backward compatibility: new Control deletions must supply the checksum.
-- Rollback: irreversible. Restore the stopped backup before reopening writes.
SET LOCAL app.tx_mode = 'system';

ALTER TABLE team_deletions ADD COLUMN retired_spaces_sha256 text
 CHECK (retired_spaces_sha256 ~ '^[0-9a-f]{64}$');

CREATE POLICY receipt_space_backfill ON team_deletions FOR UPDATE
 USING (retired_spaces_sha256 IS NULL AND current_setting('app.tx_mode',true)='system'
     AND current_user=pg_get_userbyid((SELECT relowner FROM pg_class WHERE oid='public.goose_db_version'::regclass)))
 WITH CHECK (retired_spaces_sha256 IS NOT NULL);

-- Preserve the original Control audit and expiry proof. Only the actual
-- retired spaces are known, including any empty or archived spaces.
UPDATE team_deletions d SET retired_spaces_sha256=s.checksum
 FROM (SELECT team_id,encode(sha256(convert_to(string_agg(
       jsonb_build_array(team_id,space_id,owner_membership_id,generation,migration_archive)::text,
       E'\n' ORDER BY space_id),'UTF8')),'hex') AS checksum
       FROM retired_memory_spaces GROUP BY team_id) s
 WHERE s.team_id=d.team_id;

DROP POLICY receipt_space_backfill ON team_deletions;
ALTER TABLE team_deletions ALTER COLUMN retired_spaces_sha256 SET NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'deletion space checksums are irreversible'; END $$;
-- +goose StatementEnd
