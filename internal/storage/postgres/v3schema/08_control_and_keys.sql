CREATE TABLE public.v2_migration_operator_actions (
    action_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid,
    action text NOT NULL,
    actor text NOT NULL,
    remote_ip text DEFAULT ''::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_operator_actions_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.v2_migration_operator_actions FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_runs (
    run_id uuid DEFAULT gen_random_uuid() NOT NULL,
    migration_contract_version text NOT NULL,
    corpus_version text DEFAULT ''::text NOT NULL,
    source_kind text DEFAULT 'neo4j'::text NOT NULL,
    state text NOT NULL,
    phase text DEFAULT ''::text NOT NULL,
    required boolean DEFAULT true NOT NULL,
    preflight_approved boolean DEFAULT false NOT NULL,
    backup_reference text DEFAULT ''::text NOT NULL,
    preflight_checks jsonb DEFAULT '{}'::jsonb NOT NULL,
    corpus_watermark text DEFAULT ''::text NOT NULL,
    corpus_hash text DEFAULT ''::text NOT NULL,
    total_items integer DEFAULT 0 NOT NULL,
    completed_items integer DEFAULT 0 NOT NULL,
    failed_items integer DEFAULT 0 NOT NULL,
    excluded_items integer DEFAULT 0 NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    retryable boolean DEFAULT true NOT NULL,
    lease_owner text DEFAULT ''::text NOT NULL,
    checkpoint_key text DEFAULT ''::text NOT NULL,
    checkpoint_value jsonb DEFAULT '{}'::jsonb NOT NULL,
    started_at timestamp with time zone,
    completed_at timestamp with time zone,
    cutover_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    claim_epoch integer DEFAULT 1 NOT NULL,
    CONSTRAINT v2_migration_runs_completed_items_check CHECK ((completed_items >= 0)),
    CONSTRAINT v2_migration_runs_excluded_items_check CHECK ((excluded_items >= 0)),
    CONSTRAINT v2_migration_runs_failed_items_check CHECK ((failed_items >= 0)),
    CONSTRAINT v2_migration_runs_json_check CHECK (((jsonb_typeof(preflight_checks) = 'object'::text) AND (jsonb_typeof(checkpoint_value) = 'object'::text))),
    CONSTRAINT v2_migration_runs_state_check CHECK ((state = ANY (ARRAY['required'::text, 'preflight'::text, 'ready'::text, 'running'::text, 'paused_retryable'::text, 'failed'::text, 'verifying'::text, 'ready_to_cutover'::text, 'cut_over'::text, 'incompatible'::text]))),
    CONSTRAINT v2_migration_runs_total_items_check CHECK ((total_items >= 0))
);

ALTER TABLE ONLY public.v2_migration_runs FORCE ROW LEVEL SECURITY;

CREATE TABLE public.v2_migration_source_maps (
    map_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    source_kind text DEFAULT 'neo4j'::text NOT NULL,
    source_id text NOT NULL,
    target_type text NOT NULL,
    target_id text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT v2_migration_source_maps_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);

ALTER TABLE ONLY public.v2_migration_source_maps FORCE ROW LEVEL SECURITY;

ALTER TABLE ONLY public.actor_identities
    ADD CONSTRAINT actor_identities_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.app_config
    ADD CONSTRAINT app_config_pkey PRIMARY KEY (key);

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.community_placement_outcomes
    ADD CONSTRAINT community_placement_outcomes_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, outcome_id);

ALTER TABLE ONLY public.control_token_sessions
    ADD CONSTRAINT control_token_sessions_pkey PRIMARY KEY (session_hash);

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.data_migration_checkpoints
    ADD CONSTRAINT data_migration_checkpoints_pkey PRIMARY KEY (migration_version, phase, work_unit);

ALTER TABLE ONLY public.data_migration_runs
    ADD CONSTRAINT data_migration_runs_pkey PRIMARY KEY (migration_version);

ALTER TABLE ONLY public.embedding_contracts
    ADD CONSTRAINT embedding_contracts_contract_key_version_key UNIQUE (contract_key, version);

ALTER TABLE ONLY public.embedding_contracts
    ADD CONSTRAINT embedding_contracts_embedding_contract_id_dimensions_key UNIQUE (embedding_contract_id, dimensions);

ALTER TABLE ONLY public.embedding_contracts
    ADD CONSTRAINT embedding_contracts_pkey PRIMARY KEY (embedding_contract_id);

ALTER TABLE public.search_reconciliation_runs
    ADD CONSTRAINT embedding_reconciliation_runs_document_counts_check CHECK (((selected_count >= 0) AND (embedded_count >= 0) AND (updated_count >= 0) AND (drifted_count >= 0))) NOT VALID;

ALTER TABLE ONLY public.search_reconciliation_runs
    ADD CONSTRAINT embedding_reconciliation_runs_pkey PRIMARY KEY (reconciliation_run_id);

