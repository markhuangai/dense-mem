CREATE TABLE public.semantic_assessments (
    team_id uuid NOT NULL,
    semantic_assessment_id uuid DEFAULT gen_random_uuid() NOT NULL,
    attempt_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    response_history jsonb DEFAULT '[]'::jsonb NOT NULL,
    accepted_revision integer,
    provider_turns integer DEFAULT 0 NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    tokenizer text DEFAULT ''::text NOT NULL,
    input_tokens integer DEFAULT 0 NOT NULL,
    output_tokens integer DEFAULT 0 NOT NULL,
    candidate_context_tokens integer DEFAULT 0 NOT NULL,
    candidate_context_truncated boolean DEFAULT false NOT NULL,
    response_hash text DEFAULT ''::text NOT NULL,
    validated_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid,
    space_generation bigint,
    CONSTRAINT semantic_assessments_hash_check CHECK (((response_hash = ''::text) OR (response_hash ~ '^sha256:[0-9a-f]{64}$'::text))),
    CONSTRAINT semantic_assessments_history_check CHECK (((jsonb_typeof(response_history) = 'array'::text) AND (pg_column_size(response_history) <= 1048576))),
    CONSTRAINT semantic_assessments_revision_check CHECK (((accepted_revision IS NULL) OR ((accepted_revision >= 1) AND (accepted_revision <= jsonb_array_length(response_history)) AND (accepted_revision <= provider_turns) AND (validated_at IS NOT NULL) AND (response_hash <> ''::text) AND (btrim(model) <> ''::text)))),
    CONSTRAINT semantic_assessments_token_counts_check CHECK (((input_tokens >= 0) AND (output_tokens >= 0) AND (candidate_context_tokens >= 0))),
    CONSTRAINT semantic_assessments_turn_check CHECK (((provider_turns >= 0) AND (provider_turns <= 5)))
);

ALTER TABLE ONLY public.semantic_assessments FORCE ROW LEVEL SECURITY;

CREATE TABLE public.session_events (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    identity_hash text NOT NULL,
    submission_id uuid NOT NULL,
    event_index integer NOT NULL,
    framework text NOT NULL,
    app_name text NOT NULL,
    user_id text NOT NULL,
    session_id text NOT NULL,
    event_id text NOT NULL,
    body jsonb NOT NULL,
    result jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_events_app_name_check CHECK (((length(app_name) >= 1) AND (length(app_name) <= 256))),
    CONSTRAINT session_events_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT session_events_event_id_check CHECK (((length(event_id) >= 1) AND (length(event_id) <= 256))),
    CONSTRAINT session_events_event_index_check CHECK (((event_index >= 0) AND (event_index <= 19))),
    CONSTRAINT session_events_framework_check CHECK (((length(framework) >= 1) AND (length(framework) <= 256))),
    CONSTRAINT session_events_identity_hash_check CHECK ((identity_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT session_events_result_check CHECK (((result IS NULL) OR (jsonb_typeof(result) = 'object'::text))),
    CONSTRAINT session_events_session_id_check CHECK (((length(session_id) >= 1) AND (length(session_id) <= 256))),
    CONSTRAINT session_events_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT session_events_user_id_check CHECK (((length(user_id) >= 1) AND (length(user_id) <= 256)))
);

ALTER TABLE ONLY public.session_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.session_extraction_checkpoints (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    submission_id uuid NOT NULL,
    window_index integer NOT NULL,
    body jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_extraction_checkpoints_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT session_extraction_checkpoints_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT session_extraction_checkpoints_window_index_check CHECK (((window_index >= 0) AND (window_index <= 7)))
);

ALTER TABLE ONLY public.session_extraction_checkpoints FORCE ROW LEVEL SECURITY;

CREATE TABLE public.session_submission_diagnostics (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    diagnostic_id uuid DEFAULT gen_random_uuid() NOT NULL,
    submission_id uuid NOT NULL,
    body jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone DEFAULT (now() + '7 days'::interval) NOT NULL,
    CONSTRAINT session_submission_diagnostics_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 67108864))),
    CONSTRAINT session_submission_diagnostics_check CHECK (((expires_at >= created_at) AND (expires_at <= (created_at + '7 days'::interval)))),
    CONSTRAINT session_submission_diagnostics_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.session_submission_diagnostics FORCE ROW LEVEL SECURITY;

