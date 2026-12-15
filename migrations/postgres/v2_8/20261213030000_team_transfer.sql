-- Lock/rewrite impact: new empty state tables and bounded trigger DDL, with no canonical backfill or heap rewrite.
-- RLS impact: transfer state requires internal transactions; six history tables allow scoped staging inserts and two provenance tables receive the existing guarded erasure-rebase policy; forced RLS stays enabled.
-- Constraints: preferred-position references remain immediate by default; imports validate deferred references before readiness and commit.
-- Backfill: none. Snapshot and import work use durable application checkpoints.
-- Backward compatibility: quiesce older instances before upgrading; transfer fences require transfer-aware writers.
-- Rollback: refuses to discard grants, decisions, recoverable copies or privacy lineage.
-- +goose Up
-- +goose StatementBegin
SET LOCAL app.tx_mode='migration';
SET LOCAL lock_timeout='5s';

ALTER TABLE team_memberships ADD COLUMN transfer_access_denied boolean NOT NULL DEFAULT false;

CREATE TABLE team_transfer_identity (
    singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
    installation_id uuid NOT NULL UNIQUE,
    public_identity jsonb NOT NULL,
    signing_key bytea NOT NULL,
    encryption_key bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE team_transfer_pairings (
    id uuid PRIMARY KEY,
    direction text NOT NULL CHECK(direction IN ('source','destination')),
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    expires_at timestamptz NOT NULL,
    revoked boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE team_transfer_choices (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    reference text NOT NULL,
    team_id uuid NOT NULL REFERENCES teams(id),
    PRIMARY KEY(pairing_id,reference),
    UNIQUE(pairing_id,team_id)
);
CREATE TABLE team_transfer_reviews (
    id uuid PRIMARY KEY,
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    version text NOT NULL CHECK(length(version)=64),
    actor_reference text NOT NULL,
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    expires_at timestamptz NOT NULL,
    superseded boolean NOT NULL DEFAULT false,
    consumed_by uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE UNIQUE INDEX team_transfer_one_current_review ON team_transfer_reviews(pairing_id) WHERE NOT superseded AND consumed_by IS NULL;
CREATE TABLE team_transfer_jobs (
    id uuid PRIMARY KEY,
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    team_id uuid NOT NULL,
    direction text NOT NULL CHECK(direction IN ('source','destination')),
    phase text NOT NULL CHECK(phase IN ('awaiting_source_approval','review_required','snapshotting','downloading','validating','awaiting_rebuild_approval','rebuilding','preparing','awaiting_handoff','released','completed','aborted','interrupted','needs_attention')),
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    prepared_receipt text NOT NULL DEFAULT '',
    decision text NOT NULL DEFAULT '',
    worker_id text NOT NULL DEFAULT '',
    generation bigint NOT NULL DEFAULT 0 CHECK(generation>=0),
    lease_until timestamptz,
    next_attempt_at timestamptz,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK(NOT (phase='aborted' AND prepared_receipt<>'' AND decision=''))
);
CREATE UNIQUE INDEX team_transfer_one_live_team ON team_transfer_jobs(team_id) WHERE phase<>'aborted';
CREATE INDEX team_transfer_due_jobs ON team_transfer_jobs(next_attempt_at,lease_until,created_at,id)
    WHERE phase IN ('awaiting_source_approval','snapshotting','downloading','validating','rebuilding','preparing','awaiting_handoff','released');
CREATE TABLE team_transfer_start_receipts (
    actor_reference text NOT NULL,
    operation_id uuid NOT NULL,
    review_id uuid NOT NULL REFERENCES team_transfer_reviews(id),
    request_hash text NOT NULL CHECK(length(request_hash)=64),
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    PRIMARY KEY(actor_reference,operation_id)
);
CREATE TABLE team_transfer_nonces (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    nonce uuid NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(pairing_id,nonce)
);
CREATE INDEX team_transfer_nonce_expiry ON team_transfer_nonces(expires_at);
CREATE TABLE team_transfer_comparisons (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    source_fingerprint text NOT NULL,
    section integer NOT NULL CHECK(section>=0),
    tag text NOT NULL CHECK(length(tag)=64),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(pairing_id,source_fingerprint,section,tag)
);
CREATE TABLE team_transfer_comparison_progress (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    source_fingerprint text NOT NULL CHECK(length(source_fingerprint)=64),
    section integer NOT NULL CHECK(section>=0),
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(pairing_id,source_fingerprint,section)
);
CREATE TABLE team_transfer_fences (
    team_id uuid PRIMARY KEY,
    job_id uuid NOT NULL UNIQUE REFERENCES team_transfer_jobs(id),
    direction text NOT NULL CHECK(direction IN ('source','destination')),
    state text NOT NULL CHECK(state IN ('paused','staging','released','active','aborted')),
    invalidated boolean NOT NULL DEFAULT false,
    invalidation_reason text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE team_transfer_identity_mappings (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    source_fingerprint text NOT NULL,
    identity_tag text NOT NULL CHECK(length(identity_tag)=64),
    subject_tag text NOT NULL CHECK(length(subject_tag)=64),
    external_tag text NOT NULL CHECK(length(external_tag)=64),
    provider_binding text NOT NULL CHECK(length(provider_binding)=64),
    source_provider_id uuid NOT NULL,
    destination_id uuid,
    incoming_membership boolean NOT NULL DEFAULT false,
    PRIMARY KEY(pairing_id,source_fingerprint,identity_tag)
);
CREATE TABLE team_transfer_group_comparisons (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    source_fingerprint text NOT NULL CHECK(length(source_fingerprint)=64),
    provider_binding text NOT NULL CHECK(length(provider_binding)=64),
    source_provider_id uuid NOT NULL,
    group_tag text NOT NULL CHECK(length(group_tag)=64),
    destination_fingerprint text NOT NULL CHECK(length(destination_fingerprint)=64),
    PRIMARY KEY(pairing_id,source_fingerprint,provider_binding,group_tag)
);
CREATE TABLE team_transfer_embedding_mappings (
    pairing_id uuid NOT NULL REFERENCES team_transfer_pairings(id),
    source_fingerprint text NOT NULL CHECK(length(source_fingerprint)=64),
    source_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    definition jsonb NOT NULL CHECK(jsonb_typeof(definition)='object'),
    PRIMARY KEY(pairing_id,source_fingerprint,source_id)
);
CREATE TABLE team_transfer_mapping_snapshots (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    review_id uuid NOT NULL REFERENCES team_transfer_reviews(id),
    kind text NOT NULL CHECK(kind IN ('identity','group','embedding')),
    key text NOT NULL CHECK(length(key) IN (36,64)),
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    PRIMARY KEY(job_id,review_id,kind,key)
);
CREATE TABLE team_transfer_parts (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    snapshot_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK(ordinal>=0),
    bytes integer NOT NULL CHECK(bytes BETWEEN 1 AND 262144),
    digest text NOT NULL CHECK(length(digest)=64),
    PRIMARY KEY(job_id,snapshot_id,ordinal)
);
CREATE TABLE team_transfer_fragments (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    snapshot_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK(ordinal>=0),
    part_offset integer NOT NULL CHECK(part_offset>=0),
    bytes integer NOT NULL CHECK(bytes BETWEEN 1 AND 65536),
    section integer NOT NULL CHECK(section>=0),
    copy_id text NOT NULL CHECK(length(copy_id)=64),
    space_id uuid,
    owner_membership_id uuid,
    space_generation bigint NOT NULL CHECK(space_generation>=0),
    row_offset bigint NOT NULL CHECK(row_offset>=0),
    row_bytes bigint NOT NULL CHECK(row_bytes>0 AND row_offset+bytes<=row_bytes),
    ciphertext text NOT NULL CHECK(octet_length(ciphertext)<=262144),
    PRIMARY KEY(job_id,snapshot_id,ordinal,part_offset),
    UNIQUE(job_id,snapshot_id,copy_id,row_offset)
);
CREATE INDEX team_transfer_fragment_disposal ON team_transfer_fragments(job_id,copy_id);
CREATE TABLE team_transfer_validated_rows (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    copy_id text NOT NULL CHECK(length(copy_id)=64),
    section integer NOT NULL CHECK(section>=0),
    row_key jsonb NOT NULL CHECK(jsonb_typeof(row_key)='object'),
    digest text NOT NULL CHECK(length(digest)=64),
    bytes bigint NOT NULL CHECK(bytes>0),
    PRIMARY KEY(job_id,copy_id)
);
CREATE TABLE team_transfer_rebuild_documents (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    id uuid NOT NULL,
    copy_id text NOT NULL CHECK(length(copy_id)=64),
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL CHECK(space_generation>0),
    bytes bigint NOT NULL CHECK(bytes>0),
    kind text NOT NULL CHECK(kind IN ('evidence','topic')),
    state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','started','complete','ambiguous')),
    consent_version text NOT NULL DEFAULT '',
    batch_id uuid,
    ciphertext text NOT NULL,
    vector_ciphertext text NOT NULL DEFAULT '',
    PRIMARY KEY(job_id,id),
    UNIQUE(job_id,copy_id,kind)
);
CREATE TABLE team_transfer_rebuild_consents (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    version text NOT NULL CHECK(length(version)=64),
    contract_fingerprint text NOT NULL CHECK(length(contract_fingerprint)=64),
    provider_fingerprint text NOT NULL CHECK(length(provider_fingerprint)=64),
    body jsonb NOT NULL CHECK(jsonb_typeof(body)='object'),
    PRIMARY KEY(job_id,version)
);
CREATE TABLE team_transfer_rebuild_history (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    document_id uuid NOT NULL,
    copy_id text NOT NULL CHECK(length(copy_id)=64),
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL CHECK(space_generation>0),
    consent_version text NOT NULL CHECK(length(consent_version) IN (0,64)),
    document_ciphertext text NOT NULL,
    vector_ciphertext text NOT NULL,
    PRIMARY KEY(job_id,document_id,consent_version)
);
CREATE TABLE team_transfer_record_copies (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    copy_id text NOT NULL CHECK(length(copy_id)=64),
    section integer NOT NULL CHECK(section>=0),
    current_key_hash text NOT NULL CHECK(length(current_key_hash)=64),
    space_id uuid,
    space_generation bigint NOT NULL CHECK(space_generation>=0),
    state text NOT NULL CHECK(state IN ('staged','retained','active','disposal_pending','disposed','held')),
    PRIMARY KEY(job_id,copy_id)
);
CREATE TABLE team_transfer_snapshot_cursors (
    job_id uuid PRIMARY KEY REFERENCES team_transfer_jobs(id),
    snapshot_id uuid NOT NULL,
    section integer NOT NULL DEFAULT 0,
    cursor jsonb NOT NULL DEFAULT '[]',
    record_key jsonb,
    record_offset bigint NOT NULL DEFAULT 0,
    ordinal integer NOT NULL DEFAULT 0,
    rows bigint NOT NULL DEFAULT 0,
    bytes bigint NOT NULL DEFAULT 0,
    complete boolean NOT NULL DEFAULT false
);
CREATE TABLE team_transfer_history (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    source_event_id uuid NOT NULL,
    team_id uuid NOT NULL REFERENCES teams(id),
    occurred_at timestamptz NOT NULL,
    operation text NOT NULL,
    entity_type text NOT NULL,
    entity_id text NOT NULL,
    actor_reference text NOT NULL,
    memory_space_id uuid,
    entity_reference_omitted boolean NOT NULL DEFAULT false,
    PRIMARY KEY(job_id,source_event_id)
);
CREATE TABLE team_transfer_copies (
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    team_id uuid NOT NULL,
    space_id uuid NOT NULL,
    owner_membership_id uuid,
    generation bigint NOT NULL,
    peer_id uuid NOT NULL,
    privacy_version bigint NOT NULL DEFAULT 0 CHECK(privacy_version>=0),
    local_hold boolean NOT NULL DEFAULT false,
    state text NOT NULL CHECK(state IN ('staged','retained','active','disposal_pending','disposed','held')),
    disposal_receipt text NOT NULL DEFAULT '',
    PRIMARY KEY(job_id,space_id,generation)
);
CREATE TABLE team_transfer_privacy_operations (
    id uuid PRIMARY KEY,
    job_id uuid NOT NULL REFERENCES team_transfer_jobs(id),
    local_operation_id uuid,
    kind text NOT NULL DEFAULT 'erasure' CHECK(kind IN ('erasure','staging_disposal')),
    owner_membership_id uuid,
    space_id uuid,
    generation bigint NOT NULL,
    request_hash text NOT NULL,
    phase text NOT NULL CHECK(phase IN ('approval_required','checking_holds','prepared','purging','pending_peer','completed','held')),
    body jsonb NOT NULL,
    local_receipt text NOT NULL DEFAULT '',
    peer_receipt text NOT NULL DEFAULT '',
    revision bigint NOT NULL DEFAULT 0 CHECK(revision>=0),
    worker_id text NOT NULL DEFAULT '',
    fence bigint NOT NULL DEFAULT 0,
    lease_until timestamptz,
    next_attempt_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(job_id,space_id,generation,request_hash),
    CHECK(kind<>'erasure' OR space_id IS NOT NULL)
);

CREATE UNIQUE INDEX team_transfer_privacy_local_operation ON team_transfer_privacy_operations(job_id,local_operation_id) WHERE local_operation_id IS NOT NULL;
CREATE UNIQUE INDEX team_transfer_privacy_staging_disposal ON team_transfer_privacy_operations(job_id,kind) WHERE kind='staging_disposal';
CREATE INDEX team_transfer_privacy_due ON team_transfer_privacy_operations(next_attempt_at,id) WHERE phase<>'completed';

CREATE TABLE team_transfer_privacy_targets (
    operation_id uuid NOT NULL REFERENCES team_transfer_privacy_operations(id),
    origin text NOT NULL CHECK(origin IN ('local','peer')),
    kind text NOT NULL CHECK(kind IN ('canonical','copy')),
    key_hash text NOT NULL CHECK(length(key_hash)=64),
    space_id uuid,
    PRIMARY KEY(operation_id,origin,kind,key_hash)
);
CREATE TABLE team_transfer_privacy_hold_spaces (
    operation_id uuid NOT NULL REFERENCES team_transfer_privacy_operations(id),
    space_id uuid NOT NULL,
    PRIMARY KEY(operation_id,space_id)
);
CREATE TABLE team_transfer_privacy_peer_polls (
    job_id uuid PRIMARY KEY REFERENCES team_transfer_jobs(id),
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0 CHECK(generation>=0)
);

CREATE FUNCTION dense_mem_transfer_copy_key(p_table text,p_key jsonb) RETURNS text LANGUAGE sql IMMUTABLE AS $copy_key$
    SELECT encode(sha256(convert_to(p_table||':'||p_key::text,'UTF8')),'hex')
$copy_key$;

DO $security$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['team_transfer_identity','team_transfer_pairings','team_transfer_choices','team_transfer_reviews',
        'team_transfer_jobs','team_transfer_start_receipts','team_transfer_nonces','team_transfer_comparisons','team_transfer_comparison_progress',
        'team_transfer_fences','team_transfer_parts','team_transfer_fragments','team_transfer_validated_rows','team_transfer_record_copies','team_transfer_snapshot_cursors','team_transfer_history','team_transfer_copies','team_transfer_privacy_operations','team_transfer_privacy_targets','team_transfer_privacy_hold_spaces','team_transfer_privacy_peer_polls','team_transfer_identity_mappings','team_transfer_group_comparisons','team_transfer_embedding_mappings','team_transfer_mapping_snapshots','team_transfer_rebuild_documents','team_transfer_rebuild_consents','team_transfer_rebuild_history'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY',relation);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY',relation);
        EXECUTE format('CREATE POLICY transfer_internal ON %I USING(current_setting(''app.tx_mode'',true) IN (''system'',''migration'')) WITH CHECK(current_setting(''app.tx_mode'',true) IN (''system'',''migration''))',relation);
    END LOOP;
END $security$;

CREATE FUNCTION dense_mem_transfer_staging_team(p_team uuid) RETURNS boolean LANGUAGE sql STABLE AS $staging$
    SELECT current_setting('app.tx_mode',true)='system' AND EXISTS(
        SELECT 1 FROM team_transfer_fences fence JOIN team_transfer_jobs job ON job.id=fence.job_id
        WHERE fence.team_id=p_team AND fence.job_id=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid
          AND fence.direction='destination' AND fence.state='staging' AND NOT fence.invalidated
          AND job.team_id=p_team AND job.direction='destination' AND job.phase NOT IN ('aborted','completed'))
$staging$;

DO $history_insert$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['remember_submitted_items','remember_item_partitions',
        'session_submissions','session_events','session_extraction_checkpoints','session_submission_receipts'] LOOP
        EXECUTE format('CREATE POLICY transfer_history_insert ON %1$I FOR INSERT WITH CHECK (
            dense_mem_transfer_staging_team(team_id) AND space_generation>0 AND EXISTS(
                SELECT 1 FROM memory_spaces space WHERE space.team_id=%1$I.team_id AND space.id=%1$I.space_id
                    AND space.generation>=%1$I.space_generation AND (NOT %2$L::boolean OR space.kind=''private'')))',
            relation, starts_with(relation,'session_'));
    END LOOP;
END $history_insert$;

DO $provenance_rebase$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['remember_submitted_items','remember_item_partitions'] LOOP
        EXECUTE format($policy$CREATE POLICY private_memory_generation_rebase ON %1$I FOR UPDATE USING (
            current_setting('app.tx_mode',true)='system' AND space_id=NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid
            AND EXISTS(SELECT 1 FROM private_memory_erasure_operations operation
                WHERE operation.id=NULLIF(current_setting('app.private_erasure_operation_id',true),'')::uuid
                    AND operation.status='processing' AND operation.team_id=%1$I.team_id)
        ) WITH CHECK (
            current_setting('app.tx_mode',true)='system' AND space_id=NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid
            AND space_generation=dense_mem_active_space_generation(team_id,space_id))$policy$, relation);
        EXECUTE format('CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON %I
            FOR EACH ROW EXECUTE FUNCTION dense_mem_guard_private_generation_rebase()', relation);
    END LOOP;
END $provenance_rebase$;

CREATE OR REPLACE FUNCTION dense_mem_initialize_membership_private_space() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $membership$
DECLARE previous_mode text:=current_setting('app.tx_mode',true);
BEGIN
    IF NEW.status='active' AND NOT NEW.transfer_access_denied THEN
        PERFORM set_config('app.tx_mode','system',true);
        IF EXISTS(SELECT 1 FROM actor_identities WHERE id=NEW.actor_identity_id AND active) THEN
            PERFORM dense_mem_ensure_private_space(NEW.team_id,NEW.id);
        END IF;
        PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    END IF;
    RETURN NEW;
END $membership$;

CREATE OR REPLACE FUNCTION dense_mem_evidence_fragment_occurrence_defaults() RETURNS trigger LANGUAGE plpgsql AS $occurrence$
BEGIN
    IF dense_mem_transfer_staging_team(NEW.team_id) THEN RETURN NEW; END IF;
    INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,
        ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,
        authority,source_ref,source_id,source_revision_id,labels,metadata,force_insert,created_at)
    VALUES(NEW.team_id,NEW.fragment_id,NEW.fragment_id,NEW.owner_profile_id,NEW.ingest_id,NEW.owner_profile_id,
        NEW.space_id,NEW.space_generation,NEW.evidence_index,NEW.content,NEW.content_hash,NEW.source_type,
        NEW.authority,NEW.source_ref,NEW.source_id,NEW.source_revision_id,NEW.labels,NEW.metadata,NEW.force_insert,NEW.created_at)
    ON CONFLICT(team_id,occurrence_id) DO NOTHING;
    RETURN NEW;
END $occurrence$;

CREATE OR REPLACE FUNCTION prevent_append_only_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode', true) = 'system' THEN
        IF dense_mem_private_generation_rebase(to_jsonb(OLD), to_jsonb(NEW)) THEN RETURN NEW; END IF;
    END IF;
    IF TG_OP = 'UPDATE' AND TG_TABLE_NAME = 'remember_failure_artifacts' THEN
        IF current_setting('app.tx_mode', true) = 'system'
           AND NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid IS NOT NULL
           AND COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) =
               (current_setting('app.remember_failure_artifact_retention_value', true) = 'true')
           AND (to_jsonb(NEW) - ARRAY['retained_by_legal_hold']) = (to_jsonb(OLD) - ARRAY['retained_by_legal_hold'])
           AND EXISTS (
               SELECT 1
               FROM remember_attempts AS attempt
               WHERE attempt.team_id = NEW.team_id
                 AND attempt.attempt_id = NEW.attempt_id
                 AND attempt.owner_profile_id = NEW.owner_profile_id
                 AND attempt.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
           )
           AND (
               (COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) AND EXISTS (
                   SELECT 1
                   FROM private_memory_legal_holds AS hold
                   WHERE hold.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
                     AND hold.released_at IS NULL
               ))
               OR
               (NOT COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) AND NOT EXISTS (
                   SELECT 1
                   FROM private_memory_legal_holds AS hold
                   WHERE hold.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
                     AND hold.released_at IS NULL
               ))
           ) THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND (
           NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid
               = NULLIF(to_jsonb(OLD)->>'space_id', '')::uuid
           OR (
               TG_TABLE_NAME IN ('remember_attempt_events', 'remember_failure_artifacts', 'semantic_assessments')
               AND EXISTS (
                   SELECT 1
                   FROM remember_attempts AS attempt
                   WHERE attempt.team_id = NULLIF(to_jsonb(OLD)->>'team_id', '')::uuid
                     AND attempt.attempt_id = NULLIF(to_jsonb(OLD)->>'attempt_id', '')::uuid
                     AND attempt.owner_profile_id = NULLIF(to_jsonb(OLD)->>'owner_profile_id', '')::uuid
                     AND attempt.space_id = NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid
               )
           )
           OR (
               TG_TABLE_NAME = 'remember_failure_artifacts'
               AND current_setting('app.remember_failure_artifact_purge', true) = 'true'
           )
           OR (
               TG_TABLE_NAME = 'remember_failure_artifacts'
               AND pg_trigger_depth() > 1
               AND NULLIF(current_setting('app.private_erasure_space_id', true), '') IS NOT NULL
           )
       ) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% is append-only: % operations are not allowed', TG_TABLE_NAME, TG_OP;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION public.dense_mem_memory_space_defaults() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $space$
