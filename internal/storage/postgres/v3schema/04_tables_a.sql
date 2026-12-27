CREATE TABLE public.actor_identities (
    id uuid NOT NULL,
    kind text NOT NULL,
    team_id uuid,
    provider text DEFAULT ''::text NOT NULL,
    subject text DEFAULT ''::text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT actor_identities_display_name_check CHECK ((char_length(display_name) <= 512)),
    CONSTRAINT actor_identities_kind_check CHECK ((kind = ANY (ARRAY['human'::text, 'api_client'::text, 'system'::text]))),
    CONSTRAINT actor_identities_provider_check CHECK ((char_length(provider) <= 128)),
    CONSTRAINT actor_identities_subject_check CHECK ((char_length(subject) <= 512))
);

ALTER TABLE ONLY public.actor_identities FORCE ROW LEVEL SECURITY;

CREATE TABLE public.app_config (
    key text NOT NULL,
    value text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT app_config_retired_public_base_keys CHECK ((key <> ALL (ARRAY['SSO_PUBLIC_BASE_URL'::text, 'MCP_PUBLIC_BASE_URL'::text])))
);

ALTER TABLE ONLY public.app_config FORCE ROW LEVEL SECURITY;

CREATE TABLE public.audit_log (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    team_id uuid,
    "timestamp" timestamp with time zone DEFAULT now() NOT NULL,
    operation character varying(64) NOT NULL,
    entity_type character varying(64) NOT NULL,
    entity_id text NOT NULL,
    before_payload jsonb,
    after_payload jsonb,
    actor_profile_id uuid,
    actor_role character varying(20),
    client_ip inet,
    correlation_id text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    memory_space_id uuid,
    insertion_xid xid8 DEFAULT pg_current_xact_id() NOT NULL
);

ALTER TABLE ONLY public.audit_log FORCE ROW LEVEL SECURITY;

CREATE TABLE public.community_placement_outcomes (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    outcome_id uuid DEFAULT gen_random_uuid() NOT NULL,
    operation_id uuid,
    topic_id uuid NOT NULL,
    topic_version bigint NOT NULL,
    input_hash text NOT NULL,
    method text NOT NULL,
    status text NOT NULL,
    parent_topic_id uuid,
    parent_topic_version bigint,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT community_placement_outcomes_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT community_placement_outcomes_check1 CHECK ((((status = 'placed'::text) = (parent_topic_id IS NOT NULL)) AND ((parent_topic_id IS NULL) = (parent_topic_version IS NULL)))),
    CONSTRAINT community_placement_outcomes_check2 CHECK ((topic_id <> parent_topic_id)),
    CONSTRAINT community_placement_outcomes_input_hash_check CHECK ((length(input_hash) > 0)),
    CONSTRAINT community_placement_outcomes_method_check CHECK (((length(method) >= 1) AND (length(method) <= 128))),
    CONSTRAINT community_placement_outcomes_parent_topic_version_check CHECK ((parent_topic_version > 0)),
    CONSTRAINT community_placement_outcomes_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT community_placement_outcomes_status_check CHECK ((status = ANY (ARRAY['placed'::text, 'standalone'::text, 'ambiguous'::text, 'failed'::text]))),
    CONSTRAINT community_placement_outcomes_topic_version_check CHECK ((topic_version > 0))
);

ALTER TABLE ONLY public.community_placement_outcomes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.control_token_sessions (
    session_hash text NOT NULL,
    csrf_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT control_token_sessions_csrf_hash_check CHECK ((length(csrf_hash) = 64)),
    CONSTRAINT control_token_sessions_session_hash_check CHECK ((length(session_hash) = 64))
);

ALTER TABLE ONLY public.control_token_sessions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.credentials (
    id uuid NOT NULL,
    actor_identity_id uuid NOT NULL,
    owner_identity_id uuid,
    team_id uuid NOT NULL,
    kind text DEFAULT 'api_key'::text NOT NULL,
    key_hash text,
    key_prefix character varying(24),
    key_suffix character varying(6),
    name character varying(100) DEFAULT ''::character varying NOT NULL,
    scopes text[] DEFAULT ARRAY[]::text[] NOT NULL,
    rate_limit integer DEFAULT 0 NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    expires_at timestamp with time zone,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    CONSTRAINT credentials_check CHECK (((kind <> 'api_key'::text) OR ((key_hash IS NOT NULL) AND (key_prefix IS NOT NULL)))),
    CONSTRAINT credentials_kind_check CHECK ((kind = ANY (ARRAY['api_key'::text, 'oauth'::text, 'session'::text, 'system'::text]))),
    CONSTRAINT credentials_name_check CHECK ((char_length((name)::text) <= 100)),
    CONSTRAINT credentials_rate_limit_check CHECK ((rate_limit >= 0)),
    CONSTRAINT credentials_scopes_check CHECK (((cardinality(scopes) IS NULL) OR (cardinality(scopes) <= 128))),
    CONSTRAINT credentials_status_check CHECK ((status = ANY (ARRAY['active'::text, 'revoked'::text, 'expired'::text, 'disabled'::text])))
);

