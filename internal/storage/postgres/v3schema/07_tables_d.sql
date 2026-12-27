CREATE TABLE public.topic_membership_revision_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    format_version smallint DEFAULT 1 NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT topic_membership_revision_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND ((body ->> 'kind'::text) = 'assignment'::text) AND (octet_length((body)::text) <= 65536))),
    CONSTRAINT topic_membership_revision_payloads_format_version_check CHECK ((format_version = 1))
);

ALTER TABLE ONLY public.topic_membership_revision_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_revision_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    format_version smallint DEFAULT 1 NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT topic_revision_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND ((body ->> 'kind'::text) = 'topic'::text) AND (octet_length((body)::text) <= 65536))),
    CONSTRAINT topic_revision_payloads_format_version_check CHECK ((format_version = 1))
);

ALTER TABLE ONLY public.topic_revision_payloads FORCE ROW LEVEL SECURITY;

CREATE VIEW public.topic_all_revision_payloads WITH (security_invoker='true') AS
 SELECT topic_revision_payloads.team_id,
    topic_revision_payloads.shared_space_id,
    topic_revision_payloads.space_generation,
    topic_revision_payloads.record_id,
    topic_revision_payloads.version,
    topic_revision_payloads.format_version,
    topic_revision_payloads.body,
    'topic'::text AS kind
   FROM public.topic_revision_payloads
UNION ALL
 SELECT topic_membership_revision_payloads.team_id,
    topic_membership_revision_payloads.shared_space_id,
    topic_membership_revision_payloads.space_generation,
    topic_membership_revision_payloads.record_id,
    topic_membership_revision_payloads.version,
    topic_membership_revision_payloads.format_version,
    topic_membership_revision_payloads.body,
    'assignment'::text AS kind
   FROM public.topic_membership_revision_payloads
UNION ALL
 SELECT evidence_equivalence_revision_payloads.team_id,
    evidence_equivalence_revision_payloads.shared_space_id,
    evidence_equivalence_revision_payloads.space_generation,
    evidence_equivalence_revision_payloads.record_id,
    evidence_equivalence_revision_payloads.version,
    evidence_equivalence_revision_payloads.format_version,
    evidence_equivalence_revision_payloads.body,
    'evidence_group'::text AS kind
   FROM public.evidence_equivalence_revision_payloads
UNION ALL
 SELECT historical_topic_override_revision_payloads.team_id,
    historical_topic_override_revision_payloads.shared_space_id,
    historical_topic_override_revision_payloads.space_generation,
    historical_topic_override_revision_payloads.record_id,
    historical_topic_override_revision_payloads.version,
    historical_topic_override_revision_payloads.format_version,
    historical_topic_override_revision_payloads.body,
    'override'::text AS kind
   FROM public.historical_topic_override_revision_payloads;

