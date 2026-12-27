CREATE TABLE public.team_transfer_fences (
    team_id uuid NOT NULL,
    job_id uuid NOT NULL,
    direction text NOT NULL,
    state text NOT NULL,
    invalidated boolean DEFAULT false NOT NULL,
    invalidation_reason text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT team_transfer_fences_direction_check CHECK ((direction = ANY (ARRAY['source'::text, 'destination'::text]))),
    CONSTRAINT team_transfer_fences_state_check CHECK ((state = ANY (ARRAY['paused'::text, 'staging'::text, 'released'::text, 'active'::text, 'aborted'::text])))
);

ALTER TABLE ONLY public.team_transfer_fences FORCE ROW LEVEL SECURITY;

CREATE TABLE public.teams (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name character varying(100) NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    config jsonb DEFAULT '{}'::jsonb NOT NULL,
    status character varying(20) DEFAULT 'active'::character varying NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    config_version bigint DEFAULT 1 NOT NULL,
    directory_connector_id uuid,
    directory_group_id uuid,
    directory_managed boolean DEFAULT false NOT NULL,
    CONSTRAINT teams_config_version_check CHECK ((config_version >= 1)),
    CONSTRAINT teams_directory_managed_shape_check CHECK ((((NOT directory_managed) AND (directory_connector_id IS NULL) AND (directory_group_id IS NULL)) OR (directory_managed AND (directory_connector_id IS NOT NULL) AND (directory_group_id IS NOT NULL)))),
    CONSTRAINT teams_status_check CHECK ((status IN ('active', 'archived', 'deleted')))
);

ALTER TABLE ONLY public.teams FORCE ROW LEVEL SECURITY;

CREATE VIEW public.heading_maintenance_items WITH (security_invoker='true') AS
 SELECT i.team_id,
    i.source_item_id,
    h.status,
    h.checked_at,
    h.retry_at,
    h.attempts,
    ((h.policy_version IS DISTINCT FROM 'remember.heading.v1'::text) OR (h.original_hash IS DISTINCT FROM i.content_hash)) AS invalid_decision,
    ((h.status = 'ready'::text) AND (h.vector_count <> ( SELECT count(*) AS count
           FROM (((public.recall_heading_vectors v
             JOIN public.evidence_occurrences o ON (((o.team_id = v.team_id) AND (o.occurrence_id = v.occurrence_id) AND (o.canonical_fragment_id = v.fragment_id) AND (v.input_hash = public.dense_mem_heading_input_hash(h.heading, o.content)) AND (NOT (EXISTS ( SELECT
                   FROM public.evidence_occurrences x
                  WHERE ((x.team_id = v.team_id) AND (x.canonical_fragment_id = v.fragment_id) AND (x.occurrence_id <> v.occurrence_id))))))))
             JOIN public.search_documents d ON (((d.team_id = v.team_id) AND (d.source_kind = 'evidence'::text) AND (d.source_id = v.fragment_id) AND (d.search_state = 'current'::text) AND (d.document_version = v.document_version) AND (d.document_hash = v.document_hash) AND (d.embedding_contract_id = v.embedding_contract_id) AND (d.embedding_dimensions = v.embedding_dimensions))))
             JOIN public.search_index_generations g ON (((g.search_index_generation_id = v.search_index_generation_id) AND (g.embedding_contract_id = v.embedding_contract_id) AND (g.activation_state = 'active'::text))))
          WHERE ((v.team_id = h.team_id) AND (v.decision_id = h.decision_id) AND (v.source_item_id = h.source_item_id))))) AS needs_repair
   FROM ((((((public.remember_submitted_items i
     JOIN public.teams t ON (((t.id = i.team_id) AND ((t.status)::text = 'active'::text) AND (t.deleted_at IS NULL))))
     JOIN public.memory_spaces s ON (((s.team_id = i.team_id) AND (s.id = i.space_id) AND (s.generation = i.space_generation) AND (s.lifecycle_state = 'active'::text) AND (NOT s.migration_archive))))
     JOIN public.ownership_aliases owner ON (((owner.team_id = i.team_id) AND (owner.legacy_owner_id = i.owner_profile_id))))
     JOIN public.team_memberships m ON (((m.team_id = i.team_id) AND (m.actor_identity_id = owner.canonical_identity_id) AND (m.status = 'active'::text) AND (NOT m.transfer_access_denied) AND (m.sso_entitlement_status <> 'denied'::text))))
     JOIN public.actor_identities a ON (((a.id = m.actor_identity_id) AND a.active)))
     LEFT JOIN public.remember_headings h ON (((h.team_id = i.team_id) AND (h.source_item_id = i.source_item_id))))
  WHERE ((((s.kind = 'private'::text) AND (s.owner_membership_id = m.id) AND ('read'::text = ANY (m.maximum_grants))) OR ((s.kind = 'team_shared'::text) AND ('write'::text = ANY (m.maximum_grants)))) AND ((m.sso_provider_id IS NULL) OR (EXISTS ( SELECT
           FROM public.sso_providers sp
          WHERE ((sp.id = m.sso_provider_id) AND sp.enabled AND (sp.retired_at IS NULL) AND (m.sso_entitlement_status = 'active'::text))))) AND (NOT (EXISTS ( SELECT
           FROM public.team_transfer_fences f
          WHERE ((f.team_id = i.team_id) AND (f.state <> 'aborted'::text) AND ((f.state <> 'active'::text) OR (h.local_heading_intake IS NOT TRUE)))))) AND (EXISTS ( SELECT
           FROM public.remember_item_partitions p
          WHERE ((p.team_id = i.team_id) AND (p.source_item_id = i.source_item_id) AND (p.partition_index = 1)))) AND (current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE TABLE public.historical_organization_assessments (
    team_id uuid CONSTRAINT historical_organization_assessments_team_id_not_null NOT NULL,
    shared_space_id uuid CONSTRAINT historical_organization_assessments_shared_space_id_not_null NOT NULL,
    space_generation bigint CONSTRAINT historical_organization_assessments_space_generation_not_null NOT NULL,
    operation_key text CONSTRAINT historical_organization_assessments_operation_key_not_null NOT NULL,
    assessment_id uuid CONSTRAINT historical_organization_assessments_assessment_id_not_null NOT NULL,
    input_hash text CONSTRAINT historical_organization_assessments_input_hash_not_null NOT NULL,
    batch_hash text CONSTRAINT historical_organization_assessments_batch_hash_not_null NOT NULL,
    body jsonb CONSTRAINT historical_organization_assessments_body_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT historical_organization_assessments_created_at_not_null NOT NULL,
    CONSTRAINT historical_organization_assessments_batch_hash_check CHECK ((batch_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT historical_organization_assessments_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 1048576))),
    CONSTRAINT historical_organization_assessments_check CHECK ((shared_space_id = public.dense_mem_team_shared_space(team_id))),
    CONSTRAINT historical_organization_assessments_input_hash_check CHECK ((input_hash ~ '^sha256:[0-9a-f]{64}$'::text)),
    CONSTRAINT historical_organization_assessments_operation_key_check CHECK (((length(operation_key) >= 1) AND (length(operation_key) <= 128))),
    CONSTRAINT historical_organization_assessments_space_generation_check CHECK ((space_generation > 0))
);

ALTER TABLE ONLY public.historical_organization_assessments FORCE ROW LEVEL SECURITY;

CREATE TABLE public.historical_topic_marker_dispositions (
    team_id uuid NOT NULL,
    shared_space_id uuid NOT NULL,
    space_generation bigint NOT NULL,
    anchor_id text NOT NULL,
    reason text NOT NULL,
    original_marker jsonb NOT NULL,
    CONSTRAINT historical_topic_marker_dispositions_original_marker_check CHECK ((jsonb_typeof(original_marker) = 'object'::text)),
    CONSTRAINT historical_topic_marker_dispositions_reason_check CHECK ((reason = ANY (ARRAY['translated_active_topic'::text, 'retired_vocabulary'::text])))
);

ALTER TABLE ONLY public.historical_topic_marker_dispositions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.historical_topic_override_draft_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid CONSTRAINT historical_topic_override_draft_payloads_shared_space__66169463 NOT NULL,
    space_generation bigint CONSTRAINT historical_topic_override_draft_payloads_space_generat_7e87a4c4 NOT NULL,
    owner_profile_id uuid CONSTRAINT historical_topic_override_draft_payloads_owner_profile_eea800c9 NOT NULL,
    draft_id uuid NOT NULL,
    version bigint NOT NULL,
    container text NOT NULL,
    ordinal integer NOT NULL,
    format_version smallint DEFAULT 1 CONSTRAINT historical_topic_override_draft_payloads_format_versio_d636318d NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT historical_topic_override_draft_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND (octet_length((body)::text) <= 2097152))),
    CONSTRAINT historical_topic_override_draft_payloads_container_check CHECK ((container = ANY (ARRAY['edit'::text, 'change'::text]))),
    CONSTRAINT historical_topic_override_draft_payloads_format_version_check CHECK ((format_version = 1)),
    CONSTRAINT historical_topic_override_draft_payloads_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 63)))
);

