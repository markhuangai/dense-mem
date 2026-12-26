CREATE UNIQUE INDEX actor_identities_system_team_unique ON public.actor_identities USING btree (team_id) WHERE (kind = 'system'::text);

CREATE INDEX audit_export_instance_idx ON public.audit_log USING btree (insertion_xid, "timestamp", id);

CREATE INDEX audit_export_team_idx ON public.audit_log USING btree (team_id, insertion_xid, "timestamp", id);

CREATE INDEX community_placement_operation_idx ON public.community_placement_outcomes USING btree (team_id, shared_space_id, space_generation, operation_id) WHERE (operation_id IS NOT NULL);

CREATE INDEX community_placement_topic_idx ON public.community_placement_outcomes USING btree (team_id, shared_space_id, space_generation, topic_id, topic_version, created_at DESC, outcome_id);

CREATE INDEX control_token_sessions_expiry_idx ON public.control_token_sessions USING btree (expires_at);

CREATE INDEX evidence_conflict_cases_activity_idx ON public.evidence_conflict_cases USING btree (team_id, status, updated_at DESC, conflict_id DESC);

CREATE INDEX evidence_conflict_cases_space_idx ON public.evidence_conflict_cases USING btree (team_id, space_id, space_generation, status, updated_at DESC, conflict_id DESC);

CREATE INDEX evidence_conflict_events_created_at_idx ON public.evidence_conflict_events USING btree (team_id, conflict_id, created_at DESC, ordinal DESC, conflict_event_id DESC);

CREATE INDEX evidence_conflict_events_history_idx ON public.evidence_conflict_events USING btree (team_id, conflict_id, ordinal DESC, conflict_event_id DESC);

CREATE INDEX evidence_conflict_positions_evidence_idx ON public.evidence_conflict_positions USING btree (team_id, canonical_evidence_id, conflict_id);

CREATE INDEX evidence_equivalence_outcomes_assessment_idx ON public.evidence_equivalence_outcomes USING btree (team_id, shared_space_id, space_generation, assessment_id);

CREATE INDEX evidence_equivalence_outcomes_input_idx ON public.evidence_equivalence_outcomes USING btree (team_id, shared_space_id, space_generation, input_hash, created_at DESC, operation_key);

CREATE INDEX evidence_equivalences_members_idx ON public.evidence_equivalences USING gin (members) WHERE (NOT retired);

CREATE INDEX evidence_exact_aliases_canonical_idx ON public.evidence_exact_aliases USING btree (team_id, canonical_fragment_id, alias_fragment_id);

CREATE INDEX evidence_fragments_ingest_idx ON public.evidence_fragments USING btree (team_id, ingest_id, evidence_index);

CREATE INDEX evidence_fragments_source_revision_idx ON public.evidence_fragments USING btree (team_id, source_revision_id, evidence_index) WHERE (source_revision_id IS NOT NULL);

CREATE INDEX evidence_fragments_team_space_idx ON public.evidence_fragments USING btree (team_id, space_id);

CREATE INDEX evidence_lifecycle_events_operation_idx ON public.evidence_lifecycle_events USING btree (team_id, lifecycle_operation_id, created_at, lifecycle_event_id);

CREATE INDEX evidence_lifecycle_events_replacement_idx ON public.evidence_lifecycle_events USING btree (team_id, replacement_fragment_id) WHERE (replacement_fragment_id IS NOT NULL);

CREATE INDEX evidence_lifecycle_events_team_space_idx ON public.evidence_lifecycle_events USING btree (team_id, space_id);

CREATE UNIQUE INDEX evidence_lifecycle_events_terminal_target_unique ON public.evidence_lifecycle_events USING btree (team_id, target_fragment_id);

CREATE UNIQUE INDEX evidence_lifecycle_operations_idempotency_unique ON public.evidence_lifecycle_operations USING btree (team_id, owner_profile_id, idempotency_key);

CREATE INDEX evidence_lifecycle_operations_team_space_idx ON public.evidence_lifecycle_operations USING btree (team_id, space_id);

CREATE INDEX evidence_occurrences_canonical_idx ON public.evidence_occurrences USING btree (team_id, canonical_fragment_id, created_at, occurrence_id);

CREATE INDEX evidence_occurrences_owner_idx ON public.evidence_occurrences USING btree (team_id, owner_profile_id, space_id, space_generation, created_at);

CREATE INDEX evidence_quarantines_status_idx ON public.evidence_quarantines USING btree (team_id, status, created_at);

CREATE INDEX evidence_quarantines_team_space_idx ON public.evidence_quarantines USING btree (team_id, space_id);

CREATE INDEX evidence_security_events_decision_idx ON public.evidence_security_events USING btree (team_id, decision, created_at DESC);

