-- +goose Up
-- +goose StatementBegin
-- Lock/rewrite impact: new empty relations, short FK locks on provenance, no heap rewrite.
-- RLS impact: forced space policies, profile inserts and system-only maintenance.
-- Backfill: bounded, restartable housekeeping after startup. No provider work in migration.
-- Backward compatibility: canonical documents remain unchanged. Upgrade offline since
-- earlier privacy and transfer manifests cannot account for the new dependent rows.
-- Rollback: forward repair or PITR once any decisions have been admitted.
SET LOCAL lock_timeout = '5s';
CREATE TABLE remember_headings (
    local_heading_intake boolean NOT NULL DEFAULT false,
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL CHECK (space_generation>0),
    decision_id uuid NOT NULL,
    original_hash text NOT NULL,
    policy_version text NOT NULL,
    model text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('title','generated','skip','undecided')),
    heading text NOT NULL,
    status text NOT NULL CHECK (status IN ('pending','ready','skipped','failed','excluded')),
    reason text NOT NULL DEFAULT '',
    vector_count integer NOT NULL DEFAULT 0 CHECK (vector_count BETWEEN 0 AND 99),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    retry_at timestamptz,
    checked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(team_id,source_item_id),
    UNIQUE(team_id,source_item_id,decision_id,owner_profile_id,space_id,space_generation),
    FOREIGN KEY(team_id,source_item_id,owner_profile_id,space_id,space_generation)
      REFERENCES remember_submitted_items(team_id,source_item_id,owner_profile_id,space_id,space_generation) DEFERRABLE INITIALLY IMMEDIATE,
    CHECK (CASE WHEN kind IN ('title','generated') THEN char_length(heading) BETWEEN 1 AND 128 AND btrim(heading)<>'' ELSE heading='' END),
    CHECK (status<>'ready' OR kind IN ('title','generated')),
    CHECK (status<>'skipped' OR kind='skip')
);
CREATE INDEX remember_headings_due ON remember_headings((COALESCE(retry_at,checked_at)),team_id,source_item_id)
 WHERE status IN ('pending','failed','excluded') AND attempts<5;
CREATE INDEX remember_headings_space ON remember_headings(team_id,space_id,space_generation);
CREATE TABLE recall_heading_vectors (
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    decision_id uuid NOT NULL,
    partition_index integer NOT NULL CHECK (partition_index BETWEEN 1 AND 99),
    occurrence_id uuid NOT NULL,
    fragment_id uuid NOT NULL,
    document_version bigint NOT NULL,
    document_hash text NOT NULL,
    input_hash text NOT NULL,
    embedding_contract_id uuid NOT NULL,
    embedding_dimensions integer NOT NULL CHECK (embedding_dimensions>0),
    search_index_generation_id uuid NOT NULL,
    embedding vector NOT NULL CHECK (vector_dims(embedding)=embedding_dimensions AND vector_norm(embedding)>0),
    PRIMARY KEY(team_id,source_item_id,partition_index),
    UNIQUE(team_id,occurrence_id),
    FOREIGN KEY(team_id,source_item_id,decision_id,owner_profile_id,space_id,space_generation)
      REFERENCES remember_headings(team_id,source_item_id,decision_id,owner_profile_id,space_id,space_generation) DEFERRABLE INITIALLY IMMEDIATE,
    FOREIGN KEY(team_id,source_item_id,partition_index)
      REFERENCES remember_item_partitions(team_id,source_item_id,partition_index) DEFERRABLE INITIALLY IMMEDIATE,
    FOREIGN KEY(team_id,occurrence_id) REFERENCES remember_item_partitions(team_id,occurrence_id) DEFERRABLE INITIALLY IMMEDIATE
);
CREATE INDEX recall_heading_vectors_body ON recall_heading_vectors(team_id,fragment_id,embedding_contract_id);
CREATE INDEX recall_heading_vectors_space ON recall_heading_vectors(team_id,space_id,space_generation);

-- Reuse the provenance primary key without building an index over old data.
-- The system-only cursor is cleared by erasure and never exported.
-- The connection lock provides crash release. The row fences late publication.
CREATE TABLE heading_maintenance (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 run_id uuid, backend integer, started_at timestamptz, finished_at timestamptz,
 cursor_team uuid, cursor_item uuid,
 retry_time timestamptz, retry_team uuid, retry_item uuid,
 CONSTRAINT heading_retry_cleanup FOREIGN KEY(retry_team,retry_item) REFERENCES remember_submitted_items(team_id,source_item_id) ON DELETE SET NULL,
 CONSTRAINT heading_cursor_cleanup FOREIGN KEY(cursor_team,cursor_item) REFERENCES remember_submitted_items(team_id,source_item_id) ON DELETE SET NULL, discovered boolean NOT NULL DEFAULT false,
 model text NOT NULL DEFAULT '', scans bigint NOT NULL DEFAULT 0, inspected bigint NOT NULL DEFAULT 0,
 assessments bigint NOT NULL DEFAULT 0, embedding_batches bigint NOT NULL DEFAULT 0,
 retries bigint NOT NULL DEFAULT 0, input_tokens bigint NOT NULL DEFAULT 0,
 output_tokens bigint NOT NULL DEFAULT 0, unknown_usage bigint NOT NULL DEFAULT 0
);
INSERT INTO heading_maintenance DEFAULT VALUES;
ALTER TABLE heading_maintenance ENABLE ROW LEVEL SECURITY;
ALTER TABLE heading_maintenance FORCE ROW LEVEL SECURITY;
CREATE POLICY heading_progress ON heading_maintenance FOR ALL USING (current_setting('app.tx_mode',true) IN ('system','migration'))
 WITH CHECK (current_setting('app.tx_mode',true) IN ('system','migration'));