DECLARE current_generation bigint; current_state text; current_space_team uuid;
    previous_mode text; previous_team text;
BEGIN
    IF TG_OP='UPDATE' AND current_setting('app.tx_mode',true)='system' THEN
        IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
    END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id:=dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN NEW.space_generation:=NULL; RETURN NEW; END IF;
    previous_mode:=current_setting('app.tx_mode',true);
    previous_team:=current_setting('app.current_team_id',true);
    IF previous_mode IN ('team','profile') AND
       (NEW.team_id IS NULL OR NULLIF(previous_team,'')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team','profile','system','migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode','system',true);
    SELECT generation,lifecycle_state,team_id INTO current_generation,current_state,current_space_team
        FROM memory_spaces WHERE id=NEW.space_id FOR KEY SHARE;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id)
       AND NEW.space_generation>0 AND NEW.space_generation<=current_generation THEN RETURN NEW; END IF;
    IF current_state<>'active' THEN RAISE EXCEPTION 'memory space is not writable'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $space$;

CREATE OR REPLACE FUNCTION validate_synchronous_write_space_generation() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $generation$
DECLARE tx_mode text:=COALESCE(current_setting('app.tx_mode',true),'');
    current_team text:=COALESCE(current_setting('app.current_team_id',true),''); active_generation bigint;