CREATE INDEX evidence_security_events_fragment_idx ON public.evidence_security_events USING btree (team_id, fragment_id, created_at, security_event_id);

CREATE INDEX evidence_security_events_team_space_idx ON public.evidence_security_events USING btree (team_id, space_id);

CREATE INDEX evidence_security_signals_team_space_idx ON public.evidence_security_signals USING btree (team_id, space_id);

CREATE INDEX evidence_source_revisions_team_space_idx ON public.evidence_source_revisions USING btree (team_id, space_id);

CREATE UNIQUE INDEX evidence_source_revisions_token_unique ON public.evidence_source_revisions USING btree (team_id, source_id, revision_token);

CREATE UNIQUE INDEX evidence_sources_owner_key_unique ON public.evidence_sources USING btree (team_id, space_id, owner_profile_id, source_key);

CREATE INDEX evidence_sources_team_space_idx ON public.evidence_sources USING btree (team_id, space_id);

CREATE INDEX historical_organization_assessments_id_idx ON public.historical_organization_assessments USING btree (team_id, shared_space_id, space_generation, assessment_id);

CREATE INDEX historical_organization_assessments_input_idx ON public.historical_organization_assessments USING btree (team_id, shared_space_id, space_generation, input_hash, created_at DESC, operation_key);

CREATE UNIQUE INDEX idx_actor_identities_provider_subject ON public.actor_identities USING btree (provider, subject) WHERE ((provider <> ''::text) AND (subject <> ''::text));

CREATE INDEX idx_actor_identities_team_active ON public.actor_identities USING btree (team_id, active);

CREATE INDEX idx_audit_log_memory_space_timestamp ON public.audit_log USING btree (memory_space_id, "timestamp" DESC) WHERE (memory_space_id IS NOT NULL);

CREATE INDEX idx_audit_log_team_timestamp ON public.audit_log USING btree (team_id, "timestamp" DESC);

CREATE INDEX idx_audit_log_timestamp ON public.audit_log USING btree ("timestamp" DESC);

CREATE UNIQUE INDEX idx_credentials_key_prefix_unique ON public.credentials USING btree (key_prefix) WHERE (key_prefix IS NOT NULL);

CREATE INDEX idx_credentials_owner_identity ON public.credentials USING btree (owner_identity_id) WHERE (owner_identity_id IS NOT NULL);

CREATE UNIQUE INDEX idx_credentials_team_name_unique ON public.credentials USING btree (team_id, lower((name)::text)) WHERE ((kind = 'api_key'::text) AND (status <> 'disabled'::text));

CREATE INDEX idx_credentials_team_status ON public.credentials USING btree (team_id, status, created_at DESC);

CREATE INDEX idx_operation_logs_severity_timestamp ON public.operation_logs USING btree (severity_rank DESC, "timestamp" DESC, id DESC);

CREATE INDEX idx_operation_logs_severity_value_timestamp ON public.operation_logs USING btree (severity, "timestamp" DESC, id DESC);

CREATE INDEX idx_operation_logs_team_timestamp ON public.operation_logs USING btree (team_id, "timestamp" DESC) WHERE (team_id IS NOT NULL);

CREATE INDEX idx_operation_logs_timestamp ON public.operation_logs USING btree ("timestamp" DESC, id DESC);

CREATE INDEX idx_ownership_aliases_canonical ON public.ownership_aliases USING btree (team_id, canonical_identity_id);

CREATE INDEX idx_recall_feedback_events_contract_created_at ON public.recall_feedback_events USING btree (contract_version, created_at DESC) WHERE (contract_version <> ''::text);

CREATE INDEX idx_recall_feedback_events_created_at ON public.recall_feedback_events USING btree (created_at DESC, recall_id DESC);

CREATE INDEX idx_recall_feedback_events_feedback_at ON public.recall_feedback_events USING btree (feedback_at DESC) WHERE (feedback_at IS NOT NULL);

CREATE INDEX idx_recall_feedback_events_negative_flags ON public.recall_feedback_events USING btree (missing_context, irrelevant, created_at DESC) WHERE ((missing_context IS TRUE) OR (irrelevant IS TRUE));

CREATE INDEX idx_recall_feedback_events_profile_created_at ON public.recall_feedback_events USING btree (profile_id, created_at DESC) WHERE (profile_id IS NOT NULL);

CREATE INDEX idx_recall_feedback_events_quality_created_at ON public.recall_feedback_events USING btree (quality, created_at DESC) WHERE (quality <> ''::text);

CREATE INDEX idx_recall_feedback_events_search_state_created_at ON public.recall_feedback_events USING btree (search_state, created_at DESC) WHERE (search_state <> ''::text);