ALTER TABLE ONLY public.historical_topic_override_draft_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.historical_topic_override_revision_payloads (
    team_id uuid NOT NULL,
    shared_space_id uuid CONSTRAINT historical_topic_override_revision_payloads_shared_spa_99367ab6 NOT NULL,
    space_generation bigint CONSTRAINT historical_topic_override_revision_payloads_space_gene_96123c2e NOT NULL,
    record_id uuid NOT NULL,
    version bigint NOT NULL,
    format_version smallint DEFAULT 1 CONSTRAINT historical_topic_override_revision_payloads_format_ver_58d5566e NOT NULL,
    body jsonb NOT NULL,
    CONSTRAINT historical_topic_override_revision_payloads_body_check CHECK (((jsonb_typeof(body) = 'object'::text) AND ((body ->> 'kind'::text) = 'override'::text) AND (octet_length((body)::text) <= 65536))),
    CONSTRAINT historical_topic_override_revision_payloads_format_ver_1ce71432 CHECK ((format_version = 1))
);

ALTER TABLE ONLY public.historical_topic_override_revision_payloads FORCE ROW LEVEL SECURITY;

CREATE TABLE public.identity_external_links (
    identity_id uuid NOT NULL,
    provider text NOT NULL,
    external_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT identity_external_links_external_id_check CHECK (((char_length(external_id) >= 1) AND (char_length(external_id) <= 512))),
    CONSTRAINT identity_external_links_provider_check CHECK (((char_length(provider) >= 1) AND (char_length(provider) <= 128)))
);

ALTER TABLE ONLY public.identity_external_links FORCE ROW LEVEL SECURITY;