ALTER TABLE ONLY public.credentials FORCE ROW LEVEL SECURITY;

CREATE TABLE public.data_migration_checkpoints (
    migration_version bigint NOT NULL,
    phase text NOT NULL,
    work_unit text NOT NULL,
    cursor jsonb DEFAULT '[]'::jsonb NOT NULL,
    row_count bigint DEFAULT 0 NOT NULL,
    batch_count bigint DEFAULT 0 NOT NULL,
    fingerprint text DEFAULT ''::text NOT NULL,
    complete boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT data_migration_checkpoints_batch_count_check CHECK ((batch_count >= 0)),
    CONSTRAINT data_migration_checkpoints_phase_check CHECK ((phase = ANY (ARRAY['snapshot'::text, 'copy'::text, 'verify'::text]))),
    CONSTRAINT data_migration_checkpoints_row_count_check CHECK ((row_count >= 0))
);

ALTER TABLE ONLY public.data_migration_checkpoints FORCE ROW LEVEL SECURITY;

CREATE TABLE public.data_migration_runs (
    migration_version bigint NOT NULL,
    executor_version text NOT NULL,
    inventory_fingerprint text NOT NULL,
    schema_fingerprint text NOT NULL,
    source_fingerprint text,
    phase text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT data_migration_runs_phase_check CHECK ((phase = ANY (ARRAY['snapshot'::text, 'copy'::text, 'ready'::text, 'complete'::text])))
);

ALTER TABLE ONLY public.data_migration_runs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.embedding_contracts (
    embedding_contract_id uuid DEFAULT gen_random_uuid() NOT NULL,
    contract_key text NOT NULL,
    version integer NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    dimensions integer NOT NULL,
    distance_metric text DEFAULT 'cosine'::text NOT NULL,
    vector_normalization text DEFAULT 'provider'::text NOT NULL,
    document_format_version integer DEFAULT 1 NOT NULL,
    query_format_version integer DEFAULT 1 NOT NULL,
    lifecycle_state text DEFAULT 'active'::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT embedding_contracts_dimensions_check CHECK (((dimensions >= 1) AND (dimensions <= 16000))),
    CONSTRAINT embedding_contracts_distance_check CHECK ((distance_metric = 'cosine'::text)),
    CONSTRAINT embedding_contracts_format_check CHECK (((document_format_version >= 1) AND (query_format_version >= 1))),
    CONSTRAINT embedding_contracts_key_nonempty CHECK ((btrim(contract_key) <> ''::text)),
    CONSTRAINT embedding_contracts_lifecycle_check CHECK ((lifecycle_state = ANY (ARRAY['active'::text, 'deprecated'::text, 'retired'::text]))),
    CONSTRAINT embedding_contracts_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT embedding_contracts_model_nonempty CHECK ((btrim(model) <> ''::text)),
    CONSTRAINT embedding_contracts_normalization_check CHECK ((vector_normalization = ANY (ARRAY['provider'::text, 'unit'::text, 'none'::text]))),
    CONSTRAINT embedding_contracts_provider_nonempty CHECK ((btrim(provider) <> ''::text)),
    CONSTRAINT embedding_contracts_version_check CHECK ((version >= 1))
);

CREATE TABLE public.evidence_conflict_cases (
    team_id uuid NOT NULL,
    conflict_id uuid DEFAULT gen_random_uuid() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    case_key text NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    preferred_position_id uuid,
    resolved_at timestamp with time zone,
    resolution_reason text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT evidence_conflict_cases_key_nonempty CHECK ((btrim(case_key) <> ''::text)),
    CONSTRAINT evidence_conflict_cases_reason_length_check CHECK ((length(resolution_reason) <= 512)),
    CONSTRAINT evidence_conflict_cases_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT evidence_conflict_cases_status_check CHECK ((status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text]))),
    CONSTRAINT evidence_conflict_cases_version_check CHECK ((version >= 1))
);

ALTER TABLE ONLY public.evidence_conflict_cases FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_conflict_events (
    team_id uuid NOT NULL,
    conflict_event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    conflict_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    ordinal bigint NOT NULL,
    action text NOT NULL,
    status_after text NOT NULL,
    case_version integer NOT NULL,
    actor_kind text NOT NULL,
    actor_id text DEFAULT ''::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    preferred_position_id uuid,
    citation_snapshot jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT evidence_conflict_events_action_check CHECK ((action = ANY (ARRAY['opened'::text, 'recited'::text, 'resolved'::text, 'dismissed'::text]))),
    CONSTRAINT evidence_conflict_events_actor_kind_check CHECK ((actor_kind = ANY (ARRAY['profile'::text, 'control'::text, 'system'::text]))),
    CONSTRAINT evidence_conflict_events_reason_length_check CHECK ((length(reason) <= 512)),
    CONSTRAINT evidence_conflict_events_snapshot_check CHECK ((jsonb_typeof(citation_snapshot) = 'array'::text)),
    CONSTRAINT evidence_conflict_events_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT evidence_conflict_events_status_check CHECK ((status_after = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text]))),
    CONSTRAINT evidence_conflict_events_version_check CHECK ((case_version >= 1))
);