CREATE TABLE public.session_submission_receipts (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    receipt_id uuid DEFAULT gen_random_uuid() NOT NULL,
    submission_id uuid NOT NULL,
    body jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_submission_receipts_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT session_submission_receipts_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.session_submission_receipts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.session_submissions (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    submission_id uuid NOT NULL,
    idempotency_key text NOT NULL,
    request_hash text NOT NULL,
    intake jsonb NOT NULL,
    prior_context jsonb NOT NULL,
    new_event_indices jsonb NOT NULL,
    accepted_event_count integer NOT NULL,
    duplicate_event_count integer NOT NULL,
    result jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_submissions_accepted_event_count_check CHECK (((accepted_event_count >= 0) AND (accepted_event_count <= 20))),
    CONSTRAINT session_submissions_check CHECK ((((accepted_event_count + duplicate_event_count) >= 1) AND ((accepted_event_count + duplicate_event_count) <= 20))),
    CONSTRAINT session_submissions_duplicate_event_count_check CHECK (((duplicate_event_count >= 0) AND (duplicate_event_count <= 20))),
    CONSTRAINT session_submissions_idempotency_key_check CHECK (((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 128))),
    CONSTRAINT session_submissions_intake_check CHECK ((jsonb_typeof(intake) = 'object'::text)),
    CONSTRAINT session_submissions_new_event_indices_check CHECK ((jsonb_typeof(new_event_indices) = 'array'::text)),
    CONSTRAINT session_submissions_prior_context_check CHECK ((jsonb_typeof(prior_context) = 'array'::text)),
    CONSTRAINT session_submissions_request_hash_check CHECK ((request_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT session_submissions_result_check CHECK (((result IS NULL) OR (jsonb_typeof(result) = 'object'::text))),
    CONSTRAINT session_submissions_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.session_submissions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_control_admin_groups (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_id uuid NOT NULL,
    group_id text NOT NULL,
    group_name text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    retired_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_control_admin_groups_group_id_check CHECK ((char_length(group_id) <= 512)),
    CONSTRAINT sso_control_admin_groups_group_name_check CHECK ((char_length(group_name) <= 512))
);

ALTER TABLE ONLY public.sso_control_admin_groups FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_control_oauth_states (
    state_hash text NOT NULL,
    provider_id uuid NOT NULL,
    pkce_verifier text NOT NULL,
    nonce text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_control_oauth_states_nonce_check CHECK ((char_length(nonce) <= 256)),
    CONSTRAINT sso_control_oauth_states_pkce_verifier_check CHECK ((char_length(pkce_verifier) <= 256)),
    CONSTRAINT sso_control_oauth_states_state_hash_check CHECK ((char_length(state_hash) = 64))
);

ALTER TABLE ONLY public.sso_control_oauth_states FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_control_sessions (
    session_hash text NOT NULL,
    identity_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    group_ids text[] DEFAULT ARRAY[]::text[] NOT NULL,
    csrf_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_control_sessions_csrf_hash_check CHECK ((char_length(csrf_hash) = 64)),
    CONSTRAINT sso_control_sessions_session_hash_check CHECK ((char_length(session_hash) = 64))
);

ALTER TABLE ONLY public.sso_control_sessions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_connectors (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_id uuid NOT NULL,
    status text DEFAULT 'disabled'::text NOT NULL,
    group_pattern text NOT NULL,
    role_entitlements jsonb DEFAULT '{}'::jsonb NOT NULL,
    max_auto_teams integer DEFAULT 100 NOT NULL,
    credential_version integer DEFAULT 1 NOT NULL,
    bearer_token_hash text DEFAULT ''::text NOT NULL,
    oauth_client_id text DEFAULT ''::text NOT NULL,
    oauth_client_secret_hash text DEFAULT ''::text NOT NULL,
    last_activation_at timestamp with time zone,
    reconcile_version bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_connectors_bearer_token_hash_check CHECK ((char_length(bearer_token_hash) <= 512)),
    CONSTRAINT sso_directory_connectors_credential_version_check CHECK ((credential_version >= 1)),
    CONSTRAINT sso_directory_connectors_group_pattern_check CHECK ((char_length(group_pattern) <= 1024)),
    CONSTRAINT sso_directory_connectors_max_auto_teams_check CHECK (((max_auto_teams >= 1) AND (max_auto_teams <= 1000))),
    CONSTRAINT sso_directory_connectors_oauth_client_id_check CHECK ((char_length(oauth_client_id) <= 128)),
    CONSTRAINT sso_directory_connectors_oauth_client_secret_hash_check CHECK ((char_length(oauth_client_secret_hash) <= 512)),
    CONSTRAINT sso_directory_connectors_reconcile_version_check CHECK ((reconcile_version >= 1)),
    CONSTRAINT sso_directory_connectors_role_entitlements_check CHECK ((jsonb_typeof(role_entitlements) = 'object'::text)),
    CONSTRAINT sso_directory_connectors_status_check CHECK ((status = ANY (ARRAY['disabled'::text, 'observe'::text, 'active'::text])))
);

ALTER TABLE ONLY public.sso_directory_connectors FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_group_bindings (
    connector_id uuid NOT NULL,
    group_id uuid NOT NULL,
    team_id uuid NOT NULL,
    origin text NOT NULL,
    scopes text[] DEFAULT ARRAY['read'::text] NOT NULL,
    role character varying(20) DEFAULT 'member'::character varying NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_group_bindings_origin_check CHECK ((origin = ANY (ARRAY['directory_created'::text, 'exact_name'::text, 'adopted'::text]))),
    CONSTRAINT sso_directory_group_bindings_role_check CHECK ((role IN ('manager', 'member')))
);

ALTER TABLE ONLY public.sso_directory_group_bindings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_group_memberships (
    connector_id uuid NOT NULL,
    group_id uuid NOT NULL,
    user_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.sso_directory_group_memberships FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_groups (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    connector_id uuid NOT NULL,
    external_id text DEFAULT ''::text NOT NULL,
    display_name text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_groups_display_name_check CHECK ((btrim(display_name) <> ''::text)),
    CONSTRAINT sso_directory_groups_display_name_check1 CHECK ((char_length(display_name) <= 512)),
    CONSTRAINT sso_directory_groups_external_id_check CHECK ((char_length(external_id) <= 512))
);

ALTER TABLE ONLY public.sso_directory_groups FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_issues (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    connector_id uuid NOT NULL,
    group_id uuid,
    issue_key text NOT NULL,
    kind text NOT NULL,
    detail text DEFAULT ''::text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_issues_detail_check CHECK ((char_length(detail) <= 1024)),
    CONSTRAINT sso_directory_issues_issue_key_check CHECK ((char_length(issue_key) <= 256)),
    CONSTRAINT sso_directory_issues_kind_check CHECK ((kind = ANY (ARRAY['invalid_group'::text, 'ambiguous_group'::text, 'team_collision'::text, 'auto_team_capacity'::text])))
);

ALTER TABLE ONLY public.sso_directory_issues FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_oauth_tokens (
    token_hash text NOT NULL,
    connector_id uuid NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_oauth_tokens_token_hash_check CHECK ((char_length(token_hash) = 64))
);

ALTER TABLE ONLY public.sso_directory_oauth_tokens FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_directory_users (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    connector_id uuid NOT NULL,
    external_id text DEFAULT ''::text NOT NULL,
    user_name text NOT NULL,
    email text DEFAULT ''::text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    active boolean DEFAULT true NOT NULL,
    identity_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_directory_users_display_name_check CHECK ((char_length(display_name) <= 512)),
    CONSTRAINT sso_directory_users_email_check CHECK ((char_length(email) <= 512)),
    CONSTRAINT sso_directory_users_external_id_check CHECK ((char_length(external_id) <= 512)),
    CONSTRAINT sso_directory_users_user_name_check CHECK ((btrim(user_name) <> ''::text)),
    CONSTRAINT sso_directory_users_user_name_check1 CHECK ((char_length(user_name) <= 512))
);

ALTER TABLE ONLY public.sso_directory_users FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_entitlement_cache (
    provider_id uuid NOT NULL,
    subject text NOT NULL,
    groups text[] DEFAULT ARRAY[]::text[] NOT NULL,
    status character varying(20) NOT NULL,
    checked_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    authority_revision bigint DEFAULT 1 NOT NULL,
    check_order bigint DEFAULT 0 NOT NULL,
    CONSTRAINT sso_entitlement_cache_status_check CHECK ((status IN ('active', 'denied', 'error')))
);

ALTER TABLE ONLY public.sso_entitlement_cache FORCE ROW LEVEL SECURITY;

CREATE SEQUENCE public.sso_entitlement_check_order
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

CREATE TABLE public.sso_group_mappings (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_id uuid NOT NULL,
    team_id uuid NOT NULL,
    group_id text NOT NULL,
    group_name text DEFAULT ''::text NOT NULL,
    scopes text[] DEFAULT ARRAY['read'::text] NOT NULL,
    role character varying(20) DEFAULT 'member'::character varying NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    origin text DEFAULT 'manual'::text NOT NULL,
    retired_at timestamp with time zone,
    CONSTRAINT sso_group_mappings_origin_check CHECK ((origin = ANY (ARRAY['manual'::text, 'directory'::text]))),
    CONSTRAINT sso_group_mappings_role_check CHECK ((role IN ('manager', 'member')))
);

ALTER TABLE ONLY public.sso_group_mappings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_identities (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider_id uuid NOT NULL,
    subject text NOT NULL,
    email text DEFAULT ''::text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    last_login_at timestamp with time zone,
    last_entitlement_check_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    external_id text DEFAULT ''::text NOT NULL,
    active boolean DEFAULT true NOT NULL
);

ALTER TABLE ONLY public.sso_identities FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_oauth_states (
    state_hash text NOT NULL,
    provider_id uuid NOT NULL,
    pkce_verifier text NOT NULL,
    nonce text NOT NULL,
    redirect_path text DEFAULT '/ui'::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.sso_oauth_states FORCE ROW LEVEL SECURITY;

CREATE TABLE public.sso_sessions (
    session_hash text NOT NULL,
    identity_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    team_id uuid NOT NULL,
    csrf_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    membership_id uuid NOT NULL
);

ALTER TABLE ONLY public.sso_sessions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_choices (
    pairing_id uuid NOT NULL,
    reference text NOT NULL,
    team_id uuid NOT NULL
);

ALTER TABLE ONLY public.team_transfer_choices FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_comparison_progress (
    pairing_id uuid NOT NULL,
    source_fingerprint text NOT NULL,
    section integer NOT NULL,
    body jsonb NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT team_transfer_comparison_progress_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_comparison_progress_section_check CHECK ((section >= 0)),
    CONSTRAINT team_transfer_comparison_progress_source_fingerprint_check CHECK ((length(source_fingerprint) = 64))
);

ALTER TABLE ONLY public.team_transfer_comparison_progress FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_comparisons (
    pairing_id uuid NOT NULL,
    source_fingerprint text NOT NULL,
    section integer NOT NULL,
    tag text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT team_transfer_comparisons_section_check CHECK ((section >= 0)),
    CONSTRAINT team_transfer_comparisons_tag_check CHECK ((length(tag) = 64))
);

ALTER TABLE ONLY public.team_transfer_comparisons FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_copies (
    job_id uuid NOT NULL,
    team_id uuid NOT NULL,
    space_id uuid NOT NULL,
    owner_membership_id uuid,
    generation bigint NOT NULL,
    peer_id uuid NOT NULL,
    privacy_version bigint DEFAULT 0 NOT NULL,
    local_hold boolean DEFAULT false NOT NULL,
    state text NOT NULL,
    disposal_receipt text DEFAULT ''::text NOT NULL,
    CONSTRAINT team_transfer_copies_privacy_version_check CHECK ((privacy_version >= 0)),
    CONSTRAINT team_transfer_copies_state_check CHECK ((state = ANY (ARRAY['staged'::text, 'retained'::text, 'active'::text, 'disposal_pending'::text, 'disposed'::text, 'held'::text])))
);

ALTER TABLE ONLY public.team_transfer_copies FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_embedding_mappings (
    pairing_id uuid NOT NULL,
    source_fingerprint text NOT NULL,
    source_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    definition jsonb NOT NULL,
    CONSTRAINT team_transfer_embedding_mappings_definition_check CHECK ((jsonb_typeof(definition) = 'object'::text)),
    CONSTRAINT team_transfer_embedding_mappings_source_fingerprint_check CHECK ((length(source_fingerprint) = 64))
);

ALTER TABLE ONLY public.team_transfer_embedding_mappings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_fragments (
    job_id uuid NOT NULL,
    snapshot_id uuid NOT NULL,
    ordinal integer NOT NULL,
    part_offset integer NOT NULL,
    bytes integer NOT NULL,
    section integer NOT NULL,
    copy_id text NOT NULL,
    space_id uuid,
    owner_membership_id uuid,
    space_generation bigint NOT NULL,
    row_offset bigint NOT NULL,
    row_bytes bigint NOT NULL,
    ciphertext text NOT NULL,
    CONSTRAINT team_transfer_fragments_bytes_check CHECK (((bytes >= 1) AND (bytes <= 65536))),
    CONSTRAINT team_transfer_fragments_check CHECK (((row_bytes > 0) AND ((row_offset + bytes) <= row_bytes))),
    CONSTRAINT team_transfer_fragments_ciphertext_check CHECK ((octet_length(ciphertext) <= 262144)),
    CONSTRAINT team_transfer_fragments_copy_id_check CHECK ((length(copy_id) = 64)),
    CONSTRAINT team_transfer_fragments_ordinal_check CHECK ((ordinal >= 0)),
    CONSTRAINT team_transfer_fragments_part_offset_check CHECK ((part_offset >= 0)),
    CONSTRAINT team_transfer_fragments_row_offset_check CHECK ((row_offset >= 0)),
    CONSTRAINT team_transfer_fragments_section_check CHECK ((section >= 0)),
    CONSTRAINT team_transfer_fragments_space_generation_check CHECK ((space_generation >= 0))
);

ALTER TABLE ONLY public.team_transfer_fragments FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_group_comparisons (
    pairing_id uuid NOT NULL,
    source_fingerprint text NOT NULL,
    provider_binding text NOT NULL,
    source_provider_id uuid NOT NULL,
    group_tag text NOT NULL,
    destination_fingerprint text CONSTRAINT team_transfer_group_comparison_destination_fingerprint_not_null NOT NULL,
    CONSTRAINT team_transfer_group_comparisons_destination_fingerprint_check CHECK ((length(destination_fingerprint) = 64)),
    CONSTRAINT team_transfer_group_comparisons_group_tag_check CHECK ((length(group_tag) = 64)),
    CONSTRAINT team_transfer_group_comparisons_provider_binding_check CHECK ((length(provider_binding) = 64)),
    CONSTRAINT team_transfer_group_comparisons_source_fingerprint_check CHECK ((length(source_fingerprint) = 64))
);

ALTER TABLE ONLY public.team_transfer_group_comparisons FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_history (
    job_id uuid NOT NULL,
    source_event_id uuid NOT NULL,
    team_id uuid NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    operation text NOT NULL,
    entity_type text NOT NULL,
    entity_id text NOT NULL,
    actor_reference text NOT NULL,
    memory_space_id uuid,
    entity_reference_omitted boolean DEFAULT false NOT NULL
);

ALTER TABLE ONLY public.team_transfer_history FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_identity (
    singleton boolean DEFAULT true NOT NULL,
    installation_id uuid NOT NULL,
    public_identity jsonb NOT NULL,
    signing_key bytea NOT NULL,
    encryption_key bytea NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_identity_singleton_check CHECK (singleton)
);

ALTER TABLE ONLY public.team_transfer_identity FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_identity_mappings (
    pairing_id uuid NOT NULL,
    source_fingerprint text NOT NULL,
    identity_tag text NOT NULL,
    subject_tag text NOT NULL,
    external_tag text NOT NULL,
    provider_binding text NOT NULL,
    source_provider_id uuid NOT NULL,
    destination_id uuid,
    incoming_membership boolean DEFAULT false NOT NULL,
    CONSTRAINT team_transfer_identity_mappings_external_tag_check CHECK ((length(external_tag) = 64)),
    CONSTRAINT team_transfer_identity_mappings_identity_tag_check CHECK ((length(identity_tag) = 64)),
    CONSTRAINT team_transfer_identity_mappings_provider_binding_check CHECK ((length(provider_binding) = 64)),
    CONSTRAINT team_transfer_identity_mappings_subject_tag_check CHECK ((length(subject_tag) = 64))
);

ALTER TABLE ONLY public.team_transfer_identity_mappings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_jobs (
    id uuid NOT NULL,
    pairing_id uuid NOT NULL,
    team_id uuid NOT NULL,
    direction text NOT NULL,
    phase text NOT NULL,
    body jsonb NOT NULL,
    prepared_receipt text DEFAULT ''::text NOT NULL,
    decision text DEFAULT ''::text NOT NULL,
    worker_id text DEFAULT ''::text NOT NULL,
    generation bigint DEFAULT 0 NOT NULL,
    lease_until timestamp with time zone,
    next_attempt_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_jobs_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_jobs_check CHECK ((NOT ((phase = 'aborted'::text) AND (prepared_receipt <> ''::text) AND (decision = ''::text)))),
    CONSTRAINT team_transfer_jobs_direction_check CHECK ((direction = ANY (ARRAY['source'::text, 'destination'::text]))),
    CONSTRAINT team_transfer_jobs_generation_check CHECK ((generation >= 0)),
    CONSTRAINT team_transfer_jobs_phase_check CHECK ((phase = ANY (ARRAY['awaiting_source_approval'::text, 'review_required'::text, 'snapshotting'::text, 'downloading'::text, 'validating'::text, 'awaiting_rebuild_approval'::text, 'rebuilding'::text, 'preparing'::text, 'awaiting_handoff'::text, 'released'::text, 'completed'::text, 'aborted'::text, 'interrupted'::text, 'needs_attention'::text])))
);

ALTER TABLE ONLY public.team_transfer_jobs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_mapping_snapshots (
    job_id uuid NOT NULL,
    review_id uuid NOT NULL,
    kind text NOT NULL,
    key text NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT team_transfer_mapping_snapshots_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_mapping_snapshots_key_check CHECK ((length(key) = ANY (ARRAY[36, 64]))),
    CONSTRAINT team_transfer_mapping_snapshots_kind_check CHECK ((kind = ANY (ARRAY['identity'::text, 'group'::text, 'embedding'::text])))
);

ALTER TABLE ONLY public.team_transfer_mapping_snapshots FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_nonces (
    pairing_id uuid NOT NULL,
    nonce uuid NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

ALTER TABLE ONLY public.team_transfer_nonces FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_pairings (
    id uuid NOT NULL,
    direction text NOT NULL,
    body jsonb NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_pairings_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_pairings_direction_check CHECK ((direction = ANY (ARRAY['source'::text, 'destination'::text])))
);

ALTER TABLE ONLY public.team_transfer_pairings FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_parts (
    job_id uuid NOT NULL,
    snapshot_id uuid NOT NULL,
    ordinal integer NOT NULL,
    bytes integer NOT NULL,
    digest text NOT NULL,
    CONSTRAINT team_transfer_parts_bytes_check CHECK (((bytes >= 1) AND (bytes <= 262144))),
    CONSTRAINT team_transfer_parts_digest_check CHECK ((length(digest) = 64)),
    CONSTRAINT team_transfer_parts_ordinal_check CHECK ((ordinal >= 0))
);

ALTER TABLE ONLY public.team_transfer_parts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_privacy_hold_spaces (
    operation_id uuid NOT NULL,
    space_id uuid NOT NULL
);

ALTER TABLE ONLY public.team_transfer_privacy_hold_spaces FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_privacy_operations (
    id uuid NOT NULL,
    job_id uuid NOT NULL,
    local_operation_id uuid,
    kind text DEFAULT 'erasure'::text NOT NULL,
    owner_membership_id uuid,
    space_id uuid,
    generation bigint NOT NULL,
    request_hash text NOT NULL,
    phase text NOT NULL,
    body jsonb NOT NULL,
    local_receipt text DEFAULT ''::text NOT NULL,
    peer_receipt text DEFAULT ''::text NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    worker_id text DEFAULT ''::text NOT NULL,
    fence bigint DEFAULT 0 NOT NULL,
    lease_until timestamp with time zone,
    next_attempt_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_privacy_operations_check CHECK (((kind <> 'erasure'::text) OR (space_id IS NOT NULL))),
    CONSTRAINT team_transfer_privacy_operations_kind_check CHECK ((kind = ANY (ARRAY['erasure'::text, 'staging_disposal'::text]))),
    CONSTRAINT team_transfer_privacy_operations_phase_check CHECK ((phase = ANY (ARRAY['approval_required'::text, 'checking_holds'::text, 'prepared'::text, 'purging'::text, 'pending_peer'::text, 'completed'::text, 'held'::text]))),
    CONSTRAINT team_transfer_privacy_operations_revision_check CHECK ((revision >= 0))
);

ALTER TABLE ONLY public.team_transfer_privacy_operations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_privacy_peer_polls (
    job_id uuid NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    lease_until timestamp with time zone,
    generation bigint DEFAULT 0 NOT NULL,
    CONSTRAINT team_transfer_privacy_peer_polls_generation_check CHECK ((generation >= 0))
);

ALTER TABLE ONLY public.team_transfer_privacy_peer_polls FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_privacy_targets (
    operation_id uuid NOT NULL,
    origin text NOT NULL,
    kind text NOT NULL,
    key_hash text NOT NULL,
    space_id uuid,
    CONSTRAINT team_transfer_privacy_targets_key_hash_check CHECK ((length(key_hash) = 64)),
    CONSTRAINT team_transfer_privacy_targets_kind_check CHECK ((kind = ANY (ARRAY['canonical'::text, 'copy'::text]))),
    CONSTRAINT team_transfer_privacy_targets_origin_check CHECK ((origin = ANY (ARRAY['local'::text, 'peer'::text])))
);

ALTER TABLE ONLY public.team_transfer_privacy_targets FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_rebuild_consents (
    job_id uuid NOT NULL,
    version text NOT NULL,
    contract_fingerprint text NOT NULL,
    provider_fingerprint text NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT team_transfer_rebuild_consents_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_rebuild_consents_contract_fingerprint_check CHECK ((length(contract_fingerprint) = 64)),
    CONSTRAINT team_transfer_rebuild_consents_provider_fingerprint_check CHECK ((length(provider_fingerprint) = 64)),
    CONSTRAINT team_transfer_rebuild_consents_version_check CHECK ((length(version) = 64))
);

ALTER TABLE ONLY public.team_transfer_rebuild_consents FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_rebuild_documents (
    job_id uuid NOT NULL,
    id uuid NOT NULL,
    copy_id text NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    bytes bigint NOT NULL,
    kind text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    consent_version text DEFAULT ''::text NOT NULL,
    batch_id uuid,
    ciphertext text NOT NULL,
    vector_ciphertext text DEFAULT ''::text NOT NULL,
    CONSTRAINT team_transfer_rebuild_documents_bytes_check CHECK ((bytes > 0)),
    CONSTRAINT team_transfer_rebuild_documents_copy_id_check CHECK ((length(copy_id) = 64)),
    CONSTRAINT team_transfer_rebuild_documents_kind_check CHECK ((kind = ANY (ARRAY['evidence'::text, 'topic'::text]))),
    CONSTRAINT team_transfer_rebuild_documents_space_generation_check CHECK ((space_generation > 0)),
    CONSTRAINT team_transfer_rebuild_documents_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'started'::text, 'complete'::text, 'ambiguous'::text])))
);

ALTER TABLE ONLY public.team_transfer_rebuild_documents FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_rebuild_history (
    job_id uuid NOT NULL,
    document_id uuid NOT NULL,
    copy_id text NOT NULL,
    space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    consent_version text NOT NULL,
    document_ciphertext text NOT NULL,
    vector_ciphertext text NOT NULL,
    CONSTRAINT team_transfer_rebuild_history_consent_version_check CHECK ((length(consent_version) = ANY (ARRAY[0, 64]))),
    CONSTRAINT team_transfer_rebuild_history_copy_id_check CHECK ((length(copy_id) = 64)),
    CONSTRAINT team_transfer_rebuild_history_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.team_transfer_rebuild_history FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_record_copies (
    job_id uuid NOT NULL,
    copy_id text NOT NULL,
    section integer NOT NULL,
    current_key_hash text NOT NULL,
    space_id uuid,
    space_generation bigint NOT NULL,
    state text NOT NULL,
    CONSTRAINT team_transfer_record_copies_copy_id_check CHECK ((length(copy_id) = 64)),
    CONSTRAINT team_transfer_record_copies_current_key_hash_check CHECK ((length(current_key_hash) = 64)),
    CONSTRAINT team_transfer_record_copies_section_check CHECK ((section >= 0)),
    CONSTRAINT team_transfer_record_copies_space_generation_check CHECK ((space_generation >= 0)),
    CONSTRAINT team_transfer_record_copies_state_check CHECK ((state = ANY (ARRAY['staged'::text, 'retained'::text, 'active'::text, 'disposal_pending'::text, 'disposed'::text, 'held'::text])))
);

ALTER TABLE ONLY public.team_transfer_record_copies FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_reviews (
    id uuid NOT NULL,
    pairing_id uuid NOT NULL,
    version text NOT NULL,
    actor_reference text NOT NULL,
    body jsonb NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    superseded boolean DEFAULT false NOT NULL,
    consumed_by uuid,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_reviews_body_check CHECK ((jsonb_typeof(body) = 'object'::text)),
    CONSTRAINT team_transfer_reviews_version_check CHECK ((length(version) = 64))
);

ALTER TABLE ONLY public.team_transfer_reviews FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_snapshot_cursors (
    job_id uuid NOT NULL,
    snapshot_id uuid NOT NULL,
    section integer DEFAULT 0 NOT NULL,
    cursor jsonb DEFAULT '[]'::jsonb NOT NULL,
    record_key jsonb,
    record_offset bigint DEFAULT 0 NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    rows bigint DEFAULT 0 NOT NULL,
    bytes bigint DEFAULT 0 NOT NULL,
    complete boolean DEFAULT false NOT NULL
);

ALTER TABLE ONLY public.team_transfer_snapshot_cursors FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_start_receipts (
    actor_reference text NOT NULL,
    operation_id uuid NOT NULL,
    review_id uuid NOT NULL,
    request_hash text NOT NULL,
    job_id uuid NOT NULL,
    CONSTRAINT team_transfer_start_receipts_request_hash_check CHECK ((length(request_hash) = 64))
);

ALTER TABLE ONLY public.team_transfer_start_receipts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.team_transfer_validated_rows (
    job_id uuid NOT NULL,
    copy_id text NOT NULL,
    section integer NOT NULL,
    row_key jsonb NOT NULL,
    digest text NOT NULL,
    bytes bigint NOT NULL,
    CONSTRAINT team_transfer_validated_rows_bytes_check CHECK ((bytes > 0)),
    CONSTRAINT team_transfer_validated_rows_copy_id_check CHECK ((length(copy_id) = 64)),
    CONSTRAINT team_transfer_validated_rows_digest_check CHECK ((length(digest) = 64)),
    CONSTRAINT team_transfer_validated_rows_row_key_check CHECK ((jsonb_typeof(row_key) = 'object'::text)),
    CONSTRAINT team_transfer_validated_rows_section_check CHECK ((section >= 0))
);

ALTER TABLE ONLY public.team_transfer_validated_rows FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_draft_payloads (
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
    CONSTRAINT topic_draft_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 2097152))),
    CONSTRAINT topic_draft_payloads_container_check CHECK ((container = ANY (ARRAY['edit'::text, 'change'::text]))),
    CONSTRAINT topic_draft_payloads_format_version_check CHECK ((format_version = 1)),
    CONSTRAINT topic_draft_payloads_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 63)))
);