BEGIN
    IF NEW.space_id IS NULL THEN
        IF NEW.space_generation IS NOT NULL THEN RAISE EXCEPTION 'space_generation requires space_id'; END IF;
        RETURN NEW;
    END IF;
    IF tx_mode IN ('team','profile') AND
       (NEW.team_id IS NULL OR NULLIF(current_team,'')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF tx_mode NOT IN ('team','profile','system','migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    IF TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id) THEN
        SELECT generation INTO active_generation FROM memory_spaces
            WHERE team_id=NEW.team_id AND id=NEW.space_id FOR KEY SHARE;
        IF NEW.space_generation>0 AND NEW.space_generation<=active_generation THEN RETURN NEW; END IF;
    END IF;
    active_generation:=dense_mem_active_space_generation(NEW.team_id,NEW.space_id);
    IF active_generation IS NULL THEN RAISE EXCEPTION 'memory space is not active'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=active_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM active_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $generation$;

CREATE POLICY transfer_marker_history_insert ON historical_topic_marker_dispositions FOR INSERT
    WITH CHECK(dense_mem_transfer_staging_team(team_id));

DROP TRIGGER evidence_conflict_preferred_position_check ON evidence_conflict_cases;
CREATE CONSTRAINT TRIGGER evidence_conflict_preferred_position_check
    AFTER INSERT OR UPDATE OF team_id,conflict_id,preferred_position_id ON evidence_conflict_cases
    DEFERRABLE INITIALLY IMMEDIATE FOR EACH ROW
    EXECUTE FUNCTION validate_evidence_conflict_preferred_position();

CREATE OR REPLACE FUNCTION dense_mem_validate_topic_outcome() RETURNS trigger LANGUAGE plpgsql AS $outcome$
DECLARE topic_ids uuid[]; evidence_scope boolean;
    importing boolean:=TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id);
BEGIN
    IF TG_TABLE_NAME='topic_assignment_outcomes' THEN
        SELECT EXISTS(SELECT 1 FROM evidence_fragments WHERE team_id=NEW.team_id AND fragment_id=NEW.evidence_id
            AND space_id=NEW.shared_space_id AND space_generation=NEW.space_generation) INTO evidence_scope;
        IF NOT evidence_scope THEN RAISE EXCEPTION 'assignment Evidence is outside its publication scope' USING ERRCODE='23514'; END IF;
        topic_ids:=NEW.topic_ids;
    ELSE
        topic_ids:=array_remove(ARRAY[NEW.topic_id,NEW.parent_topic_id],NULL);
    END IF;
    IF cardinality(topic_ids)<>(SELECT count(*) FROM topic_record_heads h
        WHERE h.team_id=NEW.team_id AND h.shared_space_id=NEW.shared_space_id AND h.space_generation=NEW.space_generation
          AND h.kind='topic' AND (importing OR NOT h.retired) AND h.record_id=ANY(topic_ids)) THEN
        RAISE EXCEPTION 'outcome requires distinct Topics in its active scope' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $outcome$;

CREATE FUNCTION dense_mem_transfer_guard() RETURNS trigger LANGUAGE plpgsql AS $guard$
DECLARE before_row jsonb; after_row jsonb; team uuid; fence team_transfer_fences; own_job uuid;
    previous_mode text:=current_setting('app.tx_mode',true); privacy_space uuid; privacy_action text; actual_space uuid; own_intent uuid; privacy_allowed boolean; reservation record; primary_key jsonb; local_tags text[]; prefix text;
BEGIN
    before_row:=CASE WHEN TG_OP='INSERT' THEN '{}'::jsonb ELSE to_jsonb(OLD) END;
    after_row:=CASE WHEN TG_OP='DELETE' THEN '{}'::jsonb ELSE to_jsonb(NEW) END;
    PERFORM set_config('app.tx_mode','system',true);
    own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
    IF own_job IS NULL THEN PERFORM pg_advisory_xact_lock_shared(28130002); END IF;
    IF TG_OP<>'DELETE' THEN
        SELECT jsonb_agg(after_row->attribute.attname ORDER BY key.position) INTO primary_key
        FROM pg_index index_row CROSS JOIN LATERAL unnest(index_row.indkey) WITH ORDINALITY key(attnum,position)
        JOIN pg_attribute attribute ON attribute.attrelid=index_row.indrelid AND attribute.attnum=key.attnum
        WHERE index_row.indrelid=TG_RELID AND index_row.indisprimary;
        FOR reservation IN SELECT job.id,job.body->'review'->>'destination_name' AS destination_name,
            pairing.body->'request'->>'challenge' AS challenge,comparison.tag
            FROM team_transfer_jobs job JOIN team_transfer_pairings pairing ON pairing.id=job.pairing_id
            LEFT JOIN team_transfer_comparisons comparison ON comparison.pairing_id=job.pairing_id
                AND comparison.source_fingerprint=job.body->'review'->'inventory'->>'fingerprint'
                AND comparison.section=(SELECT ordinal-1 FROM jsonb_array_elements(job.body->'review'->'inventory'->'categories') WITH ORDINALITY category(value,ordinal) WHERE value->>'name'=TG_TABLE_NAME)
            WHERE job.direction='destination' AND job.phase NOT IN ('completed','aborted') AND job.id IS DISTINCT FROM own_job
        LOOP
            local_tags:=ARRAY[encode(sha256(convert_to(reservation.challenge||':'||TG_TABLE_NAME||':primary:'||primary_key::text,'UTF8')),'hex')];
            IF TG_TABLE_NAME IN ('sso_providers','sso_identities','identity_external_links','embedding_contracts') THEN local_tags:=ARRAY[]::text[]; END IF;
            IF TG_TABLE_NAME='credentials' AND after_row->>'kind'='api_key' THEN
                prefix:=after_row->>'key_prefix';
                local_tags:=local_tags||ARRAY[encode(sha256(convert_to(reservation.challenge||':credentials:lookup_exact:'||prefix,'UTF8')),'hex'),
                    encode(sha256(convert_to(reservation.challenge||':credentials:'||CASE WHEN length(prefix)=12 THEN 'lookup_with_legacy:' ELSE 'lookup_with_current:' END||left(prefix,12),'UTF8')),'hex')];
            END IF;
            IF reservation.tag=ANY(local_tags) OR (TG_TABLE_NAME='teams' AND lower(after_row->>'name')=lower(reservation.destination_name)) THEN
                RAISE EXCEPTION 'team transfer reserves this identifier' USING ERRCODE='55000';
            END IF;
        END LOOP;
    END IF;
    IF TG_TABLE_NAME IN ('actor_identities','sso_identities','sso_providers','identity_external_links') AND TG_OP<>'INSERT' THEN
        UPDATE team_transfer_fences source_fence SET invalidated=true,invalidation_reason='shared_identity_or_provider_changed',updated_at=clock_timestamp()
        WHERE source_fence.state='paused' AND EXISTS(SELECT 1 FROM team_memberships membership WHERE membership.team_id=source_fence.team_id
            AND CASE WHEN TG_TABLE_NAME='sso_providers' THEN membership.sso_provider_id=(before_row->>'id')::uuid
                WHEN TG_TABLE_NAME='identity_external_links' THEN membership.actor_identity_id=(before_row->>'identity_id')::uuid
                ELSE membership.actor_identity_id=(before_row->>'id')::uuid END);
    END IF;
    team:=NULLIF(COALESCE(after_row->>'team_id',before_row->>'team_id'),'')::uuid;
    IF TG_TABLE_NAME='teams' THEN team:=NULLIF(COALESCE(after_row->>'id',before_row->>'id'),'')::uuid; END IF;
    IF team IS NULL AND TG_TABLE_NAME='membership_grants' THEN
        SELECT team_id INTO team FROM team_memberships WHERE id=COALESCE(after_row->>'membership_id',before_row->>'membership_id')::uuid;
    END IF;
    IF team IS NULL AND TG_TABLE_NAME IN ('recall_outcomes','recall_rerank_outcomes') THEN
        SELECT team_id INTO team FROM recall_feedback_events WHERE recall_id=COALESCE(after_row->>'recall_id',before_row->>'recall_id');
    END IF;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    IF team IS NOT NULL THEN
        PERFORM set_config('app.tx_mode','system',true);
        PERFORM id FROM teams WHERE id=team FOR SHARE;
        PERFORM pg_advisory_xact_lock_shared(hashtextextended(team::text,2813));
        SELECT * INTO fence FROM team_transfer_fences WHERE team_id=team;
        own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
        own_intent:=NULLIF(current_setting('app.transfer_privacy_intent_id',true),'')::uuid;
        privacy_space:=NULLIF(current_setting('app.private_memory_requested_space_id',true),'')::uuid;
        privacy_action:=current_setting('app.private_memory_action',true);
        actual_space:=NULLIF(COALESCE(after_row->>'space_id',before_row->>'space_id',
            CASE WHEN TG_TABLE_NAME='memory_spaces' THEN COALESCE(after_row->>'id',before_row->>'id') END),'')::uuid;
        IF actual_space IS NULL AND TG_TABLE_NAME IN ('recall_outcomes','recall_rerank_outcomes') THEN
            SELECT space_id INTO actual_space FROM recall_feedback_events WHERE recall_id=COALESCE(after_row->>'recall_id',before_row->>'recall_id');
        END IF;
        IF TG_TABLE_NAME<>'private_memory_erasure_operations' AND EXISTS(
            SELECT 1 FROM team_transfer_privacy_operations intent JOIN team_transfer_privacy_hold_spaces affected ON affected.operation_id=intent.id
            WHERE intent.kind='erasure' AND intent.phase IN ('prepared','purging','pending_peer')
                AND affected.space_id=actual_space AND intent.id IS DISTINCT FROM own_intent) THEN
            RAISE EXCEPTION 'transfer privacy preparation freezes this lineage' USING ERRCODE='55000';
        END IF;
        IF fence.job_id IS NOT NULL AND fence.state IN ('paused','staging','released') AND own_job IS DISTINCT FROM fence.job_id THEN
            privacy_allowed:=false;
            IF TG_TABLE_NAME='private_memory_erasure_operations' AND TG_OP='UPDATE' AND
                before_row-ARRAY['status','attempt_count','fence','worker_id','lease_until','next_attempt_at','last_error_code','started_at','completed_at','updated_at'] =
                after_row-ARRAY['status','attempt_count','fence','worker_id','lease_until','next_attempt_at','last_error_code','started_at','completed_at','updated_at'] THEN
                SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent
                    WHERE intent.job_id=fence.job_id AND intent.local_operation_id=(after_row->>'id')::uuid
                        AND intent.phase='purging' AND COALESCE((intent.body->>'local_approved')::boolean,false)
                        AND COALESCE(intent.body->>'decision','')<>'' AND (
                            (after_row->>'status'='processing' AND after_row->>'worker_id'<>''
                                AND (after_row->>'fence')::bigint=(before_row->>'fence')::bigint+1
                                AND (intent.body->>'claim_fence')::bigint=(after_row->>'fence')::bigint
                                AND (intent.body->>'claim_authorized_until')::timestamptz>clock_timestamp()
                                AND (before_row->>'status'='queued' OR before_row->>'status'='processing' AND (before_row->>'lease_until')::timestamptz<clock_timestamp()))
                            OR (before_row->>'status'='processing' AND after_row->>'fence'=before_row->>'fence' AND (
                                (after_row->>'status'='processing' AND after_row->>'worker_id'=before_row->>'worker_id'
                                    AND (before_row->>'lease_until')::timestamptz>clock_timestamp()
                                    AND (after_row->>'lease_until')::timestamptz>(before_row->>'lease_until')::timestamptz)
                                OR (after_row->>'status' IN ('queued','failed') AND after_row->>'worker_id'='' AND after_row->>'lease_until' IS NULL)))))
                    INTO privacy_allowed;
            ELSIF privacy_space IS NOT NULL AND privacy_action IN ('hold','release_hold') THEN
                privacy_allowed:=actual_space IN (SELECT space_id FROM dense_mem_private_lineage_spaces(privacy_space));
            ELSIF fence.state='paused' AND privacy_space IS NOT NULL AND privacy_action='request' THEN
                privacy_allowed:=actual_space=privacy_space OR
                    (TG_TABLE_NAME='team_memberships' AND COALESCE(after_row->>'id',before_row->>'id')=(SELECT owner_membership_id::text FROM memory_spaces WHERE id=privacy_space)
                        AND TG_OP='UPDATE' AND after_row->>'status'<>'active') OR
                    (TG_TABLE_NAME='membership_grants' AND TG_OP='DELETE' AND before_row->>'membership_id'=(SELECT owner_membership_id::text FROM memory_spaces WHERE id=privacy_space)) OR
                    (TG_TABLE_NAME='credentials' AND TG_OP='UPDATE' AND after_row->>'status'<>'active' AND EXISTS(
                        SELECT 1 FROM memory_spaces space JOIN team_memberships membership ON membership.id=space.owner_membership_id
                        WHERE space.id=privacy_space AND membership.actor_identity_id=COALESCE(after_row->>'actor_identity_id',before_row->>'actor_identity_id')::uuid));
            END IF;
            IF privacy_allowed OR (fence.state='paused' AND TG_TABLE_NAME='credentials' AND TG_OP='UPDATE'
                AND (after_row->>'status'<>'active' OR after_row->>'revoked_at' IS NOT NULL)) OR
               (fence.state='paused' AND current_setting('app.transfer_security_action',true)='revoke_credential' AND TG_OP='UPDATE' AND
                ((TG_TABLE_NAME='team_memberships' AND after_row->>'status'<>'active') OR
                 (TG_TABLE_NAME='oauth_grants' AND after_row->>'revoked_at' IS NOT NULL) OR
                 (TG_TABLE_NAME='actor_identities' AND after_row->>'active'='false'))) THEN
                IF fence.state='paused' THEN
                    UPDATE team_transfer_fences SET invalidated=true,invalidation_reason='security_or_privacy_changed',updated_at=clock_timestamp() WHERE team_id=team;
                END IF;
                IF TG_TABLE_NAME='private_memory_erasure_operations' AND after_row->>'status'='completed' THEN
                    RAISE EXCEPTION 'transfer copies require coordinated privacy verification' USING ERRCODE='55000';
                END IF;
            ELSE
                RAISE EXCEPTION 'team transfer blocks this mutation' USING ERRCODE='55000';
            END IF;
        END IF;
        PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $guard$;