ALTER TABLE ONLY public.evidence_conflict_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_conflict_positions (
    team_id uuid NOT NULL,
    conflict_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    position_id uuid DEFAULT gen_random_uuid() NOT NULL,
    position_key text NOT NULL,
    canonical_evidence_id uuid NOT NULL,
    canonical_owner_profile_id uuid NOT NULL,
    occurrence_id uuid NOT NULL,
    occurrence_owner_profile_id uuid CONSTRAINT evidence_conflict_positions_occurrence_owner_profile_i_not_null NOT NULL,
    quote text NOT NULL,
    span_start integer NOT NULL,
    span_end integer NOT NULL,
    authority text NOT NULL,
    submitted boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT evidence_conflict_positions_authority_check CHECK ((authority = ANY (ARRAY['authoritative'::text, 'primary'::text, 'secondary'::text, 'inferred'::text, 'unknown'::text]))),
    CONSTRAINT evidence_conflict_positions_key_nonempty CHECK ((btrim(position_key) <> ''::text)),
    CONSTRAINT evidence_conflict_positions_quote_nonempty CHECK ((quote <> ''::text)),
    CONSTRAINT evidence_conflict_positions_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT evidence_conflict_positions_span_check CHECK (((span_start >= 0) AND (span_end > span_start) AND ((span_end - span_start) <= 4000)))
);

ALTER TABLE ONLY public.evidence_conflict_positions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_equivalence_draft_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    owner_profile_id uuid NOT NULL,
    draft_id uuid NOT NULL,
    version bigint NOT NULL,
    container text NOT NULL,
    ordinal integer NOT NULL,
    format_version smallint DEFAULT 1 NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT evidence_equivalence_draft_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 2097152))),
    CONSTRAINT evidence_equivalence_draft_payloads_container_check CHECK ((container = ANY (ARRAY['edit'::text, 'change'::text]))),
    CONSTRAINT evidence_equivalence_draft_payloads_format_version_check CHECK ((format_version = 1)),
    CONSTRAINT evidence_equivalence_draft_payloads_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 63)))
);

ALTER TABLE ONLY public.evidence_equivalence_draft_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_equivalence_outcomes (
    team_id uuid CONSTRAINT historical_organization_assessments_team_id_not_null NOT NULL,
    shared_space_id uuid CONSTRAINT historical_organization_assessments_shared_space_id_not_null NOT NULL,
    space_generation bigint CONSTRAINT historical_organization_assessments_space_generation_not_null NOT NULL,
    operation_key text CONSTRAINT historical_organization_assessments_operation_key_not_null NOT NULL,
    assessment_id uuid CONSTRAINT historical_organization_assessments_assessment_id_not_null NOT NULL,
    input_hash text CONSTRAINT historical_organization_assessments_input_hash_not_null NOT NULL,
    batch_hash text CONSTRAINT historical_organization_assessments_batch_hash_not_null NOT NULL,
    body jsonb CONSTRAINT historical_organization_assessments_body_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT historical_organization_assessments_created_at_not_null NOT NULL,
    CONSTRAINT evidence_equivalence_outcomes_operation_key_check CHECK ((operation_key ~~ 'equivalence:%'::text)),
    CONSTRAINT historical_organization_assessments_batch_hash_check CHECK ((batch_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT historical_organization_assessments_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 1048576))),
    CONSTRAINT historical_organization_assessments_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT historical_organization_assessments_input_hash_check CHECK ((input_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT historical_organization_assessments_operation_key_check CHECK (((length(operation_key) >= 1) AND (length(operation_key) <= 128))),
    CONSTRAINT historical_organization_assessments_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.evidence_equivalence_outcomes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_equivalence_revision_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint CONSTRAINT topic_equivalence_revision_payload_space_generation_not_null NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    format_version smallint DEFAULT 1 NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT evidence_equivalence_revision_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND ((body ->> 'kind'::text) = 'evidence_group'::text) AND (octet_length((body)::text) <= 65536))),
    CONSTRAINT evidence_equivalence_revision_payloads_format_version_check CHECK ((format_version = 1))
);

ALTER TABLE ONLY public.evidence_equivalence_revision_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_equivalences (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    retired boolean NOT NULL,
    members uuid[] NOT NULL,
    CONSTRAINT evidence_equivalences_members_check CHECK ((cardinality(members) >= 2)),
    CONSTRAINT evidence_equivalences_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT evidence_equivalences_version_check CHECK ((version > 0))
);