-- Keep the title exact and mirror strings.TrimSpace on the passage, including Unicode spaces.
CREATE FUNCTION dense_mem_heading_input_hash(title text,body text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $hash$
 SELECT encode(sha256(convert_to(title || chr(10) || btrim(body,ws),'UTF8')),'hex')
 FROM (VALUES (U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000')) AS spaces(ws)
$hash$;

CREATE VIEW heading_maintenance_items WITH (security_invoker=true) AS
 SELECT i.team_id,i.source_item_id, h.status,h.checked_at,h.retry_at,h.attempts,
 h.policy_version IS DISTINCT FROM 'remember.heading.v1' OR h.original_hash IS DISTINCT FROM i.content_hash AS invalid_decision,
 h.status='ready' AND h.vector_count<>(SELECT count(*) FROM recall_heading_vectors v
 JOIN evidence_occurrences o ON o.team_id=v.team_id AND o.occurrence_id=v.occurrence_id AND o.canonical_fragment_id=v.fragment_id
 AND v.input_hash=dense_mem_heading_input_hash(h.heading,o.content)
 AND NOT EXISTS(SELECT FROM evidence_occurrences x WHERE x.team_id=v.team_id AND x.canonical_fragment_id=v.fragment_id AND x.occurrence_id<>v.occurrence_id)
 JOIN search_documents d ON d.team_id=v.team_id AND d.source_kind='evidence' AND d.source_id=v.fragment_id
 AND d.search_state='current' AND d.document_version=v.document_version AND d.document_hash=v.document_hash
 AND d.embedding_contract_id=v.embedding_contract_id AND d.embedding_dimensions=v.embedding_dimensions
 JOIN search_index_generations g ON g.search_index_generation_id=v.search_index_generation_id
 AND g.embedding_contract_id=v.embedding_contract_id AND g.activation_state='active'
 WHERE v.team_id=h.team_id AND v.decision_id=h.decision_id AND v.source_item_id=h.source_item_id) AS needs_repair
  FROM remember_submitted_items i
 JOIN teams t ON t.id=i.team_id AND t.status='active' AND t.deleted_at IS NULL
 JOIN memory_spaces s ON s.team_id=i.team_id AND s.id=i.space_id AND s.generation=i.space_generation
   AND s.lifecycle_state='active' AND NOT s.migration_archive
 JOIN ownership_aliases owner ON owner.team_id=i.team_id AND owner.legacy_owner_id=i.owner_profile_id
 JOIN team_memberships m ON m.team_id=i.team_id AND m.actor_identity_id=owner.canonical_identity_id
   AND m.status='active' AND NOT m.transfer_access_denied AND m.sso_entitlement_status<>'denied'
 JOIN actor_identities a ON a.id=m.actor_identity_id AND a.active
 LEFT JOIN remember_headings h ON h.team_id=i.team_id AND h.source_item_id=i.source_item_id
 WHERE ((s.kind='private' AND s.owner_membership_id=m.id AND 'read'=ANY(m.maximum_grants))
 OR (s.kind='team_shared' AND 'write'=ANY(m.maximum_grants)))
 AND (m.sso_provider_id IS NULL OR EXISTS(SELECT FROM sso_providers sp WHERE sp.id=m.sso_provider_id AND sp.enabled AND sp.retired_at IS NULL AND m.sso_entitlement_status='active'))
 AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=i.team_id AND f.state<>'aborted'
 AND (f.state<>'active' OR h.local_heading_intake IS NOT TRUE))
 AND EXISTS(SELECT FROM remember_item_partitions p WHERE p.team_id=i.team_id AND p.source_item_id=i.source_item_id AND p.partition_index=1) AND current_setting('app.tx_mode',true)='system';

DO $policies$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['remember_headings','recall_heading_vectors'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY',relation);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY',relation);
        EXECUTE format($sql$CREATE POLICY heading_read ON %I FOR SELECT USING (
            current_setting('app.tx_mode',true) IN ('team','profile') AND team_id=NULLIF(current_setting('app.current_team_id',true),'')::uuid
            AND dense_mem_space_allowed(space_id) AND space_generation=dense_mem_active_space_generation(team_id,space_id))$sql$,relation);
        EXECUTE format($sql$CREATE POLICY heading_create ON %I FOR INSERT WITH CHECK (
            current_setting('app.tx_mode',true)='profile' AND team_id=NULLIF(current_setting('app.current_team_id',true),'')::uuid
            AND owner_profile_id=NULLIF(current_setting('app.current_profile_id',true),'')::uuid
            AND dense_mem_space_allowed(space_id) AND space_generation=dense_mem_active_space_generation(team_id,space_id))$sql$,relation);
        EXECUTE format($sql$CREATE POLICY heading_maintenance ON %I FOR ALL USING (
            current_setting('app.tx_mode',true) IN ('system','migration')) WITH CHECK (
            current_setting('app.tx_mode',true) IN ('system','migration'))$sql$,relation);
        EXECUTE format('CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION dense_mem_transfer_guard()',relation);
    END LOOP;
END $policies$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SELECT set_config('app.tx_mode','migration',true);
DO $$ BEGIN
    IF EXISTS (SELECT FROM remember_headings) THEN RAISE EXCEPTION 'headings populated, roll forward'; END IF;
END $$;
DROP VIEW heading_maintenance_items;
DROP FUNCTION dense_mem_heading_input_hash(text,text);
DROP TABLE heading_maintenance;
DROP TABLE recall_heading_vectors;
DROP TABLE remember_headings;
-- +goose StatementEnd