ALTER TABLE ONLY public.topic_draft_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.topic_membership_draft_payloads (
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
    CONSTRAINT topic_membership_draft_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 2097152))),
    CONSTRAINT topic_membership_draft_payloads_container_check CHECK ((container = ANY (ARRAY['edit'::text, 'change'::text]))),
    CONSTRAINT topic_membership_draft_payloads_format_version_check CHECK ((format_version = 1)),
    CONSTRAINT topic_membership_draft_payloads_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 63)))
);

ALTER TABLE ONLY public.topic_membership_draft_payloads FORCE ROW LEVEL SECURITY;

CREATE VIEW public.topic_all_draft_payloads WITH (security_invoker='true') AS
 SELECT topic_draft_payloads.team_id,
    topic_draft_payloads.shared_space_id,
    topic_draft_payloads.space_generation,
    topic_draft_payloads.owner_profile_id,
    topic_draft_payloads.draft_id,
    topic_draft_payloads.version,
    topic_draft_payloads.container,
    topic_draft_payloads.ordinal,
    topic_draft_payloads.format_version,
    topic_draft_payloads.body,
    'topic'::text AS kind
   FROM public.topic_draft_payloads
UNION ALL
 SELECT topic_membership_draft_payloads.team_id,
    topic_membership_draft_payloads.shared_space_id,
    topic_membership_draft_payloads.space_generation,
    topic_membership_draft_payloads.owner_profile_id,
    topic_membership_draft_payloads.draft_id,
    topic_membership_draft_payloads.version,
    topic_membership_draft_payloads.container,
    topic_membership_draft_payloads.ordinal,
    topic_membership_draft_payloads.format_version,
    topic_membership_draft_payloads.body,
    'assignment'::text AS kind
   FROM public.topic_membership_draft_payloads