ALTER TABLE public.search_reconciliation_runs
    ADD CONSTRAINT embedding_reconciliation_runs_selection_cursor_shape_check CHECK ((((selection_cursor_observed_at IS NULL) AND (selection_cursor_team_id IS NULL) AND (selection_cursor_source_kind IS NULL) AND (selection_cursor_source_id IS NULL) AND (selection_cursor_search_document_id IS NULL)) OR ((selection_cursor_observed_at IS NOT NULL) AND (selection_cursor_team_id IS NOT NULL) AND (selection_cursor_source_kind IS NOT NULL) AND (btrim(selection_cursor_source_kind) <> ''::text) AND (selection_cursor_source_id IS NOT NULL)))) NOT VALID;

ALTER TABLE ONLY public.evidence_conflict_cases
    ADD CONSTRAINT evidence_conflict_cases_pkey PRIMARY KEY (team_id, conflict_id);

ALTER TABLE ONLY public.evidence_conflict_cases
    ADD CONSTRAINT evidence_conflict_cases_team_id_space_id_space_generation_c_key UNIQUE (team_id, space_id, space_generation, case_key);

ALTER TABLE ONLY public.evidence_conflict_events
    ADD CONSTRAINT evidence_conflict_events_pkey PRIMARY KEY (team_id, conflict_event_id);

ALTER TABLE ONLY public.evidence_conflict_events
    ADD CONSTRAINT evidence_conflict_events_team_id_conflict_id_ordinal_key UNIQUE (team_id, conflict_id, ordinal);

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_pkey PRIMARY KEY (team_id, position_id);

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_team_id_conflict_id_position_ke_key UNIQUE (team_id, conflict_id, position_key);

ALTER TABLE ONLY public.evidence_equivalence_draft_payloads
    ADD CONSTRAINT evidence_equivalence_draft_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version, container, ordinal);

ALTER TABLE ONLY public.evidence_equivalence_outcomes
    ADD CONSTRAINT evidence_equivalence_outcomes_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, operation_key);

ALTER TABLE ONLY public.evidence_equivalence_revision_payloads
    ADD CONSTRAINT evidence_equivalence_revision_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.evidence_equivalences
    ADD CONSTRAINT evidence_equivalences_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id);

ALTER TABLE ONLY public.evidence_exact_aliases
    ADD CONSTRAINT evidence_exact_aliases_pkey PRIMARY KEY (team_id, alias_fragment_id);