CREATE FUNCTION dense_mem_team_transfer_available(p_team uuid) RETURNS boolean LANGUAGE plpgsql AS $available$
DECLARE previous_mode text:=current_setting('app.tx_mode',true); available boolean;
BEGIN
    PERFORM set_config('app.tx_mode','system',true);
    SELECT NOT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=p_team AND state IN ('paused','staging','released')) INTO available;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN available;
END $available$;

CREATE FUNCTION dense_mem_team_transfer_revocation_allowed(p_team uuid) RETURNS boolean LANGUAGE plpgsql AS $revocation$
DECLARE previous_mode text:=current_setting('app.tx_mode',true); allowed boolean;
BEGIN
    IF previous_mode NOT IN ('team','profile','system','migration') OR
       (previous_mode IN ('team','profile') AND p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid) THEN RETURN false; END IF;
    PERFORM set_config('app.tx_mode','system',true);
    SELECT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=p_team AND direction='source' AND state='paused') INTO allowed;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN allowed;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $revocation$;

CREATE OR REPLACE FUNCTION dense_mem_sso_memory_grants(p_team UUID,p_identity UUID) RETURNS TEXT[]
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $$
DECLARE previous_mode TEXT; provider UUID; provider_revision BIGINT; subject_name TEXT; member UUID; maximum TEXT[]; membership_group_id TEXT; current_group TEXT;
 connector UUID; groups TEXT[]; allowed TEXT[] := ARRAY[]::text[]; mapped RECORD;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 IF previous_mode NOT IN ('team','profile','system','migration') OR
  (previous_mode IN ('team','profile') AND p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid) THEN RETURN allowed; END IF;
 PERFORM set_config('app.tx_mode','system',true);
 SELECT identity.provider_id,identity.subject,authority.authority_revision INTO provider,subject_name,provider_revision
 FROM sso_identities identity JOIN sso_providers authority ON authority.id=identity.provider_id
 WHERE identity.id=p_identity AND identity.active AND authority.enabled AND authority.retired_at IS NULL
 FOR SHARE OF authority;
 IF provider IS NOT NULL THEN
  PERFORM 1 FROM sso_directory_connectors WHERE provider_id=provider ORDER BY id FOR SHARE;
  PERFORM 1 FROM sso_identities WHERE id=p_identity AND provider_id=provider AND subject=subject_name AND active FOR SHARE;
  IF NOT FOUND THEN
   PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
   RETURN allowed;
  END IF;
  SELECT id INTO connector FROM sso_directory_connectors WHERE provider_id=provider AND status='active';
  IF connector IS NULL THEN
   SELECT cache.groups INTO groups FROM sso_entitlement_cache cache
   WHERE cache.provider_id=provider AND cache.subject=subject_name AND cache.status='active' AND cache.authority_revision=provider_revision AND cache.expires_at>clock_timestamp() FOR SHARE;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=ANY(groups)
     AND mapping.enabled AND mapping.retired_at IS NULL ORDER BY mapping.id FOR SHARE LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  ELSE
   SELECT sso_group_id INTO membership_group_id FROM team_memberships WHERE team_id=p_team AND actor_identity_id=p_identity;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    JOIN sso_directory_groups directory_group ON directory_group.connector_id=connector AND directory_group.active
     AND mapping.group_id=CASE WHEN directory_group.external_id<>'' THEN directory_group.external_id ELSE directory_group.id::text END
    JOIN sso_directory_group_memberships edge ON edge.connector_id=connector AND edge.group_id=directory_group.id
    JOIN sso_directory_users directory_user ON directory_user.connector_id=connector AND directory_user.id=edge.user_id AND directory_user.active AND directory_user.identity_id=p_identity
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=membership_group_id AND mapping.enabled AND mapping.retired_at IS NULL
    ORDER BY mapping.id,directory_group.id,directory_user.id FOR SHARE OF mapping,directory_group,edge,directory_user LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  END IF;
  PERFORM 1 FROM actor_identities WHERE id=p_identity AND active FOR SHARE;
  IF NOT FOUND THEN allowed:=ARRAY[]::text[]; END IF;
  SELECT membership.id,membership.maximum_grants,membership.sso_group_id INTO member,maximum,current_group
  FROM team_memberships membership WHERE membership.team_id=p_team AND membership.actor_identity_id=p_identity
   AND membership.status='active' AND NOT membership.transfer_access_denied AND membership.sso_entitlement_status='active' AND membership.sso_provider_id=provider FOR SHARE;
  IF member IS NULL OR (connector IS NOT NULL AND current_group IS DISTINCT FROM membership_group_id) THEN allowed:=ARRAY[]::text[];
  ELSE
   SELECT COALESCE(array_agg(grant_name),ARRAY[]::text[]) INTO allowed FROM (
    SELECT grant_name FROM membership_grants WHERE membership_id=member AND grant_name=ANY(maximum) AND grant_name=ANY(allowed) FOR SHARE
   ) live_grants;
  END IF;
 END IF;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN allowed;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION dense_mem_transfer_invalidate_access() RETURNS trigger LANGUAGE plpgsql AS $access$