CREATE INDEX idx_recall_feedback_events_team_created_at ON public.recall_feedback_events USING btree (team_id, created_at DESC) WHERE (team_id IS NOT NULL);

CREATE INDEX idx_security_ip_bans_active ON public.security_ip_bans USING btree (ip) WHERE (revoked_at IS NULL);

CREATE INDEX idx_security_ip_bans_expires_at ON public.security_ip_bans USING btree (expires_at) WHERE (expires_at IS NOT NULL);

CREATE INDEX idx_sso_control_admin_groups_provider_active ON public.sso_control_admin_groups USING btree (provider_id, group_id) WHERE (enabled AND (retired_at IS NULL));

CREATE INDEX idx_sso_control_oauth_states_expiry ON public.sso_control_oauth_states USING btree (expires_at);

CREATE INDEX idx_sso_control_sessions_expiry ON public.sso_control_sessions USING btree (expires_at);

CREATE UNIQUE INDEX idx_sso_directory_connectors_oauth_client_id_unique ON public.sso_directory_connectors USING btree (oauth_client_id) WHERE (oauth_client_id <> ''::text);

CREATE INDEX idx_sso_directory_group_bindings_team ON public.sso_directory_group_bindings USING btree (team_id);

CREATE INDEX idx_sso_directory_group_memberships_user ON public.sso_directory_group_memberships USING btree (connector_id, user_id);

CREATE UNIQUE INDEX idx_sso_directory_groups_connector_external_id_unique ON public.sso_directory_groups USING btree (connector_id, external_id) WHERE (external_id <> ''::text);

CREATE INDEX idx_sso_directory_oauth_tokens_expires_at ON public.sso_directory_oauth_tokens USING btree (expires_at);

CREATE UNIQUE INDEX idx_sso_directory_users_connector_external_id_unique ON public.sso_directory_users USING btree (connector_id, external_id) WHERE (external_id <> ''::text);

CREATE UNIQUE INDEX idx_sso_directory_users_connector_username_unique ON public.sso_directory_users USING btree (connector_id, lower(user_name));

CREATE INDEX idx_sso_group_mappings_provider_group ON public.sso_group_mappings USING btree (provider_id, group_id) WHERE (enabled = true);

CREATE UNIQUE INDEX idx_sso_identities_provider_external_id_unique ON public.sso_identities USING btree (provider_id, external_id) WHERE (external_id <> ''::text);

CREATE INDEX idx_sso_identities_provider_subject ON public.sso_identities USING btree (provider_id, subject);

CREATE INDEX idx_sso_oauth_states_expires_at ON public.sso_oauth_states USING btree (expires_at);

CREATE UNIQUE INDEX idx_sso_providers_active_oauth_issuer_unique ON public.sso_providers USING btree (issuer_url) WHERE ((enabled = true) AND (retired_at IS NULL) AND (protected_resource_config @> '{"enabled": true}'::jsonb));

CREATE UNIQUE INDEX idx_sso_providers_name_unique ON public.sso_providers USING btree (lower((name)::text));

CREATE INDEX idx_sso_sessions_expires_at ON public.sso_sessions USING btree (expires_at);

CREATE INDEX idx_sso_sessions_identity_id ON public.sso_sessions USING btree (identity_id);

CREATE INDEX idx_team_memberships_sso_provider ON public.team_memberships USING btree (sso_provider_id, team_id, status) WHERE (sso_provider_id IS NOT NULL);

CREATE INDEX idx_team_memberships_team_status ON public.team_memberships USING btree (team_id, status, team_admin);

CREATE UNIQUE INDEX idx_teams_directory_managed_group_unique ON public.teams USING btree (directory_connector_id, directory_group_id) WHERE directory_managed;

CREATE UNIQUE INDEX idx_teams_name_unique_active ON public.teams USING btree (lower((name)::text)) WHERE (deleted_at IS NULL);

CREATE INDEX idx_usage_credential_buckets_credential_time ON public.usage_credential_buckets USING btree (credential_id, bucket_start DESC);

CREATE INDEX idx_usage_credential_buckets_team_time ON public.usage_credential_buckets USING btree (team_id, bucket_start DESC);

CREATE INDEX idx_usage_metric_buckets_bucket_start ON public.usage_metric_buckets USING btree (bucket_start DESC);

CREATE INDEX idx_usage_metric_buckets_key_bucket ON public.usage_metric_buckets USING btree (key_id, bucket_start DESC);

CREATE INDEX idx_usage_metric_buckets_team_bucket ON public.usage_metric_buckets USING btree (team_id, bucket_start DESC);

CREATE INDEX idx_usage_metric_flushes_created_at ON public.usage_metric_flushes USING btree (created_at);

CREATE INDEX idx_user_portal_sessions_expires_at ON public.user_portal_sessions USING btree (expires_at);