ALTER TABLE ONLY public.evidence_exact_aliases
    ADD CONSTRAINT evidence_exact_aliases_team_id_alias_fragment_id_alias_owne_key UNIQUE (team_id, alias_fragment_id, alias_owner_profile_id);

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_fragment_owner_ref_unique UNIQUE (team_id, fragment_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_owner_ref_unique UNIQUE (team_id, fragment_id, ingest_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_pkey PRIMARY KEY (team_id, fragment_id);

ALTER TABLE public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_ingest_id_evidence_index_key UNIQUE (team_id, ingest_id, evidence_index);

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_pkey PRIMARY KEY (team_id, lifecycle_event_id);

ALTER TABLE public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_owner_ref_unique UNIQUE (team_id, lifecycle_operation_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_pkey PRIMARY KEY (team_id, lifecycle_operation_id);

ALTER TABLE public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_pkey PRIMARY KEY (team_id, occurrence_id);

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_ingest_id_evidence_index_key UNIQUE (team_id, ingest_id, evidence_index);

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_occurrence_id_owner_profile_id_key UNIQUE (team_id, occurrence_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_pkey PRIMARY KEY (team_id, quarantine_id);

ALTER TABLE public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_fragment_id_key UNIQUE (team_id, fragment_id);

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_owner_ref_unique UNIQUE (team_id, security_event_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_pkey PRIMARY KEY (team_id, security_event_id);

ALTER TABLE public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_pkey PRIMARY KEY (team_id, security_event_id, signal_index);

ALTER TABLE public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_owner_ref_unique UNIQUE (team_id, source_revision_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_pkey PRIMARY KEY (team_id, source_revision_id);

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_source_owner_ref_unique UNIQUE (team_id, source_id, source_revision_id, owner_profile_id);

ALTER TABLE public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.evidence_sources
    ADD CONSTRAINT evidence_sources_owner_ref_unique UNIQUE (team_id, source_id, owner_profile_id);

ALTER TABLE ONLY public.evidence_sources
    ADD CONSTRAINT evidence_sources_pkey PRIMARY KEY (team_id, source_id);

ALTER TABLE public.evidence_sources
    ADD CONSTRAINT evidence_sources_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.heading_maintenance
    ADD CONSTRAINT heading_maintenance_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY public.historical_organization_assessments
    ADD CONSTRAINT historical_organization_assessments_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, operation_key);

ALTER TABLE ONLY public.historical_topic_marker_dispositions
    ADD CONSTRAINT historical_topic_marker_dispositions_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, anchor_id);

ALTER TABLE ONLY public.historical_topic_override_draft_payloads
    ADD CONSTRAINT historical_topic_override_draft_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version, container, ordinal);

ALTER TABLE ONLY public.historical_topic_override_revision_payloads
    ADD CONSTRAINT historical_topic_override_revision_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.identity_external_links
    ADD CONSTRAINT identity_external_links_identity_id_provider_key UNIQUE (identity_id, provider);

ALTER TABLE ONLY public.identity_external_links
    ADD CONSTRAINT identity_external_links_pkey PRIMARY KEY (provider, external_id);

ALTER TABLE ONLY public.knowledge_ingests
    ADD CONSTRAINT knowledge_ingests_owner_ref_unique UNIQUE (team_id, ingest_id, owner_profile_id);

ALTER TABLE ONLY public.knowledge_ingests
    ADD CONSTRAINT knowledge_ingests_pkey PRIMARY KEY (team_id, ingest_id);

ALTER TABLE public.knowledge_ingests
    ADD CONSTRAINT knowledge_ingests_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.membership_grants
    ADD CONSTRAINT membership_grants_pkey PRIMARY KEY (membership_id, grant_name);

ALTER TABLE public.memory_spaces
    ADD CONSTRAINT memory_spaces_generation_positive CHECK ((generation > 0)) NOT VALID;

ALTER TABLE public.memory_spaces
    ADD CONSTRAINT memory_spaces_lifecycle_state_check CHECK ((lifecycle_state = ANY (ARRAY['active'::text, 'sealed'::text, 'retired'::text]))) NOT VALID;

ALTER TABLE ONLY public.memory_spaces
    ADD CONSTRAINT memory_spaces_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.memory_spaces
    ADD CONSTRAINT memory_spaces_team_id_id_key UNIQUE (team_id, id);

ALTER TABLE public.memory_spaces
    ADD CONSTRAINT memory_spaces_team_shared_active CHECK (((kind <> 'team_shared'::text) OR ((lifecycle_state = 'active'::text) AND (sealed_at IS NULL) AND (retired_at IS NULL)))) NOT VALID;

ALTER TABLE ONLY public.oauth_access_tokens
    ADD CONSTRAINT oauth_access_tokens_pkey PRIMARY KEY (token_hash);

ALTER TABLE ONLY public.oauth_auth_requests
    ADD CONSTRAINT oauth_auth_requests_pkey PRIMARY KEY (request_hash);

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_pkey PRIMARY KEY (code_hash);

ALTER TABLE ONLY public.oauth_clients
    ADD CONSTRAINT oauth_clients_pkey PRIMARY KEY (client_id);

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY public.operation_logs
    ADD CONSTRAINT operation_logs_pkey PRIMARY KEY (id, "timestamp");

ALTER TABLE ONLY public.ownership_aliases
    ADD CONSTRAINT ownership_aliases_pkey PRIMARY KEY (team_id, legacy_owner_id);

ALTER TABLE ONLY public.private_memory_erased_operations
    ADD CONSTRAINT private_memory_erased_operations_pkey PRIMARY KEY (team_id, owner_profile_id, operation_kind, key_hash);

ALTER TABLE ONLY public.private_memory_erasure_idempotency_keys
    ADD CONSTRAINT private_memory_erasure_idempotency_keys_pkey PRIMARY KEY (idempotency_scope_hash);

ALTER TABLE ONLY public.private_memory_erasure_operations
    ADD CONSTRAINT private_memory_erasure_operations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.private_memory_legal_holds
    ADD CONSTRAINT private_memory_legal_holds_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.private_memory_migration_constraints
    ADD CONSTRAINT private_memory_migration_constraints_pkey PRIMARY KEY (table_name, constraint_name);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_reco_source_table_source_key_desti_key UNIQUE (source_table, source_key, destination_space_id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_records_pkey PRIMARY KEY (record_id);

ALTER TABLE ONLY public.private_memory_migration_state
    ADD CONSTRAINT private_memory_migration_state_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY public.private_memory_retention_runs
    ADD CONSTRAINT private_memory_retention_runs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.recall_feedback_events
    ADD CONSTRAINT recall_feedback_events_pkey PRIMARY KEY (recall_id);

ALTER TABLE public.recall_feedback_events
    ADD CONSTRAINT recall_feedback_events_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.recall_heading_vectors
    ADD CONSTRAINT recall_heading_vectors_pkey PRIMARY KEY (team_id, source_item_id, partition_index);

ALTER TABLE ONLY public.recall_heading_vectors
    ADD CONSTRAINT recall_heading_vectors_team_id_occurrence_id_key UNIQUE (team_id, occurrence_id);

ALTER TABLE ONLY public.recall_outcomes
    ADD CONSTRAINT recall_outcomes_pkey PRIMARY KEY (recall_id);

ALTER TABLE ONLY public.recall_rerank_outcomes
    ADD CONSTRAINT recall_rerank_outcomes_pkey PRIMARY KEY (recall_id);

ALTER TABLE ONLY public.remember_attempt_diagnostics
    ADD CONSTRAINT remember_attempt_diagnostics_pkey PRIMARY KEY (team_id, diagnostic_id);

ALTER TABLE ONLY public.remember_attempt_diagnostics
    ADD CONSTRAINT remember_attempt_diagnostics_team_id_attempt_id_sequence_no_key UNIQUE (team_id, attempt_id, sequence_no);

ALTER TABLE ONLY public.remember_attempt_events
    ADD CONSTRAINT remember_attempt_events_pkey PRIMARY KEY (team_id, event_id);

ALTER TABLE ONLY public.remember_attempt_events
    ADD CONSTRAINT remember_attempt_events_team_id_attempt_id_sequence_no_key UNIQUE (team_id, attempt_id, sequence_no);

ALTER TABLE ONLY public.remember_attempts
    ADD CONSTRAINT remember_attempts_pkey PRIMARY KEY (team_id, attempt_id);

ALTER TABLE ONLY public.remember_attempts
    ADD CONSTRAINT remember_attempts_team_id_attempt_id_owner_profile_id_key UNIQUE (team_id, attempt_id, owner_profile_id);

ALTER TABLE ONLY public.remember_failure_artifacts
    ADD CONSTRAINT remember_failure_artifacts_pkey PRIMARY KEY (team_id, artifact_id);

ALTER TABLE ONLY public.remember_headings
    ADD CONSTRAINT remember_headings_pkey PRIMARY KEY (team_id, source_item_id);

ALTER TABLE ONLY public.remember_headings
    ADD CONSTRAINT remember_headings_team_id_source_item_id_decision_id_owner__key UNIQUE (team_id, source_item_id, decision_id, owner_profile_id, space_id, space_generation);

ALTER TABLE ONLY public.remember_invocation_diagnostics
    ADD CONSTRAINT remember_invocation_diagnostics_pkey PRIMARY KEY (team_id, invocation_id);

ALTER TABLE ONLY public.remember_item_partitions
    ADD CONSTRAINT remember_item_partitions_pkey PRIMARY KEY (team_id, source_item_id, partition_index);

ALTER TABLE ONLY public.remember_item_partitions
    ADD CONSTRAINT remember_item_partitions_team_id_occurrence_id_key UNIQUE (team_id, occurrence_id);

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_pkey PRIMARY KEY (team_id, source_item_id);

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_ingest_id_submitted_index_key UNIQUE (team_id, ingest_id, submitted_index);

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_source_item_id_owner_prof_key1 UNIQUE (team_id, source_item_id, owner_profile_id, space_id, space_generation);

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_source_item_id_owner_profi_key UNIQUE (team_id, source_item_id, owner_profile_id);

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_pkey PRIMARY KEY (team_id, search_document_id);

ALTER TABLE public.search_documents
    ADD CONSTRAINT search_documents_space_gen_ck CHECK ((((space_id IS NULL) AND (space_generation IS NULL)) OR ((space_id IS NOT NULL) AND ((space_generation IS NULL) OR (space_generation > 0))))) NOT VALID;

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_team_id_source_kind_source_id_embedding_co_key UNIQUE (team_id, source_kind, source_id, embedding_contract_id);

ALTER TABLE ONLY public.search_index_generations
    ADD CONSTRAINT search_index_generations_embedding_contract_id_generation_key UNIQUE (embedding_contract_id, generation);

ALTER TABLE ONLY public.search_index_generations
    ADD CONSTRAINT search_index_generations_pkey PRIMARY KEY (search_index_generation_id);

ALTER TABLE ONLY public.search_index_generations
    ADD CONSTRAINT search_index_generations_search_index_generation_id_embeddi_key UNIQUE (search_index_generation_id, embedding_contract_id);

ALTER TABLE ONLY public.search_projection_generations
    ADD CONSTRAINT search_projection_generations_pkey PRIMARY KEY (team_id, projection_generation_id);

ALTER TABLE ONLY public.search_projection_generations
    ADD CONSTRAINT search_projection_generations_team_id_source_kind_projectio_key UNIQUE (team_id, source_kind, projection_format_version, generation);

ALTER TABLE ONLY public.security_ip_bans
    ADD CONSTRAINT security_ip_bans_pkey PRIMARY KEY (ip);

ALTER TABLE ONLY public.security_ip_failures
    ADD CONSTRAINT security_ip_failures_pkey PRIMARY KEY (ip);

ALTER TABLE ONLY public.security_settings
    ADD CONSTRAINT security_settings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.semantic_assessments
    ADD CONSTRAINT semantic_assessments_pkey PRIMARY KEY (team_id, semantic_assessment_id);

ALTER TABLE ONLY public.semantic_assessments
    ADD CONSTRAINT semantic_assessments_team_id_attempt_id_key UNIQUE (team_id, attempt_id);

ALTER TABLE ONLY public.session_events
    ADD CONSTRAINT session_events_pkey PRIMARY KEY (team_id, space_id, identity_hash);

ALTER TABLE ONLY public.session_extraction_checkpoints
    ADD CONSTRAINT session_extraction_checkpoints_pkey PRIMARY KEY (team_id, space_id, submission_id, window_index);

ALTER TABLE ONLY public.session_submission_diagnostics
    ADD CONSTRAINT session_submission_diagnostics_pkey PRIMARY KEY (team_id, space_id, diagnostic_id);

ALTER TABLE ONLY public.session_submission_receipts
    ADD CONSTRAINT session_submission_receipts_pkey PRIMARY KEY (team_id, space_id, receipt_id);

ALTER TABLE ONLY public.session_submissions
    ADD CONSTRAINT session_submissions_pkey PRIMARY KEY (team_id, space_id, submission_id);

ALTER TABLE ONLY public.session_submissions
    ADD CONSTRAINT session_submissions_team_id_space_id_idempotency_key_key UNIQUE (team_id, space_id, idempotency_key);

ALTER TABLE ONLY public.sso_control_admin_groups
    ADD CONSTRAINT sso_control_admin_groups_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_control_admin_groups
    ADD CONSTRAINT sso_control_admin_groups_provider_id_group_id_key UNIQUE (provider_id, group_id);

ALTER TABLE ONLY public.sso_control_oauth_states
    ADD CONSTRAINT sso_control_oauth_states_pkey PRIMARY KEY (state_hash);

ALTER TABLE ONLY public.sso_control_sessions
    ADD CONSTRAINT sso_control_sessions_pkey PRIMARY KEY (session_hash);

ALTER TABLE ONLY public.sso_directory_connectors
    ADD CONSTRAINT sso_directory_connectors_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_directory_connectors
    ADD CONSTRAINT sso_directory_connectors_provider_id_key UNIQUE (provider_id);

ALTER TABLE ONLY public.sso_directory_group_bindings
    ADD CONSTRAINT sso_directory_group_bindings_pkey PRIMARY KEY (connector_id, group_id);

ALTER TABLE ONLY public.sso_directory_group_memberships
    ADD CONSTRAINT sso_directory_group_memberships_pkey PRIMARY KEY (connector_id, group_id, user_id);

ALTER TABLE ONLY public.sso_directory_groups
    ADD CONSTRAINT sso_directory_groups_connector_id_id_key UNIQUE (connector_id, id);

ALTER TABLE ONLY public.sso_directory_groups
    ADD CONSTRAINT sso_directory_groups_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_directory_issues
    ADD CONSTRAINT sso_directory_issues_connector_id_issue_key_key UNIQUE (connector_id, issue_key);

ALTER TABLE ONLY public.sso_directory_issues
    ADD CONSTRAINT sso_directory_issues_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_directory_oauth_tokens
    ADD CONSTRAINT sso_directory_oauth_tokens_pkey PRIMARY KEY (token_hash);

ALTER TABLE ONLY public.sso_directory_users
    ADD CONSTRAINT sso_directory_users_connector_id_id_key UNIQUE (connector_id, id);

ALTER TABLE ONLY public.sso_directory_users
    ADD CONSTRAINT sso_directory_users_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_entitlement_cache
    ADD CONSTRAINT sso_entitlement_cache_pkey PRIMARY KEY (provider_id, subject);

ALTER TABLE ONLY public.sso_group_mappings
    ADD CONSTRAINT sso_group_mappings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_group_mappings
    ADD CONSTRAINT sso_group_mappings_provider_id_team_id_group_id_key UNIQUE (provider_id, team_id, group_id);

ALTER TABLE ONLY public.sso_identities
    ADD CONSTRAINT sso_identities_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sso_identities
    ADD CONSTRAINT sso_identities_provider_id_subject_key UNIQUE (provider_id, subject);

ALTER TABLE ONLY public.sso_oauth_states
    ADD CONSTRAINT sso_oauth_states_pkey PRIMARY KEY (state_hash);

ALTER TABLE ONLY public.sso_providers
    ADD CONSTRAINT sso_providers_pkey PRIMARY KEY (id);

ALTER TABLE public.sso_providers
    ADD CONSTRAINT sso_providers_protected_resource_object CHECK ((jsonb_typeof(protected_resource_config) = 'object'::text)) NOT VALID;

ALTER TABLE ONLY public.sso_sessions
    ADD CONSTRAINT sso_sessions_pkey PRIMARY KEY (session_hash);

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_actor_identity_id_team_id_key UNIQUE (actor_identity_id, team_id);

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_team_id_id_unique UNIQUE (team_id, id);

ALTER TABLE ONLY public.team_transfer_choices
    ADD CONSTRAINT team_transfer_choices_pairing_id_team_id_key UNIQUE (pairing_id, team_id);

ALTER TABLE ONLY public.team_transfer_choices
    ADD CONSTRAINT team_transfer_choices_pkey PRIMARY KEY (pairing_id, reference);

ALTER TABLE ONLY public.team_transfer_comparison_progress
    ADD CONSTRAINT team_transfer_comparison_progress_pkey PRIMARY KEY (pairing_id, source_fingerprint, section);

ALTER TABLE ONLY public.team_transfer_comparisons
    ADD CONSTRAINT team_transfer_comparisons_pkey PRIMARY KEY (pairing_id, source_fingerprint, section, tag);

ALTER TABLE ONLY public.team_transfer_copies
    ADD CONSTRAINT team_transfer_copies_pkey PRIMARY KEY (job_id, space_id, generation);

ALTER TABLE ONLY public.team_transfer_embedding_mappings
    ADD CONSTRAINT team_transfer_embedding_mappings_pkey PRIMARY KEY (pairing_id, source_fingerprint, source_id);

ALTER TABLE ONLY public.team_transfer_fences
    ADD CONSTRAINT team_transfer_fences_job_id_key UNIQUE (job_id);

ALTER TABLE ONLY public.team_transfer_fences
    ADD CONSTRAINT team_transfer_fences_pkey PRIMARY KEY (team_id);

ALTER TABLE ONLY public.team_transfer_fragments
    ADD CONSTRAINT team_transfer_fragments_job_id_snapshot_id_copy_id_row_offs_key UNIQUE (job_id, snapshot_id, copy_id, row_offset);

ALTER TABLE ONLY public.team_transfer_fragments
    ADD CONSTRAINT team_transfer_fragments_pkey PRIMARY KEY (job_id, snapshot_id, ordinal, part_offset);

ALTER TABLE ONLY public.team_transfer_group_comparisons
    ADD CONSTRAINT team_transfer_group_comparisons_pkey PRIMARY KEY (pairing_id, source_fingerprint, provider_binding, group_tag);

ALTER TABLE ONLY public.team_transfer_history
    ADD CONSTRAINT team_transfer_history_pkey PRIMARY KEY (job_id, source_event_id);

ALTER TABLE ONLY public.team_transfer_identity
    ADD CONSTRAINT team_transfer_identity_installation_id_key UNIQUE (installation_id);

ALTER TABLE ONLY public.team_transfer_identity_mappings
    ADD CONSTRAINT team_transfer_identity_mappings_pkey PRIMARY KEY (pairing_id, source_fingerprint, identity_tag);

ALTER TABLE ONLY public.team_transfer_identity
    ADD CONSTRAINT team_transfer_identity_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY public.team_transfer_jobs
    ADD CONSTRAINT team_transfer_jobs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_transfer_mapping_snapshots
    ADD CONSTRAINT team_transfer_mapping_snapshots_pkey PRIMARY KEY (job_id, review_id, kind, key);

ALTER TABLE ONLY public.team_transfer_nonces
    ADD CONSTRAINT team_transfer_nonces_pkey PRIMARY KEY (pairing_id, nonce);

ALTER TABLE ONLY public.team_transfer_pairings
    ADD CONSTRAINT team_transfer_pairings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_transfer_parts
    ADD CONSTRAINT team_transfer_parts_pkey PRIMARY KEY (job_id, snapshot_id, ordinal);

ALTER TABLE ONLY public.team_transfer_privacy_hold_spaces
    ADD CONSTRAINT team_transfer_privacy_hold_spaces_pkey PRIMARY KEY (operation_id, space_id);

ALTER TABLE ONLY public.team_transfer_privacy_operations
    ADD CONSTRAINT team_transfer_privacy_operati_job_id_space_id_generation_re_key UNIQUE (job_id, space_id, generation, request_hash);

ALTER TABLE ONLY public.team_transfer_privacy_operations
    ADD CONSTRAINT team_transfer_privacy_operations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_transfer_privacy_peer_polls
    ADD CONSTRAINT team_transfer_privacy_peer_polls_pkey PRIMARY KEY (job_id);

ALTER TABLE ONLY public.team_transfer_privacy_targets
    ADD CONSTRAINT team_transfer_privacy_targets_pkey PRIMARY KEY (operation_id, origin, kind, key_hash);

ALTER TABLE ONLY public.team_transfer_rebuild_consents
    ADD CONSTRAINT team_transfer_rebuild_consents_pkey PRIMARY KEY (job_id, version);

ALTER TABLE ONLY public.team_transfer_rebuild_documents
    ADD CONSTRAINT team_transfer_rebuild_documents_job_id_copy_id_kind_key UNIQUE (job_id, copy_id, kind);

ALTER TABLE ONLY public.team_transfer_rebuild_documents
    ADD CONSTRAINT team_transfer_rebuild_documents_pkey PRIMARY KEY (job_id, id);

ALTER TABLE ONLY public.team_transfer_rebuild_history
    ADD CONSTRAINT team_transfer_rebuild_history_pkey PRIMARY KEY (job_id, document_id, consent_version);

ALTER TABLE ONLY public.team_transfer_record_copies
    ADD CONSTRAINT team_transfer_record_copies_pkey PRIMARY KEY (job_id, copy_id);

ALTER TABLE ONLY public.team_transfer_reviews
    ADD CONSTRAINT team_transfer_reviews_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_transfer_snapshot_cursors
    ADD CONSTRAINT team_transfer_snapshot_cursors_pkey PRIMARY KEY (job_id);

ALTER TABLE ONLY public.team_transfer_start_receipts
    ADD CONSTRAINT team_transfer_start_receipts_pkey PRIMARY KEY (actor_reference, operation_id);

ALTER TABLE ONLY public.team_transfer_validated_rows
    ADD CONSTRAINT team_transfer_validated_rows_pkey PRIMARY KEY (job_id, copy_id);

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.topic_assignment_outcomes
    ADD CONSTRAINT topic_assignment_outcomes_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, outcome_id);

ALTER TABLE ONLY public.topic_catalog_heads
    ADD CONSTRAINT topic_catalog_heads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation);

ALTER TABLE ONLY public.topic_consolidation_assessments
    ADD CONSTRAINT topic_consolidation_assessments_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, left_topic_id, left_version, right_topic_id, right_version, embedding_contract_id);

ALTER TABLE ONLY public.topic_draft_envelopes
    ADD CONSTRAINT topic_draft_envelopes_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version);