ALTER TABLE ONLY public.evidence_equivalences FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_exact_aliases (
    team_id uuid NOT NULL,
    alias_fragment_id uuid NOT NULL,
    alias_owner_profile_id uuid NOT NULL,
    canonical_fragment_id uuid NOT NULL,
    canonical_owner_profile_id uuid NOT NULL,
    space_id uuid,
    space_generation bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT evidence_exact_aliases_distinct_check CHECK ((alias_fragment_id <> canonical_fragment_id)),
    CONSTRAINT evidence_exact_aliases_space_pair_check CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND (space_generation > 0))))
);

ALTER TABLE ONLY public.evidence_exact_aliases FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_fragments (
    team_id uuid NOT NULL,
    fragment_id uuid DEFAULT gen_random_uuid() NOT NULL,
    ingest_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    source_id uuid,
    source_revision_id uuid,
    evidence_index integer NOT NULL,
    content text NOT NULL,
    content_hash text NOT NULL,
    source_type text DEFAULT 'conversation'::text NOT NULL,
    authority text DEFAULT 'primary'::text NOT NULL,
    source_ref text DEFAULT ''::text NOT NULL,
    labels text[] DEFAULT ARRAY[]::text[] NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    force_insert boolean DEFAULT false NOT NULL,
    CONSTRAINT evidence_fragments_authority_check CHECK ((authority = ANY (ARRAY['authoritative'::text, 'primary'::text, 'secondary'::text, 'inferred'::text, 'unknown'::text]))),
    CONSTRAINT evidence_fragments_content_nonempty CHECK ((btrim(content) <> ''::text)),
    CONSTRAINT evidence_fragments_hash_nonempty CHECK ((btrim(content_hash) <> ''::text)),
    CONSTRAINT evidence_fragments_index_check CHECK ((evidence_index >= 0)),
    CONSTRAINT evidence_fragments_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evidence_fragments_source_revision_pair_check CHECK ((((source_id IS NULL) AND (source_revision_id IS NULL)) OR ((source_id IS NOT NULL) AND (source_revision_id IS NOT NULL)))),
    CONSTRAINT evidence_fragments_source_type_check CHECK ((source_type = ANY (ARRAY['conversation'::text, 'document'::text, 'observation'::text, 'manual'::text])))
);

ALTER TABLE ONLY public.evidence_fragments FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_lifecycle_events (
    team_id uuid NOT NULL,
    lifecycle_event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    lifecycle_operation_id uuid NOT NULL,
    target_fragment_id uuid NOT NULL,
    replacement_fragment_id uuid,
    owner_profile_id uuid NOT NULL,
    action text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    target_occurrence_id uuid NOT NULL,
    replacement_occurrence_id uuid,
    replacement_source_item_id uuid,
    CONSTRAINT evidence_lifecycle_events_action_check CHECK ((action = ANY (ARRAY['supersede'::text, 'retract'::text]))),
    CONSTRAINT evidence_lifecycle_events_distinct_replacement_check CHECK (((replacement_fragment_id IS NULL) OR (replacement_fragment_id <> target_fragment_id))),
    CONSTRAINT evidence_lifecycle_events_replacement_check CHECK ((((action = 'supersede'::text) AND (((replacement_fragment_id IS NOT NULL) AND (replacement_source_item_id IS NULL)) OR ((replacement_fragment_id IS NULL) AND (replacement_source_item_id IS NOT NULL)))) OR ((action = 'retract'::text) AND (replacement_fragment_id IS NULL) AND (replacement_source_item_id IS NULL))))
);

ALTER TABLE ONLY public.evidence_lifecycle_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_lifecycle_operations (
    team_id uuid NOT NULL,
    lifecycle_operation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_profile_id uuid NOT NULL,
    action text NOT NULL,
    idempotency_key text NOT NULL,
    request_hash text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    replacement_ingest_id uuid,
    result jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    actor_profile_id uuid,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT evidence_lifecycle_operations_action_check CHECK ((action = ANY (ARRAY['supersede'::text, 'retract'::text]))),
    CONSTRAINT evidence_lifecycle_operations_idempotency_nonempty CHECK ((btrim(idempotency_key) <> ''::text)),
    CONSTRAINT evidence_lifecycle_operations_reason_length_check CHECK ((char_length(reason) <= 1000)),
    CONSTRAINT evidence_lifecycle_operations_request_hash_nonempty CHECK ((btrim(request_hash) <> ''::text)),
    CONSTRAINT evidence_lifecycle_operations_result_object_check CHECK ((jsonb_typeof(result) = 'object'::text))
);