UNION ALL
 SELECT evidence_equivalence_draft_payloads.team_id,
    evidence_equivalence_draft_payloads.shared_space_id,
    evidence_equivalence_draft_payloads.space_generation,
    evidence_equivalence_draft_payloads.owner_profile_id,
    evidence_equivalence_draft_payloads.draft_id,
    evidence_equivalence_draft_payloads.version,
    evidence_equivalence_draft_payloads.container,
    evidence_equivalence_draft_payloads.ordinal,
    evidence_equivalence_draft_payloads.format_version,
    evidence_equivalence_draft_payloads.body,
    'evidence_group'::text AS kind
   FROM public.evidence_equivalence_draft_payloads
UNION ALL
 SELECT historical_topic_override_draft_payloads.team_id,
    historical_topic_override_draft_payloads.shared_space_id,
    historical_topic_override_draft_payloads.space_generation,
    historical_topic_override_draft_payloads.owner_profile_id,
    historical_topic_override_draft_payloads.draft_id,
    historical_topic_override_draft_payloads.version,
    historical_topic_override_draft_payloads.container,
    historical_topic_override_draft_payloads.ordinal,
    historical_topic_override_draft_payloads.format_version,
    historical_topic_override_draft_payloads.body,
    'override'::text AS kind
   FROM public.historical_topic_override_draft_payloads;