ALTER TABLE ONLY public.topic_draft_heads
    ADD CONSTRAINT topic_draft_heads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id);

ALTER TABLE ONLY public.topic_draft_payloads
    ADD CONSTRAINT topic_draft_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version, container, ordinal);

ALTER TABLE ONLY public.topic_draft_revisions
    ADD CONSTRAINT topic_draft_revisions_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version);

ALTER TABLE ONLY public.topic_draft_revisions
    ADD CONSTRAINT topic_draft_revisions_team_id_shared_space_id_space_gene_key UNIQUE (team_id, shared_space_id, space_generation, owner_profile_id, operation_key);

ALTER TABLE ONLY public.topic_embeddings
    ADD CONSTRAINT topic_embeddings_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, topic_id, embedding_contract_id);

ALTER TABLE ONLY public.topic_maintenance_attempts
    ADD CONSTRAINT topic_maintenance_attempts_pkey PRIMARY KEY (batch_id, assessment_id, attempt);

ALTER TABLE ONLY public.topic_maintenance_batches
    ADD CONSTRAINT topic_maintenance_batches_pkey PRIMARY KEY (batch_id);

ALTER TABLE ONLY public.topic_maintenance_community_work
    ADD CONSTRAINT topic_maintenance_community_work_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, topic_id);