CREATE TABLE public.topic_assignment_outcomes (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    outcome_id uuid DEFAULT gen_random_uuid() NOT NULL,
    operation_id uuid,
    evidence_id uuid NOT NULL,
    input_hash text NOT NULL,
    method text NOT NULL,
    status text NOT NULL,
    topic_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    source_fingerprint text,
    CONSTRAINT topic_assignment_outcomes_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_assignment_outcomes_check1 CHECK (((status = 'assigned'::text) = (cardinality(topic_ids) > 0))),
    CONSTRAINT topic_assignment_outcomes_input_hash_check CHECK ((length(input_hash) > 0)),
    CONSTRAINT topic_assignment_outcomes_method_check CHECK (((length(method) >= 1) AND (length(method) <= 128))),
    CONSTRAINT topic_assignment_outcomes_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_assignment_outcomes_status_check CHECK ((status = ANY (ARRAY['assigned'::text, 'uncategorized'::text, 'ambiguous'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.topic_assignment_outcomes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_catalog_heads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT topic_catalog_heads_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_catalog_heads_revision_check CHECK ((revision >= 0)),
    CONSTRAINT topic_catalog_heads_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.topic_catalog_heads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_consolidation_assessments (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    left_topic_id uuid NOT NULL,
    left_version bigint NOT NULL,
    right_topic_id uuid NOT NULL,
    right_version bigint NOT NULL,
    embedding_contract_id uuid NOT NULL,
    completed_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT topic_consolidation_assessments_check CHECK ((left_topic_id < right_topic_id)),
    CONSTRAINT topic_consolidation_assessments_check1 CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_consolidation_assessments_left_version_check CHECK ((left_version > 0)),
    CONSTRAINT topic_consolidation_assessments_right_version_check CHECK ((right_version > 0)),
    CONSTRAINT topic_consolidation_assessments_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.topic_consolidation_assessments FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_draft_envelopes (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    owner_profile_id uuid NOT NULL,
    draft_id uuid NOT NULL,
    version bigint NOT NULL,
    format_version smallint DEFAULT 1 NOT NULL,
    envelope jsonb NOT NULL,
    edits_shape text NOT NULL,
    changes_shape text NOT NULL,
    edit_count integer NOT NULL,
    change_count integer NOT NULL,
    CONSTRAINT topic_draft_envelopes_change_count_check CHECK (((change_count >= 0) AND (change_count <= 64))),
    CONSTRAINT topic_draft_envelopes_changes_shape_check CHECK ((changes_shape = ANY (ARRAY['missing'::text, 'null'::text, 'array'::text]))),
    CONSTRAINT topic_draft_envelopes_edit_count_check CHECK (((edit_count >= 0) AND (edit_count <= 64))),
    CONSTRAINT topic_draft_envelopes_edits_shape_check CHECK ((edits_shape = ANY (ARRAY['missing'::text, 'null'::text, 'array'::text]))),
    CONSTRAINT topic_draft_envelopes_envelope_check CHECK ((jsonb_typeof(envelope) = 'object'::text)),
    CONSTRAINT topic_draft_envelopes_format_version_check CHECK ((format_version = 1))
);

ALTER TABLE ONLY public.topic_draft_envelopes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_draft_heads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    owner_profile_id uuid NOT NULL,
    draft_id uuid NOT NULL,
    version bigint NOT NULL,
    state text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT topic_draft_heads_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_draft_heads_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_draft_heads_state_check CHECK ((state = ANY (ARRAY['open'::text, 'published'::text, 'discarded'::text]))),
    CONSTRAINT topic_draft_heads_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.topic_draft_heads FORCE ROW LEVEL SECURITY;

CREATE VIEW public.topic_draft_head_records WITH (security_invoker='true') AS
 SELECT team_id,
    shared_space_id,
    space_generation,
    owner_profile_id,
    draft_id,
    version,
    state,
    public.dense_mem_feature_draft_body(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) AS body,
    updated_at
   FROM public.topic_draft_heads head;

CREATE TABLE public.topic_draft_revisions (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    owner_profile_id uuid NOT NULL,
    draft_id uuid NOT NULL,
    version bigint NOT NULL,
    operation_key text NOT NULL,
    request_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT topic_draft_revisions_operation_key_check CHECK (((length(operation_key) >= 1) AND (length(operation_key) <= 128))),
    CONSTRAINT topic_draft_revisions_request_hash_check CHECK ((request_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT topic_draft_revisions_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.topic_draft_revisions FORCE ROW LEVEL SECURITY;

CREATE VIEW public.topic_draft_revision_records WITH (security_invoker='true') AS
 SELECT team_id,
    shared_space_id,
    space_generation,
    owner_profile_id,
    draft_id,
    version,
    operation_key,
    request_hash,
    public.dense_mem_feature_draft_body(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) AS body,
    created_at
   FROM public.topic_draft_revisions revision;

CREATE TABLE public.topic_embeddings (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    topic_id uuid NOT NULL,
    topic_version bigint NOT NULL,
    embedding_contract_id uuid NOT NULL,
    embedding_dimensions integer NOT NULL,
    embedding public.vector NOT NULL,
    consolidation_pending boolean DEFAULT true NOT NULL,
    consolidation_batch_id uuid,
    consolidation_lease_until timestamp with time zone,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT topic_embeddings_check CHECK ((public.vector_dims(embedding) = embedding_dimensions)),
    CONSTRAINT topic_embeddings_check1 CHECK (((consolidation_batch_id IS NULL) = (consolidation_lease_until IS NULL))),
    CONSTRAINT topic_embeddings_check2 CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_embeddings_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_embeddings_topic_version_check CHECK ((topic_version > 0))
);

ALTER TABLE ONLY public.topic_embeddings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_attempts (
    batch_id uuid NOT NULL,
    assessment_id uuid NOT NULL,
    attempt integer NOT NULL,
    window_id uuid NOT NULL,
    reserved_input bigint NOT NULL,
    reserved_output bigint NOT NULL,
    reported_input bigint,
    reported_output bigint,
    reported_total bigint,
    admitted_at timestamp with time zone NOT NULL,
    reconciled_at timestamp with time zone,
    estimated_input_tokens bigint,
    max_output_tokens bigint,
    participants text[],
    call_kind text,
    canceled_before_dispatch boolean DEFAULT false NOT NULL,
    request_identity jsonb,
    CONSTRAINT topic_maintenance_attempts_attempt_check CHECK (((attempt >= 1) AND (attempt <= 3))),
    CONSTRAINT topic_maintenance_attempts_estimated_input_tokens_check CHECK ((estimated_input_tokens > 0)),
    CONSTRAINT topic_maintenance_attempts_max_output_tokens_check CHECK ((max_output_tokens > 0)),
    CONSTRAINT topic_maintenance_attempts_reported_input_check CHECK ((reported_input >= 0)),
    CONSTRAINT topic_maintenance_attempts_reported_output_check CHECK ((reported_output >= 0)),
    CONSTRAINT topic_maintenance_attempts_reported_total_check CHECK ((reported_total >= 0)),
    CONSTRAINT topic_maintenance_attempts_reserved_input_check CHECK ((reserved_input >= 0)),
    CONSTRAINT topic_maintenance_attempts_reserved_output_check CHECK ((reserved_output >= 0))
);

ALTER TABLE ONLY public.topic_maintenance_attempts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_batches (
    batch_id uuid NOT NULL,
    run_id uuid NOT NULL,
    window_id uuid NOT NULL,
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    lease_token uuid NOT NULL,
    lease_until timestamp with time zone NOT NULL,
    sources jsonb NOT NULL,
    revisions jsonb NOT NULL,
    status text DEFAULT 'running'::text NOT NULL,
    failure_code text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    completed_at timestamp with time zone,
    community_topic_id uuid,
    batch_kind text DEFAULT 'assignment'::text NOT NULL,
    limit_failure jsonb,
    equivalence_fingerprints jsonb,
    assignment_inputs jsonb,
    vector_exchanges jsonb DEFAULT '[]'::jsonb NOT NULL,
    logical_count integer,
    skipped_count integer,
    held_count integer,
    failed_count integer,
    vector_calls integer DEFAULT 0 NOT NULL,
    vector_reports integer DEFAULT 0 NOT NULL,
    vector_input bigint DEFAULT 0 NOT NULL,
    CONSTRAINT topic_maintenance_batches_batch_kind_check CHECK ((batch_kind = ANY (ARRAY['assignment'::text, 'equivalence'::text, 'topic_embedding'::text, 'consolidation'::text, 'community'::text]))),
    CONSTRAINT topic_maintenance_batches_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_maintenance_batches_revisions_check CHECK ((jsonb_typeof(revisions) = 'object'::text)),
    CONSTRAINT topic_maintenance_batches_sources_check CHECK (((jsonb_typeof(sources) = 'array'::text) AND (jsonb_array_length(sources) <= 20))),
    CONSTRAINT topic_maintenance_batches_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_maintenance_batches_status_check CHECK ((status = ANY (ARRAY['running'::text, 'completed'::text, 'lost'::text])))
);

ALTER TABLE ONLY public.topic_maintenance_batches FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_community_work (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    topic_id uuid NOT NULL,
    topic_version bigint NOT NULL,
    work_id uuid DEFAULT gen_random_uuid() NOT NULL,
    ready_at timestamp with time zone,
    parent_topic_id uuid,
    parent_topic_version bigint,
    lease_batch_id uuid,
    lease_until timestamp with time zone,
    CONSTRAINT topic_maintenance_community_work_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_maintenance_community_work_check1 CHECK (((parent_topic_id IS NULL) = (parent_topic_version IS NULL))),
    CONSTRAINT topic_maintenance_community_work_check2 CHECK ((topic_id <> parent_topic_id)),
    CONSTRAINT topic_maintenance_community_work_check3 CHECK (((lease_batch_id IS NULL) = (lease_until IS NULL))),
    CONSTRAINT topic_maintenance_community_work_parent_topic_version_check CHECK ((parent_topic_version > 0)),
    CONSTRAINT topic_maintenance_community_work_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_maintenance_community_work_topic_version_check CHECK ((topic_version > 0))
);

ALTER TABLE ONLY public.topic_maintenance_community_work FORCE ROW LEVEL SECURITY;

CREATE SEQUENCE public.topic_maintenance_marker_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

CREATE TABLE public.topic_maintenance_markers (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    anchor_kind text NOT NULL,
    anchor_id text NOT NULL,
    target_kind text NOT NULL,
    target_id text NOT NULL,
    marker_sequence bigint DEFAULT nextval('public.topic_maintenance_marker_seq'::regclass) NOT NULL,
    cursor text DEFAULT ''::text NOT NULL,
    first_pending_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT topic_maintenance_markers_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_maintenance_markers_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.topic_maintenance_markers FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_runs (
    run_id uuid NOT NULL,
    window_id uuid,
    operation_key text NOT NULL,
    request_hash text NOT NULL,
    command jsonb NOT NULL,
    kind text NOT NULL,
    status text NOT NULL,
    max_batches integer NOT NULL,
    completed_batches integer DEFAULT 0 NOT NULL,
    failure_code text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    CONSTRAINT topic_maintenance_runs_completed_batches_check CHECK ((completed_batches >= 0)),
    CONSTRAINT topic_maintenance_runs_kind_check CHECK ((kind = ANY (ARRAY['scheduled'::text, 'run'::text, 'retry'::text, 'reassess'::text, 'pause'::text, 'resume'::text, 'allowance'::text]))),
    CONSTRAINT topic_maintenance_runs_max_batches_check CHECK (((max_batches >= 0) AND (max_batches <= 100))),
    CONSTRAINT topic_maintenance_runs_operation_key_check CHECK (((length(operation_key) >= 1) AND (length(operation_key) <= 128))),
    CONSTRAINT topic_maintenance_runs_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'running'::text, 'completed'::text, 'incomplete'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.topic_maintenance_runs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_sources (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    source_kind text NOT NULL,
    source_id text NOT NULL,
    source_version bigint NOT NULL,
    fingerprint text DEFAULT ''::text NOT NULL,
    meaning_key text DEFAULT ''::text NOT NULL,
    search_tsv tsvector DEFAULT ''::tsvector NOT NULL,
    vocabulary_words text[] DEFAULT '{}'::text[] NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    eligible boolean DEFAULT false NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    assessment_id uuid,
    last_run_id uuid,
    pending_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_assignment_input_hash text DEFAULT ''::text,
    equivalence_status text DEFAULT 'pending'::text NOT NULL,
    equivalence_fingerprint text DEFAULT ''::text NOT NULL,
    equivalence_last_run_id uuid,
    force_reassessment boolean DEFAULT false NOT NULL,
    assignment_support jsonb,
    failure_dependencies jsonb,
    equivalence_reason text,
    assignment_batch_id uuid,
    equivalence_batch_id uuid,
    CONSTRAINT topic_maintenance_sources_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_maintenance_sources_equivalence_status_check CHECK ((equivalence_status = ANY (ARRAY['uninitialized'::text, 'pending'::text, 'completed'::text, 'failed'::text, 'unavailable'::text]))),
    CONSTRAINT topic_maintenance_sources_revision_check CHECK ((revision > 0)),
    CONSTRAINT topic_maintenance_sources_source_id_check CHECK (((length(source_id) >= 1) AND (length(source_id) <= 128))),
    CONSTRAINT topic_maintenance_sources_source_kind_check CHECK ((source_kind = 'evidence'::text)),
    CONSTRAINT topic_maintenance_sources_source_version_check CHECK ((source_version > 0)),
    CONSTRAINT topic_maintenance_sources_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_maintenance_sources_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'organized'::text, 'uncategorized'::text, 'ambiguous'::text, 'failed'::text, 'unavailable'::text])))
);

ALTER TABLE ONLY public.topic_maintenance_sources FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_state (
    singleton boolean DEFAULT true NOT NULL,
    paused boolean DEFAULT false NOT NULL,
    turn_sequence bigint DEFAULT 0 NOT NULL,
    last_successful_progress timestamp with time zone,
    placement_checkpoint uuid,
    CONSTRAINT topic_maintenance_state_singleton_check CHECK (singleton)
);

ALTER TABLE ONLY public.topic_maintenance_state FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_teams (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    discovery_kind integer DEFAULT 0 NOT NULL,
    discovery_cursor text DEFAULT ''::text NOT NULL,
    last_turn bigint DEFAULT 0 NOT NULL,
    lease_token uuid,
    lease_until timestamp with time zone,
    next_discovery_at timestamp with time zone DEFAULT now() NOT NULL,
    next_stage smallint DEFAULT 0 NOT NULL,
    last_successful_progress timestamp with time zone,
    CONSTRAINT topic_maintenance_teams_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT topic_maintenance_teams_discovery_kind_check CHECK (((discovery_kind >= 0) AND (discovery_kind <= 1))),
    CONSTRAINT topic_maintenance_teams_next_stage_check CHECK (((next_stage >= 0) AND (next_stage <= 4))),
    CONSTRAINT topic_maintenance_teams_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.topic_maintenance_teams FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_windows (
    window_id uuid NOT NULL,
    starts_at timestamp with time zone NOT NULL,
    ends_at timestamp with time zone NOT NULL,
    policy jsonb NOT NULL,
    charged_input bigint DEFAULT 0 NOT NULL,
    charged_output bigint DEFAULT 0 NOT NULL,
    reported_input bigint DEFAULT 0 NOT NULL,
    reported_output bigint DEFAULT 0 NOT NULL,
    reserved_input bigint DEFAULT 0 NOT NULL,
    reserved_output bigint DEFAULT 0 NOT NULL,
    overrun boolean DEFAULT false NOT NULL,
    additional_input bigint DEFAULT 0 NOT NULL,
    additional_output bigint DEFAULT 0 NOT NULL,
    CONSTRAINT topic_maintenance_windows_additional_input_check CHECK (((additional_input >= 0) AND (additional_input <= 1000000000))),
    CONSTRAINT topic_maintenance_windows_additional_output_check CHECK (((additional_output >= 0) AND (additional_output <= 1000000000))),
    CONSTRAINT topic_maintenance_windows_charged_input_check CHECK ((charged_input >= 0)),
    CONSTRAINT topic_maintenance_windows_charged_output_check CHECK ((charged_output >= 0)),
    CONSTRAINT topic_maintenance_windows_check CHECK ((ends_at > starts_at)),
    CONSTRAINT topic_maintenance_windows_policy_check CHECK ((jsonb_typeof(policy) = 'object'::text)),
    CONSTRAINT topic_maintenance_windows_reported_input_check CHECK ((reported_input >= 0)),
    CONSTRAINT topic_maintenance_windows_reported_output_check CHECK ((reported_output >= 0)),
    CONSTRAINT topic_maintenance_windows_reserved_input_check CHECK ((reserved_input >= 0)),
    CONSTRAINT topic_maintenance_windows_reserved_output_check CHECK ((reserved_output >= 0))
);

ALTER TABLE ONLY public.topic_maintenance_windows FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_maintenance_work (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    stage text NOT NULL,
    topic_id uuid NOT NULL,
    topic_version bigint NOT NULL,
    conflict_parent uuid,
    conflict_version bigint,
    conflict_path uuid[],
    parent_identity text,
    peer_id uuid,
    peer_version bigint,
    contract_id uuid,
    state text NOT NULL,
    historical boolean DEFAULT false NOT NULL,
    previous jsonb,
    attempts smallint,
    reason text,
    dispatch text DEFAULT 'unknown'::text NOT NULL,
    next_at timestamp with time zone,
    dependencies uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    run_id uuid,
    batch_id uuid,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT topic_maintenance_work_attempts_check CHECK (((attempts >= 0) AND (attempts <= 3))),
    CONSTRAINT topic_maintenance_work_check CHECK ((((stage = 'consolidation'::text) = (peer_id IS NOT NULL)) AND ((peer_id IS NULL) = (peer_version IS NULL)))),
    CONSTRAINT topic_maintenance_work_check1 CHECK (((peer_id > topic_id) AND (peer_version > 0))),
    CONSTRAINT topic_maintenance_work_check2 CHECK (((stage = 'community'::text) = (contract_id IS NULL))),
    CONSTRAINT topic_maintenance_work_dispatch_check CHECK ((dispatch = ANY (ARRAY['unknown'::text, 'uncertain'::text, 'attempted'::text, 'none'::text]))),
    CONSTRAINT topic_maintenance_work_reason_check CHECK (((length(reason) >= 1) AND (length(reason) <= 96))),
    CONSTRAINT topic_maintenance_work_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_maintenance_work_stage_check CHECK ((stage = ANY (ARRAY['topic_embedding'::text, 'consolidation'::text, 'community'::text]))),
    CONSTRAINT topic_maintenance_work_state_check CHECK ((state = ANY (ARRAY['active'::text, 'failed'::text, 'waiting'::text]))),
    CONSTRAINT topic_maintenance_work_topic_version_check CHECK ((topic_version > 0))
);

ALTER TABLE ONLY public.topic_maintenance_work FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_memberships (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    retired boolean NOT NULL,
    evidence_id uuid NOT NULL,
    topic_id uuid NOT NULL,
    topic_version bigint NOT NULL,
    source_fingerprint text NOT NULL,
    CONSTRAINT topic_memberships_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT topic_memberships_topic_version_check CHECK ((topic_version >= 0)),
    CONSTRAINT topic_memberships_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.topic_memberships FORCE ROW LEVEL SECURITY;

CREATE SEQUENCE public.topic_publication_revision
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

CREATE TABLE public.topic_publications (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    publication_id uuid NOT NULL,
    revision bigint NOT NULL,
    operation_key text NOT NULL,
    request_hash text NOT NULL,
    origin text NOT NULL,
    actor_id uuid,
    reason text NOT NULL,
    rollback_of uuid,
    result jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT topic_publications_check CHECK (((origin = ANY (ARRAY['manager'::text, 'rollback'::text])) = (actor_id IS NOT NULL))),
    CONSTRAINT topic_publications_operation_key_check CHECK (((length(operation_key) >= 1) AND (length(operation_key) <= 128))),
    CONSTRAINT topic_publications_origin_check CHECK ((origin = ANY (ARRAY['automatic'::text, 'manager'::text, 'seed'::text, 'rollback'::text]))),
    CONSTRAINT topic_publications_reason_check CHECK (((length(reason) >= 1) AND (length(reason) <= 512))),
    CONSTRAINT topic_publications_request_hash_check CHECK ((request_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT topic_publications_result_check CHECK ((jsonb_typeof(result) = 'object'::text)),
    CONSTRAINT topic_publications_revision_check CHECK ((revision > 0))
);

ALTER TABLE ONLY public.topic_publications FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_record_heads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    kind text NOT NULL,
    retired boolean NOT NULL,
    names text[] DEFAULT ARRAY[]::text[] NOT NULL,
    evidence_id uuid,
    topic_id uuid,
    CONSTRAINT topic_membership_pair_required CHECK ((((kind = 'assignment'::text) = (evidence_id IS NOT NULL)) AND ((kind = 'assignment'::text) = (topic_id IS NOT NULL)))),
    CONSTRAINT topic_record_heads_kind_check CHECK ((kind = ANY (ARRAY['topic'::text, 'assignment'::text, 'evidence_group'::text, 'override'::text]))),
    CONSTRAINT topic_record_heads_names_check CHECK ((cardinality(names) <= 22)),
    CONSTRAINT topic_record_heads_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.topic_record_heads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_record_revisions (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    kind text NOT NULL,
    publication_id uuid NOT NULL,
    retired boolean NOT NULL,
    fingerprint text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT topic_record_revisions_fingerprint_check CHECK ((fingerprint ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT topic_record_revisions_kind_check CHECK ((kind = ANY (ARRAY['topic'::text, 'assignment'::text, 'evidence_group'::text, 'override'::text]))),
    CONSTRAINT topic_record_revisions_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.topic_record_revisions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_revision_dependencies (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    record_version bigint NOT NULL,
    dependency_id uuid NOT NULL,
    dependency_version bigint NOT NULL,
    CONSTRAINT topic_revision_dependencies_check CHECK ((record_id <> dependency_id))
);

ALTER TABLE ONLY public.topic_revision_dependencies FORCE ROW LEVEL SECURITY;

CREATE VIEW public.topic_revision_records WITH (security_invoker='true') AS
 SELECT revision.team_id,
    revision.shared_space_id,
    revision.space_generation,
    revision.record_id,
    revision.version,
    revision.kind,
    revision.publication_id,
    revision.retired,
    payload.body,
    revision.fingerprint,
    revision.created_at
   FROM (public.topic_record_revisions revision
     JOIN public.topic_all_revision_payloads payload USING (team_id, shared_space_id, space_generation, record_id, version, kind));

CREATE TABLE public.topic_source_dependencies (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    record_version bigint NOT NULL,
    source_kind text NOT NULL,
    source_id text NOT NULL,
    source_version bigint NOT NULL,
    fingerprint text NOT NULL,
    CONSTRAINT topic_source_dependencies_fingerprint_check CHECK ((fingerprint ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT topic_source_dependencies_source_id_check CHECK (((length(source_id) >= 1) AND (length(source_id) <= 128))),
    CONSTRAINT topic_source_dependencies_source_kind_check CHECK ((source_kind = 'evidence'::text)),
    CONSTRAINT topic_source_dependencies_source_version_check CHECK ((source_version > 0))
);

ALTER TABLE ONLY public.topic_source_dependencies FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topics (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    topic_id uuid NOT NULL,
    definition_version bigint NOT NULL,
    version bigint NOT NULL,
    retired boolean NOT NULL,
    topic_key text NOT NULL,
    label text NOT NULL,
    description text NOT NULL,
    aliases text[] NOT NULL,
    parent_topic_id uuid,
    placement text NOT NULL,
    search_tsv tsvector,
    manager_authored boolean DEFAULT false NOT NULL,
    material_definition_version bigint DEFAULT 1 NOT NULL,
    CONSTRAINT topics_check CHECK ((version >= definition_version)),
    CONSTRAINT topics_check1 CHECK ((topic_id <> parent_topic_id)),
    CONSTRAINT topics_definition_version_check CHECK ((definition_version > 0)),
    CONSTRAINT topics_material_definition_version_check CHECK ((material_definition_version > 0)),
    CONSTRAINT topics_placement_check CHECK ((placement = ANY (ARRAY['declared'::text, 'placed'::text, 'standalone'::text]))),
    CONSTRAINT topics_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.topics FORCE ROW LEVEL SECURITY;

CREATE TABLE public.usage_credential_buckets (
    bucket_start timestamp with time zone NOT NULL,
    team_id uuid NOT NULL,
    credential_id uuid NOT NULL,
    route text NOT NULL,
    method character varying(16) NOT NULL,
    status_class smallint NOT NULL,
    request_count bigint DEFAULT 0 NOT NULL,
    error_count bigint DEFAULT 0 NOT NULL,
    mcp_tool_calls bigint DEFAULT 0 NOT NULL,
    mcp_tool_failures bigint DEFAULT 0 NOT NULL,
    total_latency_ms bigint DEFAULT 0 NOT NULL,
    max_latency_ms bigint DEFAULT 0 NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT usage_credential_buckets_error_count_check CHECK ((error_count >= 0)),
    CONSTRAINT usage_credential_buckets_max_latency_ms_check CHECK ((max_latency_ms >= 0)),
    CONSTRAINT usage_credential_buckets_mcp_tool_calls_check CHECK ((mcp_tool_calls >= 0)),
    CONSTRAINT usage_credential_buckets_mcp_tool_failures_check CHECK ((mcp_tool_failures >= 0)),
    CONSTRAINT usage_credential_buckets_request_count_check CHECK ((request_count >= 0)),
    CONSTRAINT usage_credential_buckets_status_class_check CHECK (((status_class >= 1) AND (status_class <= 5))),
    CONSTRAINT usage_credential_buckets_total_latency_ms_check CHECK ((total_latency_ms >= 0))
);

ALTER TABLE ONLY public.usage_credential_buckets FORCE ROW LEVEL SECURITY;

CREATE TABLE public.usage_metric_buckets (
    bucket_start timestamp with time zone NOT NULL,
    team_id uuid NOT NULL,
    key_id uuid NOT NULL,
    route text NOT NULL,
    method character varying(16) NOT NULL,
    status_class smallint NOT NULL,
    request_count bigint DEFAULT 0 NOT NULL,
    error_count bigint DEFAULT 0 NOT NULL,
    total_latency_ms bigint DEFAULT 0 NOT NULL,
    max_latency_ms bigint DEFAULT 0 NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    mcp_tool_calls bigint DEFAULT 0 NOT NULL,
    mcp_tool_failures bigint DEFAULT 0 NOT NULL,
    CONSTRAINT usage_metric_buckets_error_count_check CHECK ((error_count >= 0)),
    CONSTRAINT usage_metric_buckets_max_latency_ms_check CHECK ((max_latency_ms >= 0)),
    CONSTRAINT usage_metric_buckets_mcp_tool_calls_check CHECK ((mcp_tool_calls >= 0)),
    CONSTRAINT usage_metric_buckets_mcp_tool_failures_check CHECK ((mcp_tool_failures >= 0)),
    CONSTRAINT usage_metric_buckets_request_count_check CHECK ((request_count >= 0)),
    CONSTRAINT usage_metric_buckets_status_class_check CHECK (((status_class >= 1) AND (status_class <= 5))),
    CONSTRAINT usage_metric_buckets_total_latency_ms_check CHECK ((total_latency_ms >= 0))
);

ALTER TABLE ONLY public.usage_metric_buckets FORCE ROW LEVEL SECURITY;

CREATE TABLE public.usage_metric_flushes (
    flush_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.usage_metric_flushes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.user_portal_sessions (
    session_hash text NOT NULL,
    key_id uuid NOT NULL,
    csrf_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.user_portal_sessions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_compatibility_markers (
    marker_id uuid DEFAULT gen_random_uuid() NOT NULL,
    marker_kind text NOT NULL,
    version text NOT NULL,
    status text NOT NULL,
    run_id uuid,
    corpus_hash text DEFAULT ''::text NOT NULL,
    gate_report_hash text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_compatibility_markers_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT v2_compatibility_markers_status_check CHECK ((status = ANY (ARRAY['compatible'::text, 'incompatible'::text, 'corrupt'::text])))
);

ALTER TABLE ONLY public.v2_compatibility_markers FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_checkpoints (
    run_id uuid NOT NULL,
    checkpoint_key text NOT NULL,
    checkpoint_value jsonb DEFAULT '{}'::jsonb NOT NULL,
    lease_owner text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_checkpoints_json_check CHECK ((jsonb_typeof(checkpoint_value) = 'object'::text))
);

ALTER TABLE ONLY public.v2_migration_checkpoints FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_corpus_items (
    item_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    team_id uuid NOT NULL,
    owner_profile_id uuid,
    source_kind text DEFAULT 'neo4j'::text NOT NULL,
    source_id text NOT NULL,
    source_hash text DEFAULT ''::text NOT NULL,
    item_kind text NOT NULL,
    outcome text DEFAULT 'pending'::text NOT NULL,
    ingest_id uuid,
    placement_item_id uuid,
    exclusion_reason text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_corpus_items_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT v2_migration_corpus_items_outcome_check CHECK ((outcome = ANY (ARRAY['pending'::text, 'accepted'::text, 'needs_review'::text, 'rejected'::text, 'quarantined'::text, 'failed'::text, 'excluded'::text])))
);

ALTER TABLE ONLY public.v2_migration_corpus_items FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_errors (
    error_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    source_kind text DEFAULT ''::text NOT NULL,
    source_id text DEFAULT ''::text NOT NULL,
    phase text NOT NULL,
    error_code text NOT NULL,
    message text NOT NULL,
    retryable boolean DEFAULT true NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_errors_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.v2_migration_errors FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_exclusions (
    exclusion_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    source_kind text DEFAULT 'neo4j'::text NOT NULL,
    source_id text NOT NULL,
    reason text NOT NULL,
    blocks_cutover boolean DEFAULT true NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_exclusions_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.v2_migration_exclusions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_gate_results (
    gate_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    gate_name text NOT NULL,
    outcome text NOT NULL,
    evidence_ref text DEFAULT ''::text NOT NULL,
    evidence_hash text DEFAULT ''::text NOT NULL,
    message text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_gate_results_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT v2_migration_gate_results_outcome_check CHECK ((outcome = ANY (ARRAY['pass'::text, 'fail'::text, 'warning'::text])))
);

ALTER TABLE ONLY public.v2_migration_gate_results FORCE ROW LEVEL SECURITY;