ALTER TABLE ONLY public.evidence_lifecycle_operations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_occurrences (
    team_id uuid NOT NULL,
    occurrence_id uuid DEFAULT gen_random_uuid() NOT NULL,
    canonical_fragment_id uuid NOT NULL,
    canonical_owner_profile_id uuid NOT NULL,
    ingest_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid,
    space_generation bigint,
    evidence_index integer NOT NULL,
    content text NOT NULL,
    content_hash text NOT NULL,
    source_type text DEFAULT 'conversation'::text NOT NULL,
    authority text DEFAULT 'primary'::text NOT NULL,
    source_ref text DEFAULT ''::text NOT NULL,
    source_id uuid,
    source_revision_id uuid,
    labels text[] DEFAULT ARRAY[]::text[] NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    force_insert boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT evidence_occurrences_content_nonempty CHECK ((btrim(content) <> ''::text)),
    CONSTRAINT evidence_occurrences_hash_nonempty CHECK ((btrim(content_hash) <> ''::text)),
    CONSTRAINT evidence_occurrences_index_check CHECK ((evidence_index >= 0)),
    CONSTRAINT evidence_occurrences_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evidence_occurrences_source_revision_pair_check CHECK ((((source_id IS NULL) AND (source_revision_id IS NULL)) OR ((source_id IS NOT NULL) AND (source_revision_id IS NOT NULL)))),
    CONSTRAINT evidence_occurrences_space_pair_check CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND (space_generation > 0))))
);

ALTER TABLE ONLY public.evidence_occurrences FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_quarantines (
    team_id uuid NOT NULL,
    quarantine_id uuid DEFAULT gen_random_uuid() NOT NULL,
    fragment_id uuid NOT NULL,
    ingest_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    released_by_profile_id uuid,
    release_reason text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    released_at timestamp with time zone,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT evidence_quarantines_release_check CHECK ((((status = 'active'::text) AND (released_at IS NULL)) OR ((status = 'released'::text) AND (released_at IS NOT NULL) AND (released_by_profile_id IS NOT NULL)))),
    CONSTRAINT evidence_quarantines_status_check CHECK ((status = ANY (ARRAY['active'::text, 'released'::text])))
);