ALTER TABLE ONLY public.topic_maintenance_markers
    ADD CONSTRAINT topic_maintenance_markers_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, anchor_kind, anchor_id);

ALTER TABLE ONLY public.topic_maintenance_runs
    ADD CONSTRAINT topic_maintenance_runs_operation_key_key UNIQUE (operation_key);

ALTER TABLE ONLY public.topic_maintenance_runs
    ADD CONSTRAINT topic_maintenance_runs_pkey PRIMARY KEY (run_id);

ALTER TABLE ONLY public.topic_maintenance_sources
    ADD CONSTRAINT topic_maintenance_sources_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, source_kind, source_id);

ALTER TABLE ONLY public.topic_maintenance_state
    ADD CONSTRAINT topic_maintenance_state_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY public.topic_maintenance_teams
    ADD CONSTRAINT topic_maintenance_teams_pkey PRIMARY KEY (team_id, shared_space_id, space_generation);

ALTER TABLE ONLY public.topic_maintenance_windows
    ADD CONSTRAINT topic_maintenance_windows_pkey PRIMARY KEY (window_id);

ALTER TABLE ONLY public.topic_maintenance_windows
    ADD CONSTRAINT topic_maintenance_windows_starts_at_key UNIQUE (starts_at);

ALTER TABLE ONLY public.topic_maintenance_work
    ADD CONSTRAINT topic_maintenance_work_team_id_shared_space_id_space_genera_key UNIQUE NULLS NOT DISTINCT (team_id, shared_space_id, space_generation, stage, topic_id, peer_id);