CREATE TABLE public.knowledge_ingests (
    team_id uuid NOT NULL,
    ingest_id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_profile_id uuid NOT NULL,
    idempotency_key text DEFAULT ''::text NOT NULL,
    request_hash text DEFAULT ''::text NOT NULL,
    source_summary text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'queued'::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    space_id uuid NOT NULL,
    space_generation bigint,
    CONSTRAINT knowledge_ingests_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT knowledge_ingests_status_check CHECK ((status = ANY (ARRAY['queued'::text, 'guarded'::text, 'quarantined'::text, 'processing'::text, 'completed'::text, 'rejected'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.knowledge_ingests FORCE ROW LEVEL SECURITY;

CREATE TABLE public.membership_grants (
    membership_id uuid NOT NULL,
    grant_name text NOT NULL,
    source text DEFAULT 'legacy_scope'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT membership_grants_grant_name_check CHECK (((char_length(grant_name) >= 1) AND (char_length(grant_name) <= 128))),
    CONSTRAINT membership_grants_source_check CHECK ((source = ANY (ARRAY['legacy_scope'::text, 'explicit'::text, 'system'::text])))
);

ALTER TABLE ONLY public.membership_grants FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_access_tokens (
    token_hash text NOT NULL,
    grant_id uuid NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.oauth_access_tokens FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_auth_requests (
    request_hash text NOT NULL,
    browser_binding_hash text NOT NULL,
    csrf_hash text DEFAULT ''::text NOT NULL,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    state text DEFAULT ''::text NOT NULL,
    code_challenge text NOT NULL,
    code_challenge_method text NOT NULL,
    resource text NOT NULL,
    requested_team_id uuid,
    requested_scopes text[] DEFAULT ARRAY[]::text[] NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT oauth_auth_requests_code_challenge_method_check CHECK ((code_challenge_method = 'S256'::text))
);

ALTER TABLE ONLY public.oauth_auth_requests FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_authorization_codes (
    code_hash text NOT NULL,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    code_challenge text NOT NULL,
    code_challenge_method text NOT NULL,
    auth_source text NOT NULL,
    team_id uuid NOT NULL,
    identity_id uuid NOT NULL,
    membership_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    credential_id uuid,
    credential_key_fingerprint text DEFAULT ''::text NOT NULL,
    sso_provider_id uuid,
    resource text NOT NULL,
    scopes text[] NOT NULL,
    issued_grant_id uuid,
    used_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT oauth_authorization_codes_auth_source_check CHECK ((auth_source = ANY (ARRAY['team_key'::text, 'sso'::text]))),
    CONSTRAINT oauth_authorization_codes_auth_source_shape CHECK ((((auth_source = 'team_key'::text) AND (credential_id IS NOT NULL) AND (credential_key_fingerprint <> ''::text) AND (sso_provider_id IS NULL)) OR ((auth_source = 'sso'::text) AND (sso_provider_id IS NOT NULL) AND (credential_id IS NULL) AND (credential_key_fingerprint = ''::text)))),
    CONSTRAINT oauth_authorization_codes_code_challenge_method_check CHECK ((code_challenge_method = 'S256'::text)),
    CONSTRAINT oauth_authorization_codes_scopes_check CHECK ((cardinality(scopes) > 0))
);

ALTER TABLE ONLY public.oauth_authorization_codes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_clients (
    client_id text NOT NULL,
    registration_kind text NOT NULL,
    client_name text DEFAULT ''::text NOT NULL,
    redirect_uris text[] NOT NULL,
    grant_types text[] DEFAULT ARRAY['authorization_code'::text, 'refresh_token'::text] NOT NULL,
    response_types text[] DEFAULT ARRAY['code'::text] NOT NULL,
    token_endpoint_auth_method text DEFAULT 'none'::text NOT NULL,
    scope text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    metadata_etag text DEFAULT ''::text NOT NULL,
    metadata_expires_at timestamp with time zone,
    last_used_at timestamp with time zone,
    expires_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT oauth_clients_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT oauth_clients_redirect_uris_check CHECK (((cardinality(redirect_uris) >= 1) AND (cardinality(redirect_uris) <= 32))),
    CONSTRAINT oauth_clients_registration_kind_check CHECK ((registration_kind = ANY (ARRAY['dcr'::text, 'cimd'::text]))),
    CONSTRAINT oauth_clients_token_endpoint_auth_method_check CHECK ((token_endpoint_auth_method = 'none'::text))
);

ALTER TABLE ONLY public.oauth_clients FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_grants (
    id uuid NOT NULL,
    client_id text NOT NULL,
    auth_source text NOT NULL,
    team_id uuid NOT NULL,
    identity_id uuid NOT NULL,
    membership_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    credential_id uuid,
    credential_key_fingerprint text DEFAULT ''::text NOT NULL,
    sso_provider_id uuid,
    resource text NOT NULL,
    scopes text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    revoked_reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT oauth_grants_auth_source_check CHECK ((auth_source = ANY (ARRAY['team_key'::text, 'sso'::text]))),
    CONSTRAINT oauth_grants_auth_source_shape CHECK ((((auth_source = 'team_key'::text) AND (credential_id IS NOT NULL) AND (credential_key_fingerprint <> ''::text) AND (sso_provider_id IS NULL)) OR ((auth_source = 'sso'::text) AND (sso_provider_id IS NOT NULL) AND (credential_id IS NULL) AND (credential_key_fingerprint = ''::text)))),
    CONSTRAINT oauth_grants_scopes_check CHECK ((cardinality(scopes) > 0))
);

ALTER TABLE ONLY public.oauth_grants FORCE ROW LEVEL SECURITY;

CREATE TABLE public.oauth_refresh_tokens (
    id uuid NOT NULL,
    token_hash text NOT NULL,
    grant_id uuid NOT NULL,
    parent_token_id uuid,
    replaced_by_token_id uuid,
    used_at timestamp with time zone,
    revoked_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.oauth_refresh_tokens FORCE ROW LEVEL SECURITY;

CREATE TABLE public.operation_logs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    "timestamp" timestamp with time zone DEFAULT now() NOT NULL,
    severity character varying(16) NOT NULL,
    severity_rank smallint NOT NULL,
    message text NOT NULL,
    source text DEFAULT ''::text NOT NULL,
    team_id uuid,
    profile_id uuid,
    correlation_id text DEFAULT ''::text NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    attrs jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    invocation_id text,
    reference_type text,
    reference_id text
)
PARTITION BY RANGE ("timestamp");

ALTER TABLE ONLY public.operation_logs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_erased_operations (
    team_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    operation_kind text NOT NULL,
    key_hash text NOT NULL,
    erased_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT private_memory_erased_operations_operation_kind_check CHECK ((operation_kind = ANY (ARRAY['remember'::text, 'session'::text])))
);

ALTER TABLE ONLY public.private_memory_erased_operations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_erasure_idempotency_keys (
    idempotency_scope_hash text CONSTRAINT private_memory_erasure_idempote_idempotency_scope_hash_not_null NOT NULL,
    request_hash text NOT NULL,
    operation_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT private_memory_erasure_idempotency_idempotency_scope_hash_check CHECK ((length(idempotency_scope_hash) = 64)),
    CONSTRAINT private_memory_erasure_idempotency_keys_request_hash_check CHECK ((length(request_hash) = 64))
);

ALTER TABLE ONLY public.private_memory_erasure_idempotency_keys FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_erasure_operations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    team_id uuid NOT NULL,
    space_id uuid,
    space_kind text,
    target_credential_id uuid,
    action text NOT NULL,
    actor_class text NOT NULL,
    reason_code text NOT NULL,
    target_generation bigint,
    retire_space boolean DEFAULT false NOT NULL,
    idempotency_scope_hash text CONSTRAINT private_memory_erasure_operatio_idempotency_scope_hash_not_null NOT NULL,
    request_hash text NOT NULL,
    status text DEFAULT 'queued'::text NOT NULL,
    manifest_position integer DEFAULT 0 NOT NULL,
    deleted_counts jsonb DEFAULT '{}'::jsonb NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    fence bigint DEFAULT 0 NOT NULL,
    worker_id text DEFAULT ''::text NOT NULL,
    lease_until timestamp with time zone,
    next_attempt_at timestamp with time zone,
    last_error_code text DEFAULT ''::text NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    completed_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    legacy_source_space_id uuid,
    CONSTRAINT private_memory_erasure_operations_action_check CHECK ((action = ANY (ARRAY['erase_private'::text, 'erase_profile_private'::text, 'erase_credential_private'::text, 'retire_credential'::text, 'retention_purge'::text]))),
    CONSTRAINT private_memory_erasure_operations_actor_class_check CHECK ((actor_class = ANY (ARRAY['owner_sso'::text, 'owner_credential'::text, 'control'::text, 'retention'::text]))),
    CONSTRAINT private_memory_erasure_operations_attempt_count_check CHECK ((attempt_count >= 0)),
    CONSTRAINT private_memory_erasure_operations_deleted_counts_check CHECK ((jsonb_typeof(deleted_counts) = 'object'::text)),
    CONSTRAINT private_memory_erasure_operations_fence_check CHECK ((fence >= 0)),
    CONSTRAINT private_memory_erasure_operations_idempotency_scope_hash_check CHECK ((length(idempotency_scope_hash) = 64)),
    CONSTRAINT private_memory_erasure_operations_manifest_position_check CHECK ((manifest_position >= 0)),
    CONSTRAINT private_memory_erasure_operations_reason_code_check CHECK ((reason_code ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'::text)),
    CONSTRAINT private_memory_erasure_operations_request_hash_check CHECK ((length(request_hash) = 64)),
    CONSTRAINT private_memory_erasure_operations_space_kind_check CHECK ((space_kind = ANY (ARRAY['private'::text, 'profile_private'::text, 'credential_private'::text]))),
    CONSTRAINT private_memory_erasure_operations_status_check CHECK ((status = ANY (ARRAY['queued'::text, 'processing'::text, 'completed'::text, 'failed'::text]))),
    CONSTRAINT private_memory_erasure_operations_target_generation_check CHECK ((target_generation > 0)),
    CONSTRAINT private_memory_erasure_target_shape CHECK ((((space_id IS NOT NULL) AND (space_kind IS NOT NULL) AND (target_generation IS NOT NULL)) OR ((space_id IS NULL) AND (space_kind IS NULL) AND (target_generation IS NULL) AND (action = 'retire_credential'::text))))
);

ALTER TABLE ONLY public.private_memory_erasure_operations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_legal_holds (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    team_id uuid NOT NULL,
    space_id uuid NOT NULL,
    reason_code text NOT NULL,
    actor_class text NOT NULL,
    placed_at timestamp with time zone DEFAULT now() NOT NULL,
    released_at timestamp with time zone,
    CONSTRAINT private_memory_legal_holds_actor_class_check CHECK ((actor_class = 'control'::text)),
    CONSTRAINT private_memory_legal_holds_reason_code_check CHECK ((reason_code ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'::text))
);

ALTER TABLE ONLY public.private_memory_legal_holds FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_migration_constraints (
    table_name text NOT NULL,
    constraint_name text NOT NULL,
    definition text NOT NULL
);

ALTER TABLE ONLY public.private_memory_migration_constraints FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_migration_records (
    record_id uuid NOT NULL,
    team_id uuid NOT NULL,
    source_table text NOT NULL,
    source_key jsonb NOT NULL,
    source_space_id uuid NOT NULL,
    source_generation bigint NOT NULL,
    original_membership_ids uuid[] CONSTRAINT private_memory_migration_recor_original_membership_ids_not_null NOT NULL,
    destination_space_id uuid NOT NULL,
    destination_generation bigint CONSTRAINT private_memory_migration_record_destination_generation_not_null NOT NULL,
    destination_key jsonb NOT NULL,
    destination_membership_id uuid,
    replacements jsonb DEFAULT '{}'::jsonb NOT NULL,
    supporting_copy boolean NOT NULL,
    sealed boolean NOT NULL,
    completed boolean DEFAULT false NOT NULL,
    projection_rebuilt boolean DEFAULT false NOT NULL,
    purged_at timestamp with time zone,
    CONSTRAINT private_memory_migration_records_destination_generation_check CHECK ((destination_generation > 0)),
    CONSTRAINT private_memory_migration_records_destination_key_check CHECK ((jsonb_typeof(destination_key) = 'array'::text)),
    CONSTRAINT private_memory_migration_records_source_generation_check CHECK ((source_generation > 0)),
    CONSTRAINT private_memory_migration_records_source_key_check CHECK ((jsonb_typeof(source_key) = 'array'::text))
);

ALTER TABLE ONLY public.private_memory_migration_records FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_migration_state (
    singleton boolean DEFAULT true NOT NULL,
    planner_version text NOT NULL,
    source_fingerprint text,
    phase text NOT NULL,
    report jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT private_memory_migration_state_phase_check CHECK ((phase = ANY (ARRAY['pending'::text, 'planned'::text, 'copying'::text, 'moving'::text, 'rebuilding'::text, 'ready'::text, 'complete'::text]))),
    CONSTRAINT private_memory_migration_state_singleton_check CHECK (singleton)
);

ALTER TABLE ONLY public.private_memory_migration_state FORCE ROW LEVEL SECURITY;

CREATE TABLE public.private_memory_retention_runs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_class text NOT NULL,
    idempotency_scope_hash text NOT NULL,
    request_hash text NOT NULL,
    cutoff timestamp with time zone NOT NULL,
    retention_days integer NOT NULL,
    queued_count integer DEFAULT 0 NOT NULL,
    status text NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT private_memory_retention_runs_actor_class_check CHECK ((actor_class = ANY (ARRAY['control'::text, 'retention'::text]))),
    CONSTRAINT private_memory_retention_runs_idempotency_scope_hash_check CHECK ((length(idempotency_scope_hash) = 64)),
    CONSTRAINT private_memory_retention_runs_queued_count_check CHECK ((queued_count >= 0)),
    CONSTRAINT private_memory_retention_runs_request_hash_check CHECK ((length(request_hash) = 64)),
    CONSTRAINT private_memory_retention_runs_retention_days_check CHECK ((retention_days > 0)),
    CONSTRAINT private_memory_retention_runs_status_check CHECK ((status = 'completed'::text))
);

ALTER TABLE ONLY public.private_memory_retention_runs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.recall_feedback_events (
    recall_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    feedback_at timestamp with time zone,
    team_id uuid,
    profile_id uuid,
    key_id uuid,
    auth_method text DEFAULT ''::text NOT NULL,
    tool_name text DEFAULT 'recall_memory'::text NOT NULL,
    query text DEFAULT ''::text NOT NULL,
    tool_args jsonb DEFAULT '{}'::jsonb NOT NULL,
    result_count integer DEFAULT 0 NOT NULL,
    snapshot_state text DEFAULT 'captured'::text NOT NULL,
    used boolean,
    answer_supported boolean,
    quality text DEFAULT ''::text NOT NULL,
    missing_context boolean,
    irrelevant boolean,
    failure_reason text DEFAULT ''::text NOT NULL,
    expected_context text DEFAULT ''::text NOT NULL,
    irrelevant_result_refs jsonb DEFAULT '[]'::jsonb NOT NULL,
    feedback_comment text DEFAULT ''::text NOT NULL,
    contract_version text DEFAULT ''::text NOT NULL,
    ranking_profile_version text DEFAULT ''::text NOT NULL,
    embedding_contract_version text DEFAULT ''::text NOT NULL,
    search_index_profile_version text DEFAULT ''::text NOT NULL,
    search_state text DEFAULT ''::text NOT NULL,
    degradation jsonb DEFAULT '{}'::jsonb NOT NULL,
    snapshot_metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    space_id uuid,
    space_generation bigint,
    CONSTRAINT feedback_metadata_has_no_rerank_result CHECK ((NOT (snapshot_metadata ? 'decision_stages'::text))),
    CONSTRAINT recall_feedback_events_degradation_object_check CHECK ((jsonb_typeof(degradation) = 'object'::text)),
    CONSTRAINT recall_feedback_events_expected_context_length_check CHECK ((char_length(expected_context) <= 1000)),
    CONSTRAINT recall_feedback_events_failure_reason_length_check CHECK ((char_length(failure_reason) <= 1000)),
    CONSTRAINT recall_feedback_events_feedback_comment_length_check CHECK ((char_length(feedback_comment) <= 1000)),
    CONSTRAINT recall_feedback_events_irrelevant_result_refs_array_check CHECK (
CASE
    WHEN (jsonb_typeof(irrelevant_result_refs) = 'array'::text) THEN (jsonb_array_length(irrelevant_result_refs) <= 20)
    ELSE false
END),
    CONSTRAINT recall_feedback_events_quality_check CHECK ((quality = ANY (ARRAY[''::text, 'high'::text, 'medium'::text, 'low'::text]))),
    CONSTRAINT recall_feedback_events_result_count_check CHECK ((result_count >= 0)),
    CONSTRAINT recall_feedback_events_snapshot_metadata_object_check CHECK ((jsonb_typeof(snapshot_metadata) = 'object'::text)),
    CONSTRAINT recall_feedback_events_snapshot_state_check CHECK ((snapshot_state = ANY (ARRAY['captured'::text, 'feedback_only'::text])))
);

ALTER TABLE ONLY public.recall_feedback_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.recall_outcomes (
    recall_id text NOT NULL,
    result_refs jsonb NOT NULL,
    method text NOT NULL,
    CONSTRAINT recall_outcomes_method_check CHECK (((length(method) >= 1) AND (length(method) <= 128))),
    CONSTRAINT recall_outcomes_result_refs_check CHECK ((jsonb_typeof(result_refs) = 'array'::text))
);

ALTER TABLE ONLY public.recall_outcomes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.recall_rerank_outcomes (
    recall_id text NOT NULL,
    decision_stages jsonb NOT NULL,
    method text NOT NULL,
    CONSTRAINT recall_rerank_outcomes_decision_stages_check CHECK ((jsonb_typeof(decision_stages) = ANY (ARRAY['array'::text, 'null'::text]))),
    CONSTRAINT recall_rerank_outcomes_method_check CHECK (((length(method) >= 1) AND (length(method) <= 128)))
);

ALTER TABLE ONLY public.recall_rerank_outcomes FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_attempt_diagnostics (
    team_id uuid NOT NULL,
    diagnostic_id uuid DEFAULT gen_random_uuid() NOT NULL,
    attempt_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    sequence_no integer NOT NULL,
    kind text NOT NULL,
    component text DEFAULT ''::text NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    request_bytes bytea DEFAULT '\x'::bytea NOT NULL,
    response_bytes bytea DEFAULT '\x'::bytea NOT NULL,
    request_content_type text DEFAULT ''::text NOT NULL,
    response_content_type text DEFAULT ''::text NOT NULL,
    status_code integer DEFAULT 0 NOT NULL,
    outcome text DEFAULT 'captured'::text NOT NULL,
    capture_state text DEFAULT 'captured'::text NOT NULL,
    captured_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    retained_by_legal_hold boolean DEFAULT false NOT NULL,
    space_id uuid,
    space_generation bigint,
    CONSTRAINT remember_attempt_diagnostics_body_size_check CHECK (((octet_length(request_bytes) <= 16777216) AND (octet_length(response_bytes) <= 16777216))),
    CONSTRAINT remember_attempt_diagnostics_capture_state_check CHECK ((capture_state = ANY (ARRAY['captured'::text, 'truncated'::text, 'not_captured'::text, 'hash_only'::text, 'provider_not_called'::text, 'no_response'::text, 'interrupted'::text, 'not_delivered'::text, 'unavailable'::text]))),
    CONSTRAINT remember_attempt_diagnostics_expiry_check CHECK (((expires_at >= captured_at) AND (expires_at <= (captured_at + '7 days'::interval)))),
    CONSTRAINT remember_attempt_diagnostics_kind_check CHECK ((kind = ANY (ARRAY['original_request'::text, 'provider_exchange'::text, 'caller_response'::text])))
);

ALTER TABLE ONLY public.remember_attempt_diagnostics FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_attempt_events (
    team_id uuid NOT NULL,
    event_id uuid DEFAULT gen_random_uuid() NOT NULL,
    attempt_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    sequence_no integer NOT NULL,
    phase text NOT NULL,
    event_kind text NOT NULL,
    outcome text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    space_id uuid,
    space_generation bigint,
    CONSTRAINT remember_attempt_events_kind_check CHECK (((char_length(btrim(event_kind)) >= 1) AND (char_length(btrim(event_kind)) <= 96))),
    CONSTRAINT remember_attempt_events_metadata_check CHECK (((jsonb_typeof(metadata) = 'object'::text) AND (pg_column_size(metadata) <= 16384))),
    CONSTRAINT remember_attempt_events_outcome_check CHECK ((char_length(outcome) <= 64)),
    CONSTRAINT remember_attempt_events_phase_check CHECK (((char_length(btrim(phase)) >= 1) AND (char_length(btrim(phase)) <= 64))),
    CONSTRAINT remember_attempt_events_sequence_check CHECK ((sequence_no >= 1))
);

ALTER TABLE ONLY public.remember_attempt_events FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_attempts (
    team_id uuid NOT NULL,
    attempt_id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid,
    space_generation bigint,
    idempotency_key text NOT NULL,
    request_hash text NOT NULL,
    contract_version text NOT NULL,
    submission_kind text DEFAULT 'remember'::text NOT NULL,
    outcome text NOT NULL,
    failed_phase text DEFAULT ''::text NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    correlation_id text DEFAULT ''::text NOT NULL,
    public_result jsonb DEFAULT '{}'::jsonb NOT NULL,
    canonical_attempt_id uuid,
    evidence_count integer DEFAULT 0 NOT NULL,
    document_count integer DEFAULT 0 NOT NULL,
    assessor_turns integer DEFAULT 0 NOT NULL,
    duration_ms bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    expires_at timestamp with time zone,
    retryable boolean,
    CONSTRAINT remember_attempts_counts_check CHECK (((evidence_count >= 0) AND (document_count >= 0) AND (assessor_turns >= 0) AND (duration_ms >= 0))),
    CONSTRAINT remember_attempts_key_check CHECK (((btrim(idempotency_key) <> ''::text) AND (btrim(request_hash) <> ''::text))),
    CONSTRAINT remember_attempts_kind_check CHECK ((submission_kind = ANY (ARRAY['remember'::text, 'relationship_correction'::text]))),
    CONSTRAINT remember_attempts_outcome_check CHECK ((outcome = ANY (ARRAY['completed'::text, 'rejected'::text, 'quarantined'::text, 'failed'::text, 'replayed'::text]))),
    CONSTRAINT remember_attempts_replay_shape_check CHECK ((((outcome = 'replayed'::text) AND (canonical_attempt_id IS NOT NULL) AND (canonical_attempt_id IS DISTINCT FROM attempt_id)) OR ((outcome <> 'replayed'::text) AND (canonical_attempt_id IS NULL)))),
    CONSTRAINT remember_attempts_result_check CHECK ((jsonb_typeof(public_result) = 'object'::text)),
    CONSTRAINT remember_attempts_retryable_outcome_check CHECK (((retryable IS NULL) OR (retryable = false) OR ((retryable = true) AND (outcome = 'failed'::text)))),
    CONSTRAINT remember_attempts_space_pair_check CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND (space_generation > 0))))
);

ALTER TABLE ONLY public.remember_attempts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_failure_artifacts (
    team_id uuid NOT NULL,
    artifact_id uuid DEFAULT gen_random_uuid() NOT NULL,
    attempt_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    artifact_kind text NOT NULL,
    content_type text NOT NULL,
    content_bytes bytea NOT NULL,
    byte_count bigint NOT NULL,
    content_sha256 text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    captured_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    retained_by_legal_hold boolean DEFAULT false NOT NULL,
    space_id uuid,
    space_generation bigint,
    CONSTRAINT remember_failure_artifacts_content_type_check CHECK (((char_length(btrim(content_type)) >= 1) AND (char_length(btrim(content_type)) <= 128))),
    CONSTRAINT remember_failure_artifacts_expiry_check CHECK ((expires_at >= captured_at)),
    CONSTRAINT remember_failure_artifacts_hash_check CHECK ((content_sha256 = ('sha256:'::text || encode(public.digest(content_bytes, 'sha256'::text), 'hex'::text)))),
    CONSTRAINT remember_failure_artifacts_kind_check CHECK (((char_length(btrim(artifact_kind)) >= 1) AND (char_length(btrim(artifact_kind)) <= 96))),
    CONSTRAINT remember_failure_artifacts_metadata_check CHECK (((jsonb_typeof(metadata) = 'object'::text) AND (pg_column_size(metadata) <= 16384))),
    CONSTRAINT remember_failure_artifacts_retention_size_check CHECK (((((artifact_kind = 'legacy_submission_quarantine_payload'::text) AND (byte_count <= 1048576)) OR ((artifact_kind <> 'legacy_submission_quarantine_payload'::text) AND (byte_count <= 262144))) AND (expires_at <= (captured_at + '7 days'::interval)))),
    CONSTRAINT remember_failure_artifacts_size_check CHECK (((byte_count = octet_length(content_bytes)) AND ((byte_count >= 0) AND (byte_count <= 262144))))
);

ALTER TABLE ONLY public.remember_failure_artifacts FORCE ROW LEVEL SECURITY;

CREATE TABLE public.remember_invocation_diagnostics (
    team_id uuid NOT NULL,
    invocation_id uuid NOT NULL,
    owner_profile_id uuid NOT NULL,
    space_id uuid,
    space_generation bigint DEFAULT 0 NOT NULL,
    canonical_attempt_id uuid,
    request_hash text DEFAULT ''::text NOT NULL,
    correlation_id text DEFAULT ''::text NOT NULL,
    classification text DEFAULT 'execution'::text NOT NULL,
    outcome text DEFAULT 'completed'::text NOT NULL,
    failed_phase text DEFAULT ''::text NOT NULL,
    error_code text DEFAULT ''::text NOT NULL,
    retryable boolean DEFAULT false NOT NULL,
    duration_ms bigint DEFAULT 0 NOT NULL,
    request_bytes bytea DEFAULT '\x'::bytea NOT NULL,
    request_capture_state text DEFAULT 'not_captured'::text NOT NULL,
    request_capture_reason text DEFAULT ''::text NOT NULL,
    provider_exchanges jsonb DEFAULT '[]'::jsonb NOT NULL,
    response_bytes bytea DEFAULT '\x'::bytea NOT NULL,
    response_capture_state text DEFAULT 'not_captured'::text NOT NULL,
    response_capture_reason text DEFAULT ''::text CONSTRAINT remember_invocation_diagnostic_response_capture_reason_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    retained_by_legal_hold boolean DEFAULT false NOT NULL,
    uses_attempt_capture boolean DEFAULT false NOT NULL,
    CONSTRAINT remember_invocation_attempt_capture CHECK (((NOT uses_attempt_capture) OR ((canonical_attempt_id IS NOT NULL) AND (canonical_attempt_id = invocation_id) AND (outcome = ANY (ARRAY['failed'::text, 'cancelled'::text])) AND (octet_length(request_bytes) = 0) AND (octet_length(response_bytes) = 0) AND (provider_exchanges = '[]'::jsonb)))),
    CONSTRAINT remember_invocation_diagnostics_body_size_check CHECK (((octet_length(request_bytes) <= 16777216) AND (octet_length(response_bytes) <= 16777216) AND (octet_length((provider_exchanges)::text) <= 67108864) AND (((octet_length(request_bytes) + octet_length(response_bytes)) + octet_length((provider_exchanges)::text)) <= 67108864))),
    CONSTRAINT remember_invocation_diagnostics_capture_reason_check CHECK (((octet_length(request_capture_reason) <= 128) AND (octet_length(response_capture_reason) <= 128))),
    CONSTRAINT remember_invocation_diagnostics_capture_state_check CHECK (((request_capture_state = ANY (ARRAY['captured'::text, 'truncated'::text, 'not_captured'::text, 'hash_only'::text, 'provider_not_called'::text, 'no_response'::text, 'interrupted'::text, 'not_delivered'::text, 'unavailable'::text])) AND (response_capture_state = ANY (ARRAY['captured'::text, 'truncated'::text, 'not_captured'::text, 'hash_only'::text, 'provider_not_called'::text, 'no_response'::text, 'interrupted'::text, 'not_delivered'::text, 'unavailable'::text])))),
    CONSTRAINT remember_invocation_diagnostics_classification_check CHECK ((classification = ANY (ARRAY['execution'::text, 'replay'::text, 'conflict'::text]))),
    CONSTRAINT remember_invocation_diagnostics_duration_check CHECK ((duration_ms >= 0)),
    CONSTRAINT remember_invocation_diagnostics_expiry_check CHECK (((expires_at >= created_at) AND (expires_at <= (created_at + '7 days'::interval)))),
    CONSTRAINT remember_invocation_diagnostics_outcome_check CHECK ((outcome = ANY (ARRAY['completed'::text, 'evaluated_zero'::text, 'failed'::text, 'cancelled'::text, 'replayed'::text, 'conflict'::text])))
);

ALTER TABLE ONLY public.remember_invocation_diagnostics FORCE ROW LEVEL SECURITY;

CREATE TABLE public.search_projection_generations (
    team_id uuid NOT NULL,
    projection_generation_id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_kind text NOT NULL,
    generation integer NOT NULL,
    projection_format_version integer CONSTRAINT search_projection_generation_projection_format_version_not_null NOT NULL,
    state text DEFAULT 'projecting_text'::text NOT NULL,
    eligible_count bigint DEFAULT 0 NOT NULL,
    projected_count bigint DEFAULT 0 NOT NULL,
    current_vector_count bigint DEFAULT 0 NOT NULL,
    drifted_count bigint DEFAULT 0 CONSTRAINT search_projection_generations_failed_job_count_not_null NOT NULL,
    last_projected_source_id uuid,
    last_error text DEFAULT ''::text NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    activated_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT search_projection_generations_counts_check CHECK (((eligible_count >= 0) AND (projected_count >= 0) AND (current_vector_count >= 0) AND (drifted_count >= 0))),
    CONSTRAINT search_projection_generations_current_time_check CHECK ((((state = 'current'::text) AND (activated_at IS NOT NULL)) OR (state <> 'current'::text))),
    CONSTRAINT search_projection_generations_format_check CHECK ((projection_format_version >= 1)),
    CONSTRAINT search_projection_generations_generation_check CHECK ((generation >= 1)),
    CONSTRAINT search_projection_generations_source_kind_check CHECK ((source_kind = 'evidence'::text)),
    CONSTRAINT search_projection_generations_state_check CHECK ((state = ANY (ARRAY['projecting_text'::text, 'embedding'::text, 'current'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.search_projection_generations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.search_reconciliation_runs (
    reconciliation_run_id uuid DEFAULT gen_random_uuid() CONSTRAINT embedding_reconciliation_runs_reconciliation_run_id_not_null NOT NULL,
    embedding_contract_id uuid CONSTRAINT embedding_reconciliation_runs_embedding_contract_id_not_null NOT NULL,
    embedding_dimensions integer CONSTRAINT embedding_reconciliation_runs_embedding_dimensions_not_null NOT NULL,
    local_run_date date CONSTRAINT embedding_reconciliation_runs_local_run_date_not_null NOT NULL,
    status text DEFAULT 'reserved'::text CONSTRAINT embedding_reconciliation_runs_status_not_null NOT NULL,
    last_error text DEFAULT ''::text CONSTRAINT embedding_reconciliation_runs_last_error_not_null NOT NULL,
    started_at timestamp with time zone,
    completed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT embedding_reconciliation_runs_created_at_not_null NOT NULL,
    updated_at timestamp with time zone DEFAULT now() CONSTRAINT embedding_reconciliation_runs_updated_at_not_null NOT NULL,
    selected_count bigint DEFAULT 0 CONSTRAINT embedding_reconciliation_runs_selected_count_not_null NOT NULL,
    embedded_count bigint DEFAULT 0 CONSTRAINT embedding_reconciliation_runs_embedded_count_not_null NOT NULL,
    updated_count bigint DEFAULT 0 CONSTRAINT embedding_reconciliation_runs_updated_count_not_null NOT NULL,
    drifted_count bigint DEFAULT 0 CONSTRAINT embedding_reconciliation_runs_drifted_count_not_null NOT NULL,
    selection_cursor_observed_at timestamp with time zone,
    selection_cursor_team_id uuid,
    selection_cursor_source_kind text,
    selection_cursor_source_id uuid,
    selection_cursor_search_document_id uuid,
    CONSTRAINT search_reconciliation_runs_count_check CHECK (((selected_count >= 0) AND (embedded_count >= 0) AND (updated_count >= 0) AND (drifted_count >= 0))),
    CONSTRAINT search_reconciliation_runs_status_check CHECK ((status = ANY (ARRAY['running'::text, 'completed'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.search_reconciliation_runs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.security_ip_bans (
    ip text NOT NULL,
    reason text NOT NULL,
    source character varying(16) NOT NULL,
    failure_count integer DEFAULT 0 NOT NULL,
    banned_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone,
    last_failed_at timestamp with time zone,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    CONSTRAINT security_ip_bans_failure_count_check CHECK ((failure_count >= 0)),
    CONSTRAINT security_ip_bans_source_check CHECK ((source IN ('auto', 'manual')))
);

CREATE TABLE public.security_ip_failures (
    ip text NOT NULL,
    failure_count integer DEFAULT 0 NOT NULL,
    first_failed_at timestamp with time zone NOT NULL,
    last_failed_at timestamp with time zone NOT NULL,
    last_reason text DEFAULT ''::text NOT NULL,
    last_surface text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT security_ip_failures_failure_count_check CHECK ((failure_count >= 0))
);

CREATE TABLE public.security_settings (
    id boolean DEFAULT true NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    failure_threshold integer DEFAULT 10 NOT NULL,
    failure_window_seconds integer DEFAULT 600 NOT NULL,
    ban_duration_seconds integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT security_settings_ban_duration_seconds_check CHECK ((ban_duration_seconds >= 0)),
    CONSTRAINT security_settings_failure_threshold_check CHECK ((failure_threshold > 0)),
    CONSTRAINT security_settings_failure_window_seconds_check CHECK ((failure_window_seconds > 0)),
    CONSTRAINT security_settings_id_check CHECK (id)
);