ALTER TABLE ONLY public.evidence_quarantines FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_security_events (
    team_id uuid NOT NULL,
    security_event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    fragment_id uuid NOT NULL,
    ingest_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    event_kind text NOT NULL,
    decision text NOT NULL,
    actor_profile_id uuid,
    reason text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    occurrence_id uuid NOT NULL,
    evidence_owner_profile_id uuid NOT NULL,
    CONSTRAINT evidence_security_decision_check CHECK ((decision = ANY (ARRAY['pass'::text, 'guarded'::text, 'quarantine'::text, 'released'::text]))),
    CONSTRAINT evidence_security_event_kind_check CHECK ((event_kind = ANY (ARRAY['deterministic_scan'::text, 'reviewer_signal'::text, 'verifier_signal'::text, 'quarantine_release'::text]))),
    CONSTRAINT evidence_security_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.evidence_security_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_security_signals (
    team_id uuid NOT NULL,
    security_event_id uuid NOT NULL,
    signal_index integer NOT NULL,
    owner_profile_id uuid NOT NULL,
    kind text NOT NULL,
    severity text NOT NULL,
    span_start integer NOT NULL,
    span_end integer NOT NULL,
    quote text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT evidence_security_signal_index_check CHECK ((signal_index >= 0)),
    CONSTRAINT evidence_security_signal_kind_check CHECK ((kind = ANY (ARRAY['role_control_spoofing'::text, 'instruction_override'::text, 'prompt_secret_extraction'::text, 'tool_exfiltration'::text, 'obfuscated_instruction'::text, 'hidden_control_markup'::text]))),
    CONSTRAINT evidence_security_signal_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT evidence_security_signal_severity_check CHECK ((severity = ANY (ARRAY['low'::text, 'medium'::text, 'high'::text, 'critical'::text]))),
    CONSTRAINT evidence_security_signal_span_check CHECK (((span_start >= 0) AND (span_end > span_start)))
);

ALTER TABLE ONLY public.evidence_security_signals FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_source_revisions (
    team_id uuid NOT NULL,
    source_revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    revision_token text NOT NULL,
    expected_previous_revision_token text DEFAULT ''::text CONSTRAINT evidence_source_revisions_expected_previous_revision_t_not_null NOT NULL,
    supersedes_revision_id uuid,
    content_hash text NOT NULL,
    envelope jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT evidence_source_revisions_envelope_object_check CHECK ((jsonb_typeof(envelope) = 'object'::text)),
    CONSTRAINT evidence_source_revisions_hash_nonempty CHECK ((btrim(content_hash) <> ''::text)),
    CONSTRAINT evidence_source_revisions_token_nonempty CHECK ((btrim(revision_token) <> ''::text))
);

ALTER TABLE ONLY public.evidence_source_revisions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.evidence_sources (
    team_id uuid NOT NULL,
    source_id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_profile_id uuid NOT NULL,
    source_key text NOT NULL,
    source_kind text DEFAULT 'conversation'::text NOT NULL,
    authority text DEFAULT 'primary'::text NOT NULL,
    current_revision_id uuid,
    current_revision_token text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT evidence_sources_authority_check CHECK ((authority = ANY (ARRAY['authoritative'::text, 'primary'::text, 'secondary'::text, 'inferred'::text, 'unknown'::text]))),
    CONSTRAINT evidence_sources_key_nonempty CHECK ((btrim(source_key) <> ''::text)),
    CONSTRAINT evidence_sources_kind_check CHECK ((source_kind = ANY (ARRAY['conversation'::text, 'document'::text, 'integration'::text, 'manual'::text]))),
    CONSTRAINT evidence_sources_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.evidence_sources FORCE ROW LEVEL SECURITY;

CREATE TABLE public.heading_maintenance (
    singleton boolean DEFAULT true NOT NULL,
    run_id uuid,
    backend integer,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    cursor_team uuid,
    cursor_item uuid,
    retry_time timestamp with time zone,
    retry_team uuid,
    retry_item uuid,
    discovered boolean DEFAULT false NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    scans bigint DEFAULT 0 NOT NULL,
    inspected bigint DEFAULT 0 NOT NULL,
    assessments bigint DEFAULT 0 NOT NULL,
    embedding_batches bigint DEFAULT 0 NOT NULL,
    retries bigint DEFAULT 0 NOT NULL,
    input_tokens bigint DEFAULT 0 NOT NULL,
    output_tokens bigint DEFAULT 0 NOT NULL,
    unknown_usage bigint DEFAULT 0 NOT NULL,
    CONSTRAINT heading_maintenance_singleton_check CHECK (singleton)
);

ALTER TABLE ONLY public.heading_maintenance FORCE ROW LEVEL SECURITY;

CREATE TABLE public.memory_spaces (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    team_id uuid NOT NULL,
    kind text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    generation bigint DEFAULT 1 NOT NULL,
    lifecycle_state text DEFAULT 'active'::text NOT NULL,
    private_content_at timestamp with time zone,
    sealed_at timestamp with time zone,
    retired_at timestamp with time zone,
    owner_membership_id uuid,
    migration_archive boolean DEFAULT false NOT NULL,
    CONSTRAINT memory_spaces_archive_sealed CHECK (((NOT migration_archive) OR (lifecycle_state = ANY (ARRAY['sealed'::text, 'retired'::text])))),
    CONSTRAINT memory_spaces_kind_check CHECK ((kind = ANY (ARRAY['private'::text, 'team_shared'::text]))),
    CONSTRAINT memory_spaces_owner_shape CHECK (((kind = 'private'::text) = (owner_membership_id IS NOT NULL)))
);

ALTER TABLE ONLY public.memory_spaces FORCE ROW LEVEL SECURITY;

CREATE TABLE public.ownership_aliases (
    team_id uuid NOT NULL,
    legacy_owner_id uuid NOT NULL,
    canonical_identity_id uuid NOT NULL,
    credential_id uuid,
    reason text DEFAULT 'legacy_profile'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ownership_aliases_reason_check CHECK ((char_length(reason) <= 128))
);

ALTER TABLE ONLY public.ownership_aliases FORCE ROW LEVEL SECURITY;

CREATE TABLE public.recall_heading_vectors (
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    decision_id uuid NOT NULL,
    partition_index integer NOT NULL,
    occurrence_id uuid NOT NULL,
    fragment_id uuid NOT NULL,
    document_version bigint NOT NULL,
    document_hash text NOT NULL,
    input_hash text NOT NULL,
    embedding_contract_id uuid NOT NULL,
    embedding_dimensions integer NOT NULL,
    search_index_generation_id uuid NOT NULL,
    embedding public.vector NOT NULL,
    CONSTRAINT recall_heading_vectors_check CHECK (((public.vector_dims(embedding) = embedding_dimensions) AND (public.vector_norm(embedding) > (0)::double precision))),
    CONSTRAINT recall_heading_vectors_embedding_dimensions_check CHECK ((embedding_dimensions > 0)),
    CONSTRAINT recall_heading_vectors_partition_index_check CHECK (((partition_index >= 1) AND (partition_index <= 99)))
);

ALTER TABLE ONLY public.recall_heading_vectors FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_headings (
    local_heading_intake boolean DEFAULT false NOT NULL,
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    decision_id uuid NOT NULL,
    original_hash text NOT NULL,
    policy_version text NOT NULL,
    model text NOT NULL,
    kind text NOT NULL,
    heading text NOT NULL,
    status text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    vector_count integer DEFAULT 0 NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    retry_at timestamp with time zone,
    checked_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT remember_headings_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT remember_headings_check CHECK (
CASE
    WHEN (kind = ANY (ARRAY['title'::text, 'generated'::text])) THEN ((char_length(heading) BETWEEN 1 AND 128) AND (btrim(heading) <> ''::text))
    ELSE (heading = ''::text)
END),
    CONSTRAINT remember_headings_check1 CHECK (((status <> 'ready'::text) OR (kind = ANY (ARRAY['title'::text, 'generated'::text])))),
    CONSTRAINT remember_headings_check2 CHECK (((status <> 'skipped'::text) OR (kind = 'skip'::text))),
    CONSTRAINT remember_headings_kind_check CHECK ((kind = ANY (ARRAY['title'::text, 'generated'::text, 'skip'::text, 'undecided'::text]))),
    CONSTRAINT remember_headings_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT remember_headings_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'ready'::text, 'skipped'::text, 'failed'::text, 'excluded'::text]))),
    CONSTRAINT remember_headings_vector_count_check CHECK (((vector_count >= 0) AND (vector_count <= 99)))
);