ALTER TABLE ONLY public.topic_membership_draft_payloads
    ADD CONSTRAINT topic_membership_draft_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version, container, ordinal);

ALTER TABLE ONLY public.topic_membership_revision_payloads
    ADD CONSTRAINT topic_membership_revision_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.topic_memberships
    ADD CONSTRAINT topic_memberships_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id);

ALTER TABLE ONLY public.topic_publications
    ADD CONSTRAINT topic_publications_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, publication_id);

ALTER TABLE ONLY public.topic_publications
    ADD CONSTRAINT topic_publications_team_id_shared_space_id_space_genera_key1 UNIQUE (team_id, shared_space_id, space_generation, operation_key);

ALTER TABLE ONLY public.topic_publications
    ADD CONSTRAINT topic_publications_team_id_shared_space_id_space_generat_key UNIQUE (team_id, shared_space_id, space_generation, revision);

ALTER TABLE ONLY public.topic_record_heads
    ADD CONSTRAINT topic_record_heads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id);

ALTER TABLE ONLY public.topic_record_revisions
    ADD CONSTRAINT topic_record_revisions_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.topic_revision_dependencies
    ADD CONSTRAINT topic_revision_dependencies_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, record_version, dependency_id);

ALTER TABLE ONLY public.topic_revision_payloads
    ADD CONSTRAINT topic_revision_payloads_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.topic_source_dependencies
    ADD CONSTRAINT topic_source_dependencies_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, record_id, record_version, source_kind, source_id);