CREATE INDEX idx_user_portal_sessions_key_id ON public.user_portal_sessions USING btree (key_id);

CREATE INDEX idx_v2_compatibility_markers_kind_created ON public.v2_compatibility_markers USING btree (marker_kind, created_at DESC);

CREATE INDEX idx_v2_migration_corpus_run_outcome ON public.v2_migration_corpus_items USING btree (run_id, outcome, updated_at DESC);

CREATE INDEX idx_v2_migration_corpus_team_owner ON public.v2_migration_corpus_items USING btree (run_id, team_id, owner_profile_id, outcome);

CREATE INDEX idx_v2_migration_errors_run_phase ON public.v2_migration_errors USING btree (run_id, phase, created_at DESC);

CREATE INDEX idx_v2_migration_operator_actions_run_created ON public.v2_migration_operator_actions USING btree (run_id, created_at DESC);

CREATE UNIQUE INDEX idx_v2_migration_runs_single_active ON public.v2_migration_runs USING btree ((true)) WHERE (state = ANY (ARRAY['required'::text, 'preflight'::text, 'ready'::text, 'running'::text, 'paused_retryable'::text, 'verifying'::text, 'ready_to_cutover'::text]));

CREATE INDEX idx_v2_migration_runs_state_updated ON public.v2_migration_runs USING btree (state, updated_at DESC);

CREATE UNIQUE INDEX knowledge_ingests_idempotency_unique ON public.knowledge_ingests USING btree (team_id, owner_profile_id, idempotency_key) WHERE ((idempotency_key <> ''::text) AND (status <> 'failed'::text));

CREATE INDEX knowledge_ingests_team_space_idx ON public.knowledge_ingests USING btree (team_id, space_id);

CREATE INDEX knowledge_ingests_team_status_created_idx ON public.knowledge_ingests USING btree (team_id, status, created_at, ingest_id);