DECLARE before_row jsonb; after_row jsonb; own_job uuid;
    previous_mode text:=current_setting('app.tx_mode',true);
BEGIN
    before_row:=CASE WHEN TG_OP='INSERT' THEN '{}'::jsonb ELSE to_jsonb(OLD) END;
    after_row:=CASE WHEN TG_OP='DELETE' THEN '{}'::jsonb ELSE to_jsonb(NEW) END;
    own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
    PERFORM set_config('app.tx_mode','system',true);
    IF own_job IS NULL AND TG_TABLE_NAME IN ('actor_identities','sso_identities','sso_providers','identity_external_links','sso_group_mappings','team_memberships',
        'sso_directory_connectors','sso_directory_groups','sso_directory_group_bindings','sso_directory_users','sso_directory_group_memberships') AND
        ((before_row-'updated_at'-'last_login_at'-'last_entitlement_check_at'-'display_name'-'email'
            -'sso_last_login_at'-'sso_last_entitlement_checked_at'-'sso_profile_name') IS DISTINCT FROM
         (after_row-'updated_at'-'last_login_at'-'last_entitlement_check_at'-'display_name'-'email'
            -'sso_last_login_at'-'sso_last_entitlement_checked_at'-'sso_profile_name')) THEN
        UPDATE team_transfer_fences destination SET invalidated=true,invalidation_reason='destination_access_changed',updated_at=clock_timestamp()
        FROM team_transfer_jobs job WHERE job.id=destination.job_id AND destination.direction='destination' AND destination.state='staging' AND
          ((TG_TABLE_NAME='team_memberships' AND EXISTS(SELECT 1 FROM team_transfer_mapping_snapshots mapping
              WHERE mapping.job_id=job.id AND mapping.review_id=(job.body->'review'->>'id')::uuid AND mapping.kind='identity'
                AND mapping.body->>'destination_id'=COALESCE(after_row->>'actor_identity_id',before_row->>'actor_identity_id'))) OR
           EXISTS(SELECT 1 FROM jsonb_array_elements(job.body->'review'->'mappings') mapping
              WHERE COALESCE(NULLIF(mapping->>'destination_id','00000000-0000-0000-0000-000000000000'),mapping->>'source_id')=
                CASE WHEN TG_TABLE_NAME='sso_providers' THEN COALESCE(after_row->>'id',before_row->>'id')
                     WHEN TG_TABLE_NAME IN ('actor_identities','identity_external_links') THEN COALESCE(after_row->>'provider',before_row->>'provider')
                     WHEN TG_TABLE_NAME IN ('sso_identities','sso_group_mappings','sso_directory_connectors') THEN COALESCE(after_row->>'provider_id',before_row->>'provider_id')
                     ELSE (SELECT provider_id::text FROM sso_directory_connectors WHERE id=COALESCE(after_row->>'connector_id',before_row->>'connector_id')::uuid) END));
    END IF;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN NULL;