ALTER TABLE ONLY public.topics
    ADD CONSTRAINT topics_pkey PRIMARY KEY (team_id, shared_space_id, space_generation, topic_id);

ALTER TABLE ONLY public.usage_credential_buckets
    ADD CONSTRAINT usage_credential_buckets_pkey PRIMARY KEY (bucket_start, team_id, credential_id, route, method, status_class);

ALTER TABLE ONLY public.usage_metric_buckets
    ADD CONSTRAINT usage_metric_buckets_pkey PRIMARY KEY (bucket_start, team_id, key_id, route, method, status_class);

ALTER TABLE ONLY public.usage_metric_flushes
    ADD CONSTRAINT usage_metric_flushes_pkey PRIMARY KEY (flush_id);

ALTER TABLE ONLY public.user_portal_sessions
    ADD CONSTRAINT user_portal_sessions_pkey PRIMARY KEY (session_hash);

ALTER TABLE ONLY public.v2_compatibility_markers
    ADD CONSTRAINT v2_compatibility_markers_marker_kind_version_key UNIQUE (marker_kind, version);

ALTER TABLE ONLY public.v2_compatibility_markers
    ADD CONSTRAINT v2_compatibility_markers_pkey PRIMARY KEY (marker_id);

ALTER TABLE ONLY public.v2_migration_checkpoints
    ADD CONSTRAINT v2_migration_checkpoints_pkey PRIMARY KEY (run_id, checkpoint_key);