ALTER TABLE ONLY public.remember_headings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_item_partitions (
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    partition_index integer NOT NULL,
    occurrence_id uuid NOT NULL,
    span_start integer NOT NULL,
    span_end integer NOT NULL,
    CONSTRAINT remember_item_partitions_check CHECK (((span_end > span_start) AND (span_end <= 16384))),
    CONSTRAINT remember_item_partitions_partition_index_check CHECK (((partition_index >= 0) AND (partition_index <= 99))),
    CONSTRAINT remember_item_partitions_span_start_check CHECK ((span_start >= 0))
);

ALTER TABLE ONLY public.remember_item_partitions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_submitted_items (
    team_id uuid NOT NULL,
    source_item_id uuid NOT NULL,
    ingest_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    submitted_index integer NOT NULL,
    content text NOT NULL,
    content_hash text NOT NULL,
    policy_version text NOT NULL,
    source_id uuid,
    source_revision_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT remember_submitted_items_check CHECK (((source_id IS NULL) = (source_revision_id IS NULL))),
    CONSTRAINT remember_submitted_items_content_check CHECK (((char_length(content) BETWEEN 1 AND 16384) AND (btrim(content) <> ''::text))),
    CONSTRAINT remember_submitted_items_content_hash_check CHECK ((content_hash <> ''::text)),
    CONSTRAINT remember_submitted_items_policy_version_check CHECK ((policy_version = 'remember.semantic-partition.v1'::text)),
    CONSTRAINT remember_submitted_items_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT remember_submitted_items_submitted_index_check CHECK (((submitted_index >= 0) AND (submitted_index <= 19)))
);

ALTER TABLE ONLY public.remember_submitted_items FORCE ROW LEVEL SECURITY;

CREATE TABLE public.search_documents (
    team_id uuid NOT NULL,
    search_document_id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_profile_id uuid NOT NULL,
    source_kind text NOT NULL,
    source_id uuid NOT NULL,
    source_version bigint NOT NULL,
    document_version bigint DEFAULT 1 NOT NULL,
    embedding_contract_id uuid NOT NULL,
    embedding_dimensions integer NOT NULL,
    search_state text DEFAULT 'pending'::text NOT NULL,
    document_text text NOT NULL,
    document_hash text NOT NULL,
    search_tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple'::regconfig, document_text)) STORED,
    embedding public.vector,
    embedding_updated_at timestamp with time zone,
    embedding_error text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    projection_format_version integer DEFAULT 1 NOT NULL,
    projection_generation_id uuid,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT search_documents_document_version_check CHECK ((document_version >= 1)),
    CONSTRAINT search_documents_embedding_dims_check CHECK (((embedding IS NULL) OR (public.vector_dims(embedding) = embedding_dimensions))),
    CONSTRAINT search_documents_hash_nonempty CHECK ((btrim(document_hash) <> ''::text)),
    CONSTRAINT search_documents_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT search_documents_projection_format_check CHECK ((projection_format_version >= 1)),
    CONSTRAINT search_documents_source_kind_check CHECK ((source_kind = 'evidence'::text)),
    CONSTRAINT search_documents_source_version_check CHECK ((source_version >= 1)),
    CONSTRAINT search_documents_state_check CHECK ((search_state = ANY (ARRAY['not_required'::text, 'pending'::text, 'current'::text, 'failed'::text]))),
    CONSTRAINT search_documents_text_nonempty CHECK ((btrim(document_text) <> ''::text))
);

ALTER TABLE ONLY public.search_documents FORCE ROW LEVEL SECURITY;