CREATE INDEX knowledge_ingests_telemetry_remember_backfill_idx ON public.knowledge_ingests USING btree (team_id, ingest_id) WHERE (((metadata ->> '_dense_mem_telemetry_origin'::text) = 'remember'::text) OR ((NULLIF((metadata ->> 'contract_version'::text), ''::text) IS NOT NULL) AND (jsonb_typeof((metadata -> 'actor'::text)) = 'object'::text) AND ((metadata #>> '{actor,team_id}'::text[]) = (team_id)::text) AND ((metadata #>> '{actor,profile_id}'::text[]) = (owner_profile_id)::text)));

CREATE UNIQUE INDEX memory_spaces_membership_active_unique ON public.memory_spaces USING btree (team_id, owner_membership_id) WHERE ((kind = 'private'::text) AND (NOT migration_archive) AND (lifecycle_state <> 'retired'::text));

CREATE INDEX memory_spaces_team_kind_idx ON public.memory_spaces USING btree (team_id, kind, id);

CREATE UNIQUE INDEX memory_spaces_team_shared_unique ON public.memory_spaces USING btree (team_id) WHERE (kind = 'team_shared'::text);

CREATE INDEX oauth_access_tokens_expires_at_idx ON public.oauth_access_tokens USING btree (expires_at);

CREATE INDEX oauth_access_tokens_grant_id_idx ON public.oauth_access_tokens USING btree (grant_id);

CREATE INDEX oauth_auth_requests_client_id_idx ON public.oauth_auth_requests USING btree (client_id);

CREATE INDEX oauth_auth_requests_expires_at_idx ON public.oauth_auth_requests USING btree (expires_at);

CREATE INDEX oauth_auth_requests_requested_team_idx ON public.oauth_auth_requests USING btree (requested_team_id) WHERE (requested_team_id IS NOT NULL);

CREATE INDEX oauth_authorization_codes_credential_id_idx ON public.oauth_authorization_codes USING btree (credential_id) WHERE (credential_id IS NOT NULL);

CREATE INDEX oauth_authorization_codes_expires_at_idx ON public.oauth_authorization_codes USING btree (expires_at);

CREATE INDEX oauth_authorization_codes_issued_grant_id_idx ON public.oauth_authorization_codes USING btree (issued_grant_id) WHERE (issued_grant_id IS NOT NULL);

CREATE INDEX oauth_authorization_codes_team_id_idx ON public.oauth_authorization_codes USING btree (team_id);

CREATE INDEX oauth_clients_registration_kind_idx ON public.oauth_clients USING btree (registration_kind, created_at);

CREATE INDEX oauth_grants_client_id_idx ON public.oauth_grants USING btree (client_id);

CREATE INDEX oauth_grants_credential_id_idx ON public.oauth_grants USING btree (credential_id) WHERE (credential_id IS NOT NULL);

CREATE INDEX oauth_grants_expires_at_idx ON public.oauth_grants USING btree (expires_at);

CREATE INDEX oauth_grants_identity_id_idx ON public.oauth_grants USING btree (identity_id);

CREATE INDEX oauth_grants_membership_id_idx ON public.oauth_grants USING btree (membership_id);

CREATE INDEX oauth_grants_revoked_at_idx ON public.oauth_grants USING btree (revoked_at) WHERE (revoked_at IS NOT NULL);

CREATE INDEX oauth_grants_sso_provider_id_idx ON public.oauth_grants USING btree (sso_provider_id) WHERE (sso_provider_id IS NOT NULL);

CREATE INDEX oauth_grants_team_created_idx ON public.oauth_grants USING btree (team_id, created_at DESC);

CREATE INDEX oauth_refresh_tokens_expires_at_idx ON public.oauth_refresh_tokens USING btree (expires_at);

CREATE INDEX oauth_refresh_tokens_grant_id_idx ON public.oauth_refresh_tokens USING btree (grant_id);

CREATE INDEX oauth_refresh_tokens_parent_token_id_idx ON public.oauth_refresh_tokens USING btree (parent_token_id) WHERE (parent_token_id IS NOT NULL);

CREATE INDEX oauth_refresh_tokens_replaced_by_token_id_idx ON public.oauth_refresh_tokens USING btree (replaced_by_token_id) WHERE (replaced_by_token_id IS NOT NULL);

CREATE INDEX operation_logs_correlation_timestamp_idx ON public.operation_logs USING btree (correlation_id, "timestamp" DESC, id DESC) WHERE ((octet_length(correlation_id) >= 1) AND (octet_length(correlation_id) <= 128));

CREATE INDEX operation_logs_event_timestamp_idx ON public.operation_logs USING btree (message, "timestamp" DESC, id DESC);

CREATE INDEX operation_logs_reference_columns_timestamp_idx ON public.operation_logs USING btree (reference_type, reference_id, "timestamp" DESC, id DESC) WHERE ((reference_type IS NOT NULL) AND (reference_id IS NOT NULL));

CREATE INDEX operation_logs_team_invocation_id_timestamp_idx ON public.operation_logs USING btree (team_id, invocation_id, "timestamp" DESC, id DESC) WHERE (invocation_id IS NOT NULL);

CREATE INDEX private_memory_erasure_claim_idx ON public.private_memory_erasure_operations USING btree (status, next_attempt_at, lease_until, requested_at, id) WHERE (status = ANY (ARRAY['queued'::text, 'processing'::text]));

CREATE INDEX private_memory_erasure_idempotency_operation_idx ON public.private_memory_erasure_idempotency_keys USING btree (operation_id);

CREATE UNIQUE INDEX private_memory_erasure_idempotency_unique ON public.private_memory_erasure_operations USING btree (idempotency_scope_hash);

CREATE UNIQUE INDEX private_memory_erasure_space_active_unique ON public.private_memory_erasure_operations USING btree (space_id) WHERE ((space_id IS NOT NULL) AND (status = ANY (ARRAY['queued'::text, 'processing'::text])));

CREATE UNIQUE INDEX private_memory_legal_holds_active_unique ON public.private_memory_legal_holds USING btree (space_id) WHERE (released_at IS NULL);

CREATE INDEX private_memory_legal_holds_team_space_idx ON public.private_memory_legal_holds USING btree (team_id, space_id, placed_at DESC);

CREATE INDEX private_memory_migration_destination ON public.private_memory_migration_records USING btree (team_id, destination_space_id, source_table);

CREATE INDEX private_memory_migration_handle_lookup ON public.private_memory_migration_records USING btree (team_id, source_table, ((source_key ->> 1)), destination_membership_id) WHERE ((NOT sealed) AND (purged_at IS NULL));

CREATE INDEX private_memory_migration_original_owners ON public.private_memory_migration_records USING gin (original_membership_ids);

CREATE INDEX private_memory_migration_remaining ON public.private_memory_migration_records USING btree (supporting_copy, source_table, record_id) WHERE (NOT completed);

CREATE UNIQUE INDEX private_memory_retention_runs_idempotency_unique ON public.private_memory_retention_runs USING btree (idempotency_scope_hash);

CREATE INDEX private_memory_retention_runs_started_idx ON public.private_memory_retention_runs USING btree (started_at DESC, id DESC);

CREATE INDEX recall_feedback_events_team_space_idx ON public.recall_feedback_events USING btree (team_id, space_id);

CREATE INDEX recall_heading_vectors_body ON public.recall_heading_vectors USING btree (team_id, fragment_id, embedding_contract_id);

CREATE INDEX recall_heading_vectors_space ON public.recall_heading_vectors USING btree (team_id, space_id, space_generation);

CREATE INDEX remember_attempt_diagnostics_attempt_idx ON public.remember_attempt_diagnostics USING btree (team_id, attempt_id, sequence_no);

CREATE INDEX remember_attempt_diagnostics_expiry_idx ON public.remember_attempt_diagnostics USING btree (expires_at);

CREATE INDEX remember_attempt_events_attempt_idx ON public.remember_attempt_events USING btree (team_id, attempt_id, sequence_no);

CREATE UNIQUE INDEX remember_attempts_canonical_key_idx ON public.remember_attempts USING btree (team_id, owner_profile_id, idempotency_key) WHERE (outcome = ANY (ARRAY['completed'::text, 'rejected'::text, 'quarantined'::text]));

CREATE INDEX remember_attempts_diagnostics_created_idx ON public.remember_attempts USING btree (team_id, created_at DESC, attempt_id DESC);

CREATE INDEX remember_attempts_diagnostics_global_created_idx ON public.remember_attempts USING btree (created_at DESC, attempt_id DESC, team_id);

CREATE INDEX remember_attempts_diagnostics_global_outcome_created_idx ON public.remember_attempts USING btree (outcome, created_at DESC, attempt_id DESC, team_id);

CREATE INDEX remember_attempts_diagnostics_outcome_created_idx ON public.remember_attempts USING btree (team_id, outcome, created_at DESC, attempt_id DESC);

CREATE INDEX remember_attempts_expiry_idx ON public.remember_attempts USING btree (expires_at) WHERE (expires_at IS NOT NULL);

CREATE INDEX remember_attempts_failed_retryable_idx ON public.remember_attempts USING btree (team_id, owner_profile_id, idempotency_key, created_at DESC, attempt_id DESC) WHERE ((outcome = 'failed'::text) AND COALESCE(retryable, true));

CREATE INDEX remember_attempts_idempotency_key_idx ON public.remember_attempts USING btree (team_id, owner_profile_id, idempotency_key, created_at DESC, attempt_id DESC);

CREATE INDEX remember_attempts_owner_created_idx ON public.remember_attempts USING btree (team_id, owner_profile_id, created_at DESC, attempt_id DESC);

CREATE INDEX remember_failure_artifacts_attempt_idx ON public.remember_failure_artifacts USING btree (team_id, attempt_id, captured_at);

CREATE INDEX remember_failure_artifacts_expiry_idx ON public.remember_failure_artifacts USING btree (expires_at);

CREATE INDEX remember_headings_due ON public.remember_headings USING btree (COALESCE(retry_at, checked_at), team_id, source_item_id) WHERE ((status = ANY (ARRAY['pending'::text, 'failed'::text, 'excluded'::text])) AND (attempts < 5));

CREATE INDEX remember_headings_space ON public.remember_headings USING btree (team_id, space_id, space_generation);

CREATE INDEX remember_invocation_diagnostics_created_idx ON public.remember_invocation_diagnostics USING btree (team_id, created_at DESC, invocation_id DESC);

CREATE INDEX remember_invocation_diagnostics_expiry_idx ON public.remember_invocation_diagnostics USING btree (expires_at);

CREATE INDEX remember_invocation_diagnostics_space_idx ON public.remember_invocation_diagnostics USING btree (space_id, expires_at);

CREATE INDEX search_documents_contract_state_idx ON public.search_documents USING btree (team_id, embedding_contract_id, search_state, source_kind);

CREATE INDEX search_documents_fts_idx ON public.search_documents USING gin (search_tsv);

CREATE INDEX search_documents_source_idx ON public.search_documents USING btree (team_id, source_kind, source_id, source_version DESC);

CREATE INDEX search_documents_state_idx ON public.search_documents USING btree (team_id, search_state, updated_at DESC, search_document_id);

CREATE INDEX search_documents_team_space_idx ON public.search_documents USING btree (team_id, space_id);

CREATE UNIQUE INDEX search_projection_generations_current_unique ON public.search_projection_generations USING btree (team_id, source_kind, projection_format_version) WHERE (state = 'current'::text);

CREATE INDEX search_projection_generations_state_idx ON public.search_projection_generations USING btree (team_id, source_kind, projection_format_version, state);

CREATE INDEX search_reconciliation_runs_updated_idx ON public.search_reconciliation_runs USING btree (updated_at DESC, reconciliation_run_id DESC);

CREATE INDEX semantic_assessments_owner_created_idx ON public.semantic_assessments USING btree (team_id, owner_profile_id, created_at DESC, semantic_assessment_id DESC);

CREATE INDEX session_events_context_idx ON public.session_events USING btree (team_id, space_id, created_at DESC, identity_hash);

CREATE INDEX session_events_session_context_idx ON public.session_events USING btree (team_id, space_id, owner_profile_id, space_generation, md5(framework), md5(app_name), md5(user_id), md5(session_id), created_at DESC, event_index DESC) WHERE (result IS NOT NULL);

CREATE INDEX session_submission_diagnostics_expiry_idx ON public.session_submission_diagnostics USING btree (expires_at, diagnostic_id);

CREATE INDEX team_transfer_due_jobs ON public.team_transfer_jobs USING btree (next_attempt_at, lease_until, created_at, id) WHERE (phase = ANY (ARRAY['awaiting_source_approval'::text, 'snapshotting'::text, 'downloading'::text, 'validating'::text, 'rebuilding'::text, 'preparing'::text, 'awaiting_handoff'::text, 'released'::text]));

CREATE INDEX team_transfer_fragment_disposal ON public.team_transfer_fragments USING btree (job_id, copy_id);

CREATE INDEX team_transfer_nonce_expiry ON public.team_transfer_nonces USING btree (expires_at);

CREATE UNIQUE INDEX team_transfer_one_current_review ON public.team_transfer_reviews USING btree (pairing_id) WHERE ((NOT superseded) AND (consumed_by IS NULL));

CREATE UNIQUE INDEX team_transfer_one_live_team ON public.team_transfer_jobs USING btree (team_id) WHERE (phase <> 'aborted'::text);

CREATE INDEX team_transfer_privacy_due ON public.team_transfer_privacy_operations USING btree (next_attempt_at, id) WHERE (phase <> 'completed'::text);

CREATE UNIQUE INDEX team_transfer_privacy_local_operation ON public.team_transfer_privacy_operations USING btree (job_id, local_operation_id) WHERE (local_operation_id IS NOT NULL);

CREATE UNIQUE INDEX team_transfer_privacy_staging_disposal ON public.team_transfer_privacy_operations USING btree (job_id, kind) WHERE (kind = 'staging_disposal'::text);

CREATE UNIQUE INDEX topic_active_membership_pair_idx ON public.topic_record_heads USING btree (team_id, shared_space_id, space_generation, evidence_id, topic_id) WHERE ((kind = 'assignment'::text) AND (NOT retired));

CREATE INDEX topic_assessment_dependencies_idx ON public.historical_organization_assessments USING gin (((body -> 'dependencies'::text)) jsonb_path_ops);

CREATE INDEX topic_assignment_evidence_idx ON public.topic_assignment_outcomes USING btree (team_id, shared_space_id, space_generation, evidence_id, created_at DESC, outcome_id);

CREATE INDEX topic_assignment_operation_idx ON public.topic_assignment_outcomes USING btree (team_id, shared_space_id, space_generation, operation_id) WHERE (operation_id IS NOT NULL);

CREATE INDEX topic_drafts_page_idx ON public.topic_draft_heads USING btree (team_id, shared_space_id, space_generation, owner_profile_id, draft_id);

CREATE INDEX topic_embeddings_consolidation_pending_idx ON public.topic_embeddings USING btree (team_id, shared_space_id, space_generation, topic_id) WHERE consolidation_pending;

CREATE INDEX topic_embeddings_pending_idx ON public.topics USING btree (team_id, shared_space_id, space_generation, topic_id) WHERE (NOT retired);

CREATE INDEX topic_evidence_seek_idx ON public.evidence_fragments USING btree (team_id, space_id, space_generation, fragment_id);

CREATE INDEX topic_heads_names_idx ON public.topic_record_heads USING gin (names);

CREATE INDEX topic_heads_page_idx ON public.topic_record_heads USING btree (team_id, shared_space_id, space_generation, kind, record_id);

CREATE INDEX topic_ingest_evidence_seek_idx ON public.evidence_fragments USING btree (team_id, space_id, space_generation, ingest_id, fragment_id);

CREATE INDEX topic_maintenance_attempts_unreconciled_idx ON public.topic_maintenance_attempts USING btree (batch_id) WHERE (reconciled_at IS NULL);

CREATE INDEX topic_maintenance_attempts_window_idx ON public.topic_maintenance_attempts USING btree (window_id);

CREATE INDEX topic_maintenance_batch_admission_idx ON public.topic_maintenance_batches USING btree (status, lease_until);

CREATE INDEX topic_maintenance_batch_team_idx ON public.topic_maintenance_batches USING btree (team_id, shared_space_id, space_generation, lease_until) WHERE (status = 'running'::text);

CREATE INDEX topic_maintenance_batches_running_run_idx ON public.topic_maintenance_batches USING btree (run_id) WHERE (status = 'running'::text);

CREATE INDEX topic_maintenance_community_parent_idx ON public.topic_maintenance_community_work USING btree (team_id, shared_space_id, space_generation, parent_topic_id, parent_topic_version) WHERE (parent_topic_id IS NOT NULL);

CREATE INDEX topic_maintenance_community_ready_idx ON public.topic_maintenance_community_work USING btree (team_id, shared_space_id, space_generation, ready_at, topic_id) WHERE (ready_at IS NOT NULL);

CREATE INDEX topic_maintenance_due_idx ON public.topic_maintenance_teams USING btree (next_discovery_at, last_turn, team_id);

CREATE UNIQUE INDEX topic_maintenance_live_community_idx ON public.topic_maintenance_batches USING btree (team_id, shared_space_id, space_generation, community_topic_id) WHERE ((status = 'running'::text) AND (community_topic_id IS NOT NULL));

CREATE INDEX topic_maintenance_markers_pending_idx ON public.topic_maintenance_markers USING btree (team_id, shared_space_id, space_generation, marker_sequence);

CREATE INDEX topic_maintenance_runs_pending_idx ON public.topic_maintenance_runs USING btree (window_id, created_at, run_id) WHERE (status = ANY (ARRAY['pending'::text, 'running'::text]));

CREATE INDEX topic_maintenance_sources_equiv_failed_run_idx ON public.topic_maintenance_sources USING btree (equivalence_last_run_id) WHERE (eligible AND (equivalence_status = 'failed'::text));

CREATE INDEX topic_maintenance_sources_equiv_pending_idx ON public.topic_maintenance_sources USING btree (team_id, shared_space_id, space_generation, source_id) WHERE (eligible AND (equivalence_status = ANY (ARRAY['pending'::text, 'failed'::text])));

CREATE INDEX topic_maintenance_sources_failed_run_idx ON public.topic_maintenance_sources USING btree (last_run_id) WHERE (eligible AND (status = 'failed'::text));

CREATE INDEX topic_maintenance_sources_fts_idx ON public.topic_maintenance_sources USING gin (search_tsv);

CREATE INDEX topic_maintenance_sources_meaning_idx ON public.topic_maintenance_sources USING btree (team_id, shared_space_id, space_generation, source_kind, meaning_key) WHERE eligible;

CREATE INDEX topic_maintenance_sources_pending_idx ON public.topic_maintenance_sources USING btree (team_id, shared_space_id, space_generation, pending_at, source_kind, source_id) WHERE (status = ANY (ARRAY['pending'::text, 'budget_deferred'::text]));

CREATE INDEX topic_maintenance_vocabulary_idx ON public.topic_maintenance_sources USING gin (vocabulary_words);

CREATE INDEX topic_membership_peers_idx ON public.topic_record_heads USING btree (team_id, shared_space_id, space_generation, topic_id, evidence_id) WHERE ((kind = 'assignment'::text) AND (NOT retired));

CREATE UNIQUE INDEX topic_memberships_active_idx ON public.topic_memberships USING btree (team_id, shared_space_id, space_generation, evidence_id, topic_id) WHERE (NOT retired);

CREATE INDEX topic_memberships_topic_idx ON public.topic_memberships USING btree (team_id, shared_space_id, space_generation, topic_id, evidence_id) WHERE (NOT retired);

CREATE INDEX topic_revisions_lookup_idx ON public.topic_revision_dependencies USING btree (team_id, shared_space_id, space_generation, dependency_id);

CREATE INDEX topic_source_evidence_seek_idx ON public.evidence_fragments USING btree (team_id, space_id, space_generation, source_id, fragment_id);

CREATE INDEX topic_sources_lookup_idx ON public.topic_source_dependencies USING btree (team_id, shared_space_id, space_generation, source_kind, source_id);

CREATE INDEX topic_work_batch ON public.topic_maintenance_work USING btree (batch_id) WHERE (state = 'active'::text);

CREATE INDEX topic_work_dependencies ON public.topic_maintenance_work USING gin (dependencies) WHERE (state = 'waiting'::text);

CREATE INDEX topic_work_due ON public.topic_maintenance_work USING btree (next_at) WHERE (next_at IS NOT NULL);

CREATE INDEX topic_work_run ON public.topic_maintenance_work USING btree (run_id, stage, topic_id) WHERE (state = 'failed'::text);

CREATE INDEX topics_fts_idx ON public.topics USING gin (search_tsv);

CREATE INDEX topics_parent_idx ON public.topics USING btree (team_id, shared_space_id, space_generation, parent_topic_id) WHERE ((NOT retired) AND (parent_topic_id IS NOT NULL));

CREATE INDEX v2_migration_corpus_run_ingest_idx ON public.v2_migration_corpus_items USING btree (run_id, team_id, ingest_id) WHERE (ingest_id IS NOT NULL);