ALTER TABLE ONLY public.v2_migration_corpus_items
    ADD CONSTRAINT v2_migration_corpus_items_pkey PRIMARY KEY (item_id);

ALTER TABLE ONLY public.v2_migration_corpus_items
    ADD CONSTRAINT v2_migration_corpus_items_run_id_source_kind_source_id_key UNIQUE (run_id, source_kind, source_id);

ALTER TABLE ONLY public.v2_migration_errors
    ADD CONSTRAINT v2_migration_errors_pkey PRIMARY KEY (error_id);

ALTER TABLE ONLY public.v2_migration_exclusions
    ADD CONSTRAINT v2_migration_exclusions_pkey PRIMARY KEY (exclusion_id);

ALTER TABLE ONLY public.v2_migration_exclusions
    ADD CONSTRAINT v2_migration_exclusions_run_id_source_kind_source_id_key UNIQUE (run_id, source_kind, source_id);

ALTER TABLE ONLY public.v2_migration_gate_results
    ADD CONSTRAINT v2_migration_gate_results_pkey PRIMARY KEY (gate_id);

ALTER TABLE ONLY public.v2_migration_gate_results
    ADD CONSTRAINT v2_migration_gate_results_run_id_gate_name_key UNIQUE (run_id, gate_name);

ALTER TABLE ONLY public.v2_migration_operator_actions
    ADD CONSTRAINT v2_migration_operator_actions_pkey PRIMARY KEY (action_id);

ALTER TABLE ONLY public.v2_migration_runs
    ADD CONSTRAINT v2_migration_runs_pkey PRIMARY KEY (run_id);

ALTER TABLE ONLY public.v2_migration_source_maps
    ADD CONSTRAINT v2_migration_source_maps_pkey PRIMARY KEY (map_id);

ALTER TABLE ONLY public.v2_migration_source_maps
    ADD CONSTRAINT v2_migration_source_maps_run_id_source_kind_source_id_targe_key UNIQUE (run_id, source_kind, source_id, target_type, target_id);