END $access$;

DO $guards$
DECLARE relation record;
BEGIN
    FOR relation IN SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='public' AND c.relkind IN ('r','p') AND NOT c.relispartition
          AND c.relname NOT LIKE 'team_transfer_%' AND c.relname NOT IN ('audit_log','operation_logs','v2_migration_corpus_items')
          AND (c.relname IN ('teams','membership_grants','sso_providers','sso_identities','identity_external_links','embedding_contracts','recall_outcomes','recall_rerank_outcomes',
              'sso_directory_connectors','sso_directory_groups','sso_directory_group_bindings','sso_directory_users','sso_directory_group_memberships') OR EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=c.oid AND a.attname='team_id' AND NOT a.attisdropped))
    LOOP
        EXECUTE format('CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION dense_mem_transfer_guard()',relation.relname);
        IF relation.relname IN ('actor_identities','sso_identities','sso_providers','identity_external_links','sso_group_mappings','team_memberships',
            'sso_directory_connectors','sso_directory_groups','sso_directory_group_bindings','sso_directory_users','sso_directory_group_memberships') THEN
            EXECUTE format('CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION dense_mem_transfer_invalidate_access()',relation.relname);
        END IF;
    END LOOP;
END $guards$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'team transfer requires forward recovery for state and copy lineage'; END $$;
-- +goose StatementEnd