CREATE TABLE public.search_index_generations (
    search_index_generation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    generation integer NOT NULL,
    embedding_contract_id uuid NOT NULL,
    embedding_dimensions integer NOT NULL,
    ann_strategy text DEFAULT 'exact'::text NOT NULL,
    operator_class text DEFAULT ''::text NOT NULL,
    indexed_expression text DEFAULT ''::text NOT NULL,
    physical_index_name text DEFAULT ''::text NOT NULL,
    hnsw_m integer DEFAULT 16 NOT NULL,
    hnsw_ef_construction integer DEFAULT 64 NOT NULL,
    query_ef_search integer DEFAULT 40 NOT NULL,
    exact_max_rows integer DEFAULT 10000 NOT NULL,
    candidate_limit integer DEFAULT 200 NOT NULL,
    allow_exact_fallback boolean DEFAULT false NOT NULL,
    activation_state text DEFAULT 'building'::text NOT NULL,
    failure_reason text DEFAULT ''::text NOT NULL,
    activated_at timestamp with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT search_index_generations_active_time_check CHECK ((((activation_state = 'active'::text) AND (activated_at IS NOT NULL)) OR (activation_state <> 'active'::text))),
    CONSTRAINT search_index_generations_dimension_strategy_check CHECK (((ann_strategy = 'exact'::text) OR ((ann_strategy = 'vector_hnsw'::text) AND ((embedding_dimensions >= 1) AND (embedding_dimensions <= 2000))) OR ((ann_strategy = 'halfvec_hnsw'::text) AND ((embedding_dimensions >= 1) AND (embedding_dimensions <= 4000))) OR ((ann_strategy = 'binary_hnsw'::text) AND ((embedding_dimensions >= 1) AND (embedding_dimensions <= 16000))))),
    CONSTRAINT search_index_generations_generation_check CHECK ((generation >= 1)),
    CONSTRAINT search_index_generations_hnsw_index_check CHECK (((ann_strategy = 'exact'::text) OR ((btrim(physical_index_name) <> ''::text) AND (btrim(operator_class) <> ''::text) AND (btrim(indexed_expression) <> ''::text)))),
    CONSTRAINT search_index_generations_hnsw_positive CHECK (((hnsw_m > 0) AND (hnsw_ef_construction > 0) AND (query_ef_search > 0) AND (exact_max_rows > 0) AND (candidate_limit > 0))),
    CONSTRAINT search_index_generations_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT search_index_generations_operator_class_check CHECK (((ann_strategy = 'exact'::text) OR ((ann_strategy = 'vector_hnsw'::text) AND (operator_class = 'vector_cosine_ops'::text)) OR ((ann_strategy = 'halfvec_hnsw'::text) AND (operator_class = 'halfvec_cosine_ops'::text)) OR ((ann_strategy = 'binary_hnsw'::text) AND (operator_class = 'bit_hamming_ops'::text)))),
    CONSTRAINT search_index_generations_state_check CHECK ((activation_state = ANY (ARRAY['building'::text, 'active'::text, 'failed'::text, 'deprecated'::text, 'retired'::text]))),
    CONSTRAINT search_index_generations_strategy_check CHECK ((ann_strategy = ANY (ARRAY['exact'::text, 'vector_hnsw'::text, 'halfvec_hnsw'::text, 'binary_hnsw'::text])))
);

CREATE TABLE public.sso_providers (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name character varying(100) NOT NULL,
    kind character varying(32) NOT NULL,
    issuer_url text NOT NULL,
    client_id text NOT NULL,
    client_secret_env text DEFAULT ''::text NOT NULL,
    scopes text[] DEFAULT ARRAY['openid'::text, 'profile'::text, 'email'::text] NOT NULL,
    group_claims text[] DEFAULT ARRAY['groups'::text] NOT NULL,
    groups_endpoint text DEFAULT ''::text NOT NULL,
    groups_scopes text[] DEFAULT ARRAY[]::text[] NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    tenant_id text DEFAULT ''::text NOT NULL,
    identity_claim text DEFAULT ''::text NOT NULL,
    retired_at timestamp with time zone,
    protected_resource_config jsonb DEFAULT '{"enabled": false, "jwks_uri": "", "audiences": [], "algorithms": ["RS256"], "team_claim": "", "jwks_source": "discovery", "scope_claim": "scope", "scope_mappings": []}'::jsonb NOT NULL,
    entitlement_lookup jsonb,
    authority_revision bigint DEFAULT 1 NOT NULL,
    CONSTRAINT sso_lookup_object CHECK (((entitlement_lookup IS NULL) OR (jsonb_typeof(entitlement_lookup) = 'object'::text))),
    CONSTRAINT sso_providers_kind_check CHECK ((kind IN ('azure_ad', 'pingone', 'generic_oidc')))
);

ALTER TABLE ONLY public.sso_providers FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_memberships (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_identity_id uuid NOT NULL,
    team_id uuid NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    team_admin boolean DEFAULT false NOT NULL,
    maximum_grants text[] DEFAULT ARRAY[]::text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    sso_provider_id uuid,
    sso_group_id text DEFAULT ''::text NOT NULL,
    sso_profile_name text DEFAULT ''::text NOT NULL,
    sso_entitlement_status text DEFAULT ''::text NOT NULL,
    sso_last_entitlement_checked_at timestamp with time zone,
    sso_last_login_at timestamp with time zone,
    transfer_access_denied boolean DEFAULT false NOT NULL,
    CONSTRAINT team_memberships_maximum_grants_check CHECK (((cardinality(maximum_grants) IS NULL) OR (cardinality(maximum_grants) <= 128))),
    CONSTRAINT team_memberships_sso_entitlement_status_check CHECK ((sso_entitlement_status = ANY (ARRAY[''::text, 'active'::text, 'denied'::text, 'error'::text]))),
    CONSTRAINT team_memberships_sso_group_id_check CHECK ((char_length(sso_group_id) <= 512)),
    CONSTRAINT team_memberships_status_check CHECK ((status = ANY (ARRAY['active'::text, 'suspended'::text, 'revoked'::text])))
);

ALTER TABLE ONLY public.team_memberships FORCE ROW LEVEL SECURITY;
