ALTER TABLE ONLY public.actor_identities
    ADD CONSTRAINT actor_identities_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_memory_space_id_fkey FOREIGN KEY (memory_space_id) REFERENCES public.memory_spaces(id) ON DELETE SET NULL NOT VALID;

ALTER TABLE ONLY public.community_placement_outcomes
    ADD CONSTRAINT community_placement_outcomes_team_id_shared_space_id_spac_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, parent_topic_id, parent_topic_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE CASCADE;

ALTER TABLE ONLY public.community_placement_outcomes
    ADD CONSTRAINT community_placement_outcomes_team_id_shared_space_id_space_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id, topic_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE CASCADE;

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_actor_identity_id_fkey FOREIGN KEY (actor_identity_id) REFERENCES public.actor_identities(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_owner_identity_id_fkey FOREIGN KEY (owner_identity_id) REFERENCES public.actor_identities(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.data_migration_checkpoints
    ADD CONSTRAINT data_migration_checkpoints_migration_version_fkey FOREIGN KEY (migration_version) REFERENCES public.data_migration_runs(migration_version);

ALTER TABLE ONLY public.search_reconciliation_runs
    ADD CONSTRAINT embedding_reconciliation_runs_embedding_contract_id_embedd_fkey FOREIGN KEY (embedding_contract_id, embedding_dimensions) REFERENCES public.embedding_contracts(embedding_contract_id, dimensions) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_cases
    ADD CONSTRAINT evidence_conflict_cases_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_events
    ADD CONSTRAINT evidence_conflict_events_team_id_conflict_id_fkey FOREIGN KEY (team_id, conflict_id) REFERENCES public.evidence_conflict_cases(team_id, conflict_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_events
    ADD CONSTRAINT evidence_conflict_events_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_team_id_canonical_evidence_id__fkey FOREIGN KEY (team_id, canonical_evidence_id, canonical_owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_team_id_conflict_id_fkey FOREIGN KEY (team_id, conflict_id) REFERENCES public.evidence_conflict_cases(team_id, conflict_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_team_id_occurrence_id_occurren_fkey FOREIGN KEY (team_id, occurrence_id, occurrence_owner_profile_id) REFERENCES public.evidence_occurrences(team_id, occurrence_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_conflict_positions
    ADD CONSTRAINT evidence_conflict_positions_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_equivalence_outcomes
    ADD CONSTRAINT evidence_equivalence_outcomes_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_equivalences
    ADD CONSTRAINT evidence_equivalences_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.evidence_equivalences
    ADD CONSTRAINT evidence_equivalences_team_id_shared_space_id_space_genera_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.evidence_exact_aliases
    ADD CONSTRAINT evidence_exact_aliases_team_id_alias_fragment_id_alias_own_fkey FOREIGN KEY (team_id, alias_fragment_id, alias_owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_exact_aliases
    ADD CONSTRAINT evidence_exact_aliases_team_id_canonical_fragment_id_canon_fkey FOREIGN KEY (team_id, canonical_fragment_id, canonical_owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_exact_aliases
    ADD CONSTRAINT evidence_exact_aliases_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_ingest_id_fkey FOREIGN KEY (team_id, ingest_id) REFERENCES public.knowledge_ingests(team_id, ingest_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_ingest_id_owner_profile_id_fkey FOREIGN KEY (team_id, ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_source_id_fkey FOREIGN KEY (team_id, source_id) REFERENCES public.evidence_sources(team_id, source_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_source_id_owner_profile_id_fkey FOREIGN KEY (team_id, source_id, owner_profile_id) REFERENCES public.evidence_sources(team_id, source_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_source_id_source_revision_id_ow_fkey FOREIGN KEY (team_id, source_id, source_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_id, source_revision_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_fragments
    ADD CONSTRAINT evidence_fragments_team_id_source_revision_id_fkey FOREIGN KEY (team_id, source_revision_id) REFERENCES public.evidence_source_revisions(team_id, source_revision_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_replacement_occurrence_fkey FOREIGN KEY (team_id, replacement_occurrence_id, owner_profile_id) REFERENCES public.evidence_occurrences(team_id, occurrence_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_target_occurrence_fkey FOREIGN KEY (team_id, target_occurrence_id, owner_profile_id) REFERENCES public.evidence_occurrences(team_id, occurrence_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_team_id_lifecycle_operation_id_o_fkey FOREIGN KEY (team_id, lifecycle_operation_id, owner_profile_id) REFERENCES public.evidence_lifecycle_operations(team_id, lifecycle_operation_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_team_id_replacement_fragment_id__fkey FOREIGN KEY (team_id, replacement_fragment_id, owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_events_team_id_target_fragment_id_owner_fkey FOREIGN KEY (team_id, target_fragment_id, owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_actor_profile_fk FOREIGN KEY (team_id, actor_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_operations
    ADD CONSTRAINT evidence_lifecycle_operations_team_id_replacement_ingest_i_fkey FOREIGN KEY (team_id, replacement_ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_lifecycle_events
    ADD CONSTRAINT evidence_lifecycle_replacement_item_fk FOREIGN KEY (team_id, replacement_source_item_id, owner_profile_id) REFERENCES public.remember_submitted_items(team_id, source_item_id, owner_profile_id) DEFERRABLE;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_canonical_fragment_id_canonic_fkey FOREIGN KEY (team_id, canonical_fragment_id, canonical_owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_ingest_id_owner_profile_id_fkey FOREIGN KEY (team_id, ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_source_id_owner_profile_id_fkey FOREIGN KEY (team_id, source_id, owner_profile_id) REFERENCES public.evidence_sources(team_id, source_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_source_id_source_revision_id__fkey FOREIGN KEY (team_id, source_id, source_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_id, source_revision_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_source_revision_id_owner_prof_fkey FOREIGN KEY (team_id, source_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_revision_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_occurrences
    ADD CONSTRAINT evidence_occurrences_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_fragment_id_fkey FOREIGN KEY (team_id, fragment_id) REFERENCES public.evidence_fragments(team_id, fragment_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_fragment_id_ingest_id_owner_p_fkey FOREIGN KEY (team_id, fragment_id, ingest_id, owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_ingest_id_fkey FOREIGN KEY (team_id, ingest_id) REFERENCES public.knowledge_ingests(team_id, ingest_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_ingest_id_owner_profile_id_fkey FOREIGN KEY (team_id, ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_quarantines
    ADD CONSTRAINT evidence_quarantines_team_id_released_by_profile_id_fkey FOREIGN KEY (team_id, released_by_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_evidence_owner_fkey FOREIGN KEY (team_id, fragment_id, evidence_owner_profile_id) REFERENCES public.evidence_fragments(team_id, fragment_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_occurrence_fkey FOREIGN KEY (team_id, occurrence_id, owner_profile_id) REFERENCES public.evidence_occurrences(team_id, occurrence_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_team_id_actor_profile_id_fkey FOREIGN KEY (team_id, actor_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_team_id_fragment_id_fkey FOREIGN KEY (team_id, fragment_id) REFERENCES public.evidence_fragments(team_id, fragment_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_team_id_ingest_id_fkey FOREIGN KEY (team_id, ingest_id) REFERENCES public.knowledge_ingests(team_id, ingest_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_team_id_ingest_id_owner_profile_i_fkey FOREIGN KEY (team_id, ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_events
    ADD CONSTRAINT evidence_security_events_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_team_id_security_event_id_fkey FOREIGN KEY (team_id, security_event_id) REFERENCES public.evidence_security_events(team_id, security_event_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.evidence_security_signals
    ADD CONSTRAINT evidence_security_signals_team_id_security_event_id_owner__fkey FOREIGN KEY (team_id, security_event_id, owner_profile_id) REFERENCES public.evidence_security_events(team_id, security_event_id, owner_profile_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_team_id_source_id_fkey FOREIGN KEY (team_id, source_id) REFERENCES public.evidence_sources(team_id, source_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_team_id_source_id_owner_profile__fkey FOREIGN KEY (team_id, source_id, owner_profile_id) REFERENCES public.evidence_sources(team_id, source_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_team_id_source_id_supersedes_rev_fkey FOREIGN KEY (team_id, source_id, supersedes_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_id, source_revision_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_source_revisions
    ADD CONSTRAINT evidence_source_revisions_team_id_supersedes_revision_id_fkey FOREIGN KEY (team_id, supersedes_revision_id) REFERENCES public.evidence_source_revisions(team_id, source_revision_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_sources
    ADD CONSTRAINT evidence_sources_current_revision_fk FOREIGN KEY (team_id, source_id, current_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_id, source_revision_id, owner_profile_id) DEFERRABLE;

ALTER TABLE ONLY public.evidence_sources
    ADD CONSTRAINT evidence_sources_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_sources
    ADD CONSTRAINT evidence_sources_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.heading_maintenance
    ADD CONSTRAINT heading_cursor_cleanup FOREIGN KEY (cursor_team, cursor_item) REFERENCES public.remember_submitted_items(team_id, source_item_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.heading_maintenance
    ADD CONSTRAINT heading_retry_cleanup FOREIGN KEY (retry_team, retry_item) REFERENCES public.remember_submitted_items(team_id, source_item_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.historical_organization_assessments
    ADD CONSTRAINT historical_organization_assessments_team_id_shared_spa_f83cbc5a FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.identity_external_links
    ADD CONSTRAINT identity_external_links_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.actor_identities(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.knowledge_ingests
    ADD CONSTRAINT knowledge_ingests_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.knowledge_ingests
    ADD CONSTRAINT knowledge_ingests_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.membership_grants
    ADD CONSTRAINT membership_grants_membership_id_fkey FOREIGN KEY (membership_id) REFERENCES public.team_memberships(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_memberships
    ADD CONSTRAINT memberships_topic_scope FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id) REFERENCES public.topics(team_id, shared_space_id, space_generation, topic_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY public.memory_spaces
    ADD CONSTRAINT memory_spaces_membership_fk FOREIGN KEY (team_id, owner_membership_id) REFERENCES public.team_memberships(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.memory_spaces
    ADD CONSTRAINT memory_spaces_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.oauth_access_tokens
    ADD CONSTRAINT oauth_access_tokens_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES public.oauth_grants(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_auth_requests
    ADD CONSTRAINT oauth_auth_requests_client_id_fkey FOREIGN KEY (client_id) REFERENCES public.oauth_clients(client_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_client_id_fkey FOREIGN KEY (client_id) REFERENCES public.oauth_clients(client_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.actor_identities(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_issued_grant_id_fkey FOREIGN KEY (issued_grant_id) REFERENCES public.oauth_grants(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_membership_id_fkey FOREIGN KEY (membership_id) REFERENCES public.team_memberships(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_sso_provider_id_fkey FOREIGN KEY (sso_provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_authorization_codes
    ADD CONSTRAINT oauth_authorization_codes_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_client_id_fkey FOREIGN KEY (client_id) REFERENCES public.oauth_clients(client_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.actor_identities(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_membership_id_fkey FOREIGN KEY (membership_id) REFERENCES public.team_memberships(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_sso_provider_id_fkey FOREIGN KEY (sso_provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_grants
    ADD CONSTRAINT oauth_grants_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES public.oauth_grants(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_parent_token_id_fkey FOREIGN KEY (parent_token_id) REFERENCES public.oauth_refresh_tokens(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_replaced_by_token_id_fkey FOREIGN KEY (replaced_by_token_id) REFERENCES public.oauth_refresh_tokens(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.ownership_aliases
    ADD CONSTRAINT ownership_aliases_canonical_identity_id_fkey FOREIGN KEY (canonical_identity_id) REFERENCES public.actor_identities(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.ownership_aliases
    ADD CONSTRAINT ownership_aliases_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.ownership_aliases
    ADD CONSTRAINT ownership_aliases_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.private_memory_erased_operations
    ADD CONSTRAINT private_memory_erased_operations_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.private_memory_erasure_idempotency_keys
    ADD CONSTRAINT private_memory_erasure_idempotency_keys_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.private_memory_erasure_operations(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.private_memory_erasure_operations
    ADD CONSTRAINT private_memory_erasure_operations_legacy_source_space_id_fkey FOREIGN KEY (legacy_source_space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.private_memory_erasure_operations
    ADD CONSTRAINT private_memory_erasure_operations_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.private_memory_erasure_operations
    ADD CONSTRAINT private_memory_erasure_operations_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.private_memory_legal_holds
    ADD CONSTRAINT private_memory_legal_holds_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_mapping_destination_team_fk FOREIGN KEY (team_id, destination_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_mapping_membership_team_fk FOREIGN KEY (team_id, destination_membership_id) REFERENCES public.team_memberships(team_id, id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_mapping_source_team_fk FOREIGN KEY (team_id, source_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_records_destination_membership_id_fkey FOREIGN KEY (destination_membership_id) REFERENCES public.team_memberships(id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_records_destination_space_id_fkey FOREIGN KEY (destination_space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_records_source_space_id_fkey FOREIGN KEY (source_space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.private_memory_migration_records
    ADD CONSTRAINT private_memory_migration_records_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.recall_feedback_events
    ADD CONSTRAINT recall_feedback_events_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.recall_heading_vectors
    ADD CONSTRAINT recall_heading_vectors_team_id_occurrence_id_fkey FOREIGN KEY (team_id, occurrence_id) REFERENCES public.remember_item_partitions(team_id, occurrence_id) DEFERRABLE;

ALTER TABLE ONLY public.recall_heading_vectors
    ADD CONSTRAINT recall_heading_vectors_team_id_source_item_id_decision_id__fkey FOREIGN KEY (team_id, source_item_id, decision_id, owner_profile_id, space_id, space_generation) REFERENCES public.remember_headings(team_id, source_item_id, decision_id, owner_profile_id, space_id, space_generation) DEFERRABLE;

ALTER TABLE ONLY public.recall_heading_vectors
    ADD CONSTRAINT recall_heading_vectors_team_id_source_item_id_partition_in_fkey FOREIGN KEY (team_id, source_item_id, partition_index) REFERENCES public.remember_item_partitions(team_id, source_item_id, partition_index) DEFERRABLE;

ALTER TABLE ONLY public.recall_outcomes
    ADD CONSTRAINT recall_outcomes_recall_id_fkey FOREIGN KEY (recall_id) REFERENCES public.recall_feedback_events(recall_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.recall_rerank_outcomes
    ADD CONSTRAINT recall_rerank_outcomes_recall_id_fkey FOREIGN KEY (recall_id) REFERENCES public.recall_outcomes(recall_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.remember_attempt_diagnostics
    ADD CONSTRAINT remember_attempt_diagnostics_space_id_fkey FOREIGN KEY (space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.remember_attempt_diagnostics
    ADD CONSTRAINT remember_attempt_diagnostics_team_id_attempt_id_owner_prof_fkey FOREIGN KEY (team_id, attempt_id, owner_profile_id) REFERENCES public.remember_attempts(team_id, attempt_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.remember_attempt_events
    ADD CONSTRAINT remember_attempt_events_space_id_fkey FOREIGN KEY (space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.remember_attempt_events
    ADD CONSTRAINT remember_attempt_events_team_id_attempt_id_owner_profile_i_fkey FOREIGN KEY (team_id, attempt_id, owner_profile_id) REFERENCES public.remember_attempts(team_id, attempt_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.remember_attempts
    ADD CONSTRAINT remember_attempts_team_id_canonical_attempt_id_owner_profi_fkey FOREIGN KEY (team_id, canonical_attempt_id, owner_profile_id) REFERENCES public.remember_attempts(team_id, attempt_id, owner_profile_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.remember_attempts
    ADD CONSTRAINT remember_attempts_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.remember_attempts
    ADD CONSTRAINT remember_attempts_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.remember_failure_artifacts
    ADD CONSTRAINT remember_failure_artifacts_space_id_fkey FOREIGN KEY (space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.remember_failure_artifacts
    ADD CONSTRAINT remember_failure_artifacts_team_id_attempt_id_owner_profil_fkey FOREIGN KEY (team_id, attempt_id, owner_profile_id) REFERENCES public.remember_attempts(team_id, attempt_id, owner_profile_id) ON DELETE CASCADE NOT VALID;

ALTER TABLE ONLY public.remember_headings
    ADD CONSTRAINT remember_headings_team_id_source_item_id_owner_profile_id__fkey FOREIGN KEY (team_id, source_item_id, owner_profile_id, space_id, space_generation) REFERENCES public.remember_submitted_items(team_id, source_item_id, owner_profile_id, space_id, space_generation) DEFERRABLE;

ALTER TABLE ONLY public.remember_item_partitions
    ADD CONSTRAINT remember_item_partitions_team_id_occurrence_id_owner_profi_fkey FOREIGN KEY (team_id, occurrence_id, owner_profile_id) REFERENCES public.evidence_occurrences(team_id, occurrence_id, owner_profile_id) DEFERRABLE;

ALTER TABLE ONLY public.remember_item_partitions
    ADD CONSTRAINT remember_item_partitions_team_id_source_item_id_owner_prof_fkey FOREIGN KEY (team_id, source_item_id, owner_profile_id, space_id, space_generation) REFERENCES public.remember_submitted_items(team_id, source_item_id, owner_profile_id, space_id, space_generation) DEFERRABLE;

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_ingest_id_owner_profile_i_fkey FOREIGN KEY (team_id, ingest_id, owner_profile_id) REFERENCES public.knowledge_ingests(team_id, ingest_id, owner_profile_id) DEFERRABLE;

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_source_id_source_revision_fkey FOREIGN KEY (team_id, source_id, source_revision_id, owner_profile_id) REFERENCES public.evidence_source_revisions(team_id, source_id, source_revision_id, owner_profile_id) DEFERRABLE;

ALTER TABLE ONLY public.remember_submitted_items
    ADD CONSTRAINT remember_submitted_items_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) DEFERRABLE;

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_embedding_contract_id_embedding_dimension_fkey FOREIGN KEY (embedding_contract_id, embedding_dimensions) REFERENCES public.embedding_contracts(embedding_contract_id, dimensions) ON DELETE RESTRICT;

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_memory_space_fk FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_projection_generation_fk FOREIGN KEY (team_id, projection_generation_id) REFERENCES public.search_projection_generations(team_id, projection_generation_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.search_documents
    ADD CONSTRAINT search_documents_team_id_owner_profile_id_fkey FOREIGN KEY (team_id, owner_profile_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.search_index_generations
    ADD CONSTRAINT search_index_generations_embedding_contract_id_embedding_d_fkey FOREIGN KEY (embedding_contract_id, embedding_dimensions) REFERENCES public.embedding_contracts(embedding_contract_id, dimensions) ON DELETE RESTRICT;

ALTER TABLE ONLY public.search_projection_generations
    ADD CONSTRAINT search_projection_generations_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.semantic_assessments
    ADD CONSTRAINT semantic_assessments_space_id_fkey FOREIGN KEY (space_id) REFERENCES public.memory_spaces(id);

ALTER TABLE ONLY public.semantic_assessments
    ADD CONSTRAINT semantic_assessments_team_id_attempt_id_owner_profile_id_fkey FOREIGN KEY (team_id, attempt_id, owner_profile_id) REFERENCES public.remember_attempts(team_id, attempt_id, owner_profile_id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY public.session_events
    ADD CONSTRAINT session_events_team_id_space_id_submission_id_fkey FOREIGN KEY (team_id, space_id, submission_id) REFERENCES public.session_submissions(team_id, space_id, submission_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.session_extraction_checkpoints
    ADD CONSTRAINT session_extraction_checkpoint_team_id_space_id_submission__fkey FOREIGN KEY (team_id, space_id, submission_id) REFERENCES public.session_submissions(team_id, space_id, submission_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.session_submission_diagnostics
    ADD CONSTRAINT session_submission_diagnostic_team_id_space_id_submission__fkey FOREIGN KEY (team_id, space_id, submission_id) REFERENCES public.session_submissions(team_id, space_id, submission_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.session_submission_receipts
    ADD CONSTRAINT session_submission_receipts_team_id_space_id_submission_id_fkey FOREIGN KEY (team_id, space_id, submission_id) REFERENCES public.session_submissions(team_id, space_id, submission_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.session_submissions
    ADD CONSTRAINT session_submissions_team_id_space_id_fkey FOREIGN KEY (team_id, space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_control_admin_groups
    ADD CONSTRAINT sso_control_admin_groups_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_control_oauth_states
    ADD CONSTRAINT sso_control_oauth_states_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_control_sessions
    ADD CONSTRAINT sso_control_sessions_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.sso_identities(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_control_sessions
    ADD CONSTRAINT sso_control_sessions_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_directory_connectors
    ADD CONSTRAINT sso_directory_connectors_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_directory_group_bindings
    ADD CONSTRAINT sso_directory_group_bindings_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_group_bindings
    ADD CONSTRAINT sso_directory_group_bindings_connector_id_group_id_fkey FOREIGN KEY (connector_id, group_id) REFERENCES public.sso_directory_groups(connector_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_directory_group_bindings
    ADD CONSTRAINT sso_directory_group_bindings_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_directory_group_memberships
    ADD CONSTRAINT sso_directory_group_memberships_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_group_memberships
    ADD CONSTRAINT sso_directory_group_memberships_connector_id_group_id_fkey FOREIGN KEY (connector_id, group_id) REFERENCES public.sso_directory_groups(connector_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_group_memberships
    ADD CONSTRAINT sso_directory_group_memberships_connector_id_user_id_fkey FOREIGN KEY (connector_id, user_id) REFERENCES public.sso_directory_users(connector_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_groups
    ADD CONSTRAINT sso_directory_groups_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_issues
    ADD CONSTRAINT sso_directory_issues_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_issues
    ADD CONSTRAINT sso_directory_issues_connector_id_group_id_fkey FOREIGN KEY (connector_id, group_id) REFERENCES public.sso_directory_groups(connector_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_oauth_tokens
    ADD CONSTRAINT sso_directory_oauth_tokens_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_users
    ADD CONSTRAINT sso_directory_users_connector_id_fkey FOREIGN KEY (connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_directory_users
    ADD CONSTRAINT sso_directory_users_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.sso_identities(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.sso_entitlement_cache
    ADD CONSTRAINT sso_entitlement_cache_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_group_mappings
    ADD CONSTRAINT sso_group_mappings_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_group_mappings
    ADD CONSTRAINT sso_group_mappings_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_identities
    ADD CONSTRAINT sso_identities_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_oauth_states
    ADD CONSTRAINT sso_oauth_states_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_sessions
    ADD CONSTRAINT sso_sessions_identity_id_fkey FOREIGN KEY (identity_id) REFERENCES public.sso_identities(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_sessions
    ADD CONSTRAINT sso_sessions_membership_id_fkey FOREIGN KEY (membership_id) REFERENCES public.team_memberships(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_sessions
    ADD CONSTRAINT sso_sessions_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.sso_providers(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.sso_sessions
    ADD CONSTRAINT sso_sessions_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_actor_identity_id_fkey FOREIGN KEY (actor_identity_id) REFERENCES public.actor_identities(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_sso_provider_id_fkey FOREIGN KEY (sso_provider_id) REFERENCES public.sso_providers(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.team_transfer_choices
    ADD CONSTRAINT team_transfer_choices_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_choices
    ADD CONSTRAINT team_transfer_choices_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.team_transfer_comparison_progress
    ADD CONSTRAINT team_transfer_comparison_progress_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_comparisons
    ADD CONSTRAINT team_transfer_comparisons_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_copies
    ADD CONSTRAINT team_transfer_copies_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_embedding_mappings
    ADD CONSTRAINT team_transfer_embedding_mappings_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_fences
    ADD CONSTRAINT team_transfer_fences_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_fragments
    ADD CONSTRAINT team_transfer_fragments_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_group_comparisons
    ADD CONSTRAINT team_transfer_group_comparisons_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_history
    ADD CONSTRAINT team_transfer_history_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_history
    ADD CONSTRAINT team_transfer_history_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.team_transfer_identity_mappings
    ADD CONSTRAINT team_transfer_identity_mappings_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_jobs
    ADD CONSTRAINT team_transfer_jobs_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_mapping_snapshots
    ADD CONSTRAINT team_transfer_mapping_snapshots_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_mapping_snapshots
    ADD CONSTRAINT team_transfer_mapping_snapshots_review_id_fkey FOREIGN KEY (review_id) REFERENCES public.team_transfer_reviews(id);

ALTER TABLE ONLY public.team_transfer_nonces
    ADD CONSTRAINT team_transfer_nonces_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_parts
    ADD CONSTRAINT team_transfer_parts_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_privacy_hold_spaces
    ADD CONSTRAINT team_transfer_privacy_hold_spaces_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.team_transfer_privacy_operations(id);

ALTER TABLE ONLY public.team_transfer_privacy_operations
    ADD CONSTRAINT team_transfer_privacy_operations_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_privacy_peer_polls
    ADD CONSTRAINT team_transfer_privacy_peer_polls_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_privacy_targets
    ADD CONSTRAINT team_transfer_privacy_targets_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.team_transfer_privacy_operations(id);

ALTER TABLE ONLY public.team_transfer_rebuild_consents
    ADD CONSTRAINT team_transfer_rebuild_consents_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_rebuild_documents
    ADD CONSTRAINT team_transfer_rebuild_documents_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_rebuild_history
    ADD CONSTRAINT team_transfer_rebuild_history_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_record_copies
    ADD CONSTRAINT team_transfer_record_copies_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_reviews
    ADD CONSTRAINT team_transfer_reviews_pairing_id_fkey FOREIGN KEY (pairing_id) REFERENCES public.team_transfer_pairings(id);

ALTER TABLE ONLY public.team_transfer_snapshot_cursors
    ADD CONSTRAINT team_transfer_snapshot_cursors_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_start_receipts
    ADD CONSTRAINT team_transfer_start_receipts_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.team_transfer_start_receipts
    ADD CONSTRAINT team_transfer_start_receipts_review_id_fkey FOREIGN KEY (review_id) REFERENCES public.team_transfer_reviews(id);

ALTER TABLE ONLY public.team_transfer_validated_rows
    ADD CONSTRAINT team_transfer_validated_rows_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.team_transfer_jobs(id);

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_directory_connector_id_fkey FOREIGN KEY (directory_connector_id) REFERENCES public.sso_directory_connectors(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_directory_group_id_fkey FOREIGN KEY (directory_group_id) REFERENCES public.sso_directory_groups(id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_assignment_outcomes
    ADD CONSTRAINT topic_assignment_outcomes_team_id_evidence_id_fkey FOREIGN KEY (team_id, evidence_id) REFERENCES public.evidence_fragments(team_id, fragment_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_assignment_outcomes
    ADD CONSTRAINT topic_assignment_outcomes_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_catalog_heads
    ADD CONSTRAINT topic_catalog_heads_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_consolidation_assessments
    ADD CONSTRAINT topic_consolidation_assessme_team_id_shared_space_id_spac_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, right_topic_id, right_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_consolidation_assessments
    ADD CONSTRAINT topic_consolidation_assessmen_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, left_topic_id, left_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_consolidation_assessments
    ADD CONSTRAINT topic_consolidation_assessments_embedding_contract_id_fkey FOREIGN KEY (embedding_contract_id) REFERENCES public.embedding_contracts(embedding_contract_id);

ALTER TABLE ONLY public.topic_draft_envelopes
    ADD CONSTRAINT topic_draft_envelopes_team_id_shared_space_id_space_gen_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_draft_heads
    ADD CONSTRAINT topic_draft_head_revision_fk FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY public.topic_draft_heads
    ADD CONSTRAINT topic_draft_heads_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_draft_payloads
    ADD CONSTRAINT topic_draft_payloads_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_draft_revisions
    ADD CONSTRAINT topic_draft_revisions_team_id_shared_space_id_space_gen_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id) REFERENCES public.topic_draft_heads(team_id, shared_space_id, space_generation, owner_profile_id, draft_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_embeddings
    ADD CONSTRAINT topic_embeddings_embedding_contract_id_embedding_dimension_fkey FOREIGN KEY (embedding_contract_id, embedding_dimensions) REFERENCES public.embedding_contracts(embedding_contract_id, dimensions) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_embeddings
    ADD CONSTRAINT topic_embeddings_team_id_shared_space_id_space_generation__fkey FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id) REFERENCES public.topics(team_id, shared_space_id, space_generation, topic_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_embeddings
    ADD CONSTRAINT topic_embeddings_team_id_shared_space_id_space_generation_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id, topic_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_equivalence_draft_payloads
    ADD CONSTRAINT topic_equivalence_draft_pa_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.evidence_equivalence_revision_payloads
    ADD CONSTRAINT topic_equivalence_revision_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_maintenance_attempts
    ADD CONSTRAINT topic_maintenance_attempts_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES public.topic_maintenance_batches(batch_id);

ALTER TABLE ONLY public.topic_maintenance_attempts
    ADD CONSTRAINT topic_maintenance_attempts_window_id_fkey FOREIGN KEY (window_id) REFERENCES public.topic_maintenance_windows(window_id);

ALTER TABLE ONLY public.topic_maintenance_batches
    ADD CONSTRAINT topic_maintenance_batches_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.topic_maintenance_runs(run_id);

ALTER TABLE ONLY public.topic_maintenance_batches
    ADD CONSTRAINT topic_maintenance_batches_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.topic_maintenance_batches
    ADD CONSTRAINT topic_maintenance_batches_window_id_fkey FOREIGN KEY (window_id) REFERENCES public.topic_maintenance_windows(window_id);

ALTER TABLE ONLY public.topic_maintenance_community_work
    ADD CONSTRAINT topic_maintenance_community__team_id_shared_space_id_spac_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, parent_topic_id, parent_topic_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_maintenance_community_work
    ADD CONSTRAINT topic_maintenance_community_w_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id, topic_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_maintenance_community_work
    ADD CONSTRAINT topic_maintenance_community_work_lease_batch_id_fkey FOREIGN KEY (lease_batch_id) REFERENCES public.topic_maintenance_batches(batch_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.topic_maintenance_markers
    ADD CONSTRAINT topic_maintenance_markers_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_maintenance_runs
    ADD CONSTRAINT topic_maintenance_runs_window_id_fkey FOREIGN KEY (window_id) REFERENCES public.topic_maintenance_windows(window_id);

ALTER TABLE ONLY public.topic_maintenance_sources
    ADD CONSTRAINT topic_maintenance_sources_equivalence_last_run_id_fkey FOREIGN KEY (equivalence_last_run_id) REFERENCES public.topic_maintenance_runs(run_id);

ALTER TABLE ONLY public.topic_maintenance_sources
    ADD CONSTRAINT topic_maintenance_sources_last_run_id_fkey FOREIGN KEY (last_run_id) REFERENCES public.topic_maintenance_runs(run_id);

ALTER TABLE ONLY public.topic_maintenance_sources
    ADD CONSTRAINT topic_maintenance_sources_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_maintenance_teams
    ADD CONSTRAINT topic_maintenance_teams_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_maintenance_work
    ADD CONSTRAINT topic_maintenance_work_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES public.topic_maintenance_batches(batch_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.topic_maintenance_work
    ADD CONSTRAINT topic_maintenance_work_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.topic_maintenance_runs(run_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.topic_maintenance_work
    ADD CONSTRAINT topic_maintenance_work_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id) ON DELETE CASCADE;

ALTER TABLE ONLY public.topic_membership_draft_payloads
    ADD CONSTRAINT topic_membership_draft_pay_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_membership_revision_payloads
    ADD CONSTRAINT topic_membership_revision__team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_memberships
    ADD CONSTRAINT topic_memberships_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.topic_memberships
    ADD CONSTRAINT topic_memberships_team_id_shared_space_id_space_generation_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.historical_topic_override_draft_payloads
    ADD CONSTRAINT topic_override_draft_paylo_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) REFERENCES public.topic_draft_revisions(team_id, shared_space_id, space_generation, owner_profile_id, draft_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.historical_topic_override_revision_payloads
    ADD CONSTRAINT topic_override_revision_pa_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_publications
    ADD CONSTRAINT topic_publication_space FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.topic_publications
    ADD CONSTRAINT topic_publications_team_id_shared_space_id_space_gener_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, rollback_of) REFERENCES public.topic_publications(team_id, shared_space_id, space_generation, publication_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_record_heads
    ADD CONSTRAINT topic_record_heads_team_id_shared_space_id_space_genera_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_record_revisions
    ADD CONSTRAINT topic_record_revisions_team_id_shared_space_id_space_ge_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, publication_id) REFERENCES public.topic_publications(team_id, shared_space_id, space_generation, publication_id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_revision_dependencies
    ADD CONSTRAINT topic_revision_dependenci_team_id_shared_space_id_spac_fkey1 FOREIGN KEY (team_id, shared_space_id, space_generation, dependency_id, dependency_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_revision_dependencies
    ADD CONSTRAINT topic_revision_dependencie_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, record_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_source_dependencies
    ADD CONSTRAINT topic_source_dependencies_team_id_shared_space_id_space_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, record_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topic_revision_payloads
    ADD CONSTRAINT topic_topic_revision_paylo_team_id_shared_space_id_spac_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, record_id, version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version) ON DELETE RESTRICT;

ALTER TABLE ONLY public.topics
    ADD CONSTRAINT topics_parent_scope FOREIGN KEY (team_id, shared_space_id, space_generation, parent_topic_id) REFERENCES public.topics(team_id, shared_space_id, space_generation, topic_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY public.topics
    ADD CONSTRAINT topics_team_id_shared_space_id_fkey FOREIGN KEY (team_id, shared_space_id) REFERENCES public.memory_spaces(team_id, id);

ALTER TABLE ONLY public.topics
    ADD CONSTRAINT topics_team_id_shared_space_id_space_generation_topic_id_d_fkey FOREIGN KEY (team_id, shared_space_id, space_generation, topic_id, definition_version) REFERENCES public.topic_record_revisions(team_id, shared_space_id, space_generation, record_id, version);

ALTER TABLE ONLY public.usage_credential_buckets
    ADD CONSTRAINT usage_credential_buckets_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.usage_metric_buckets
    ADD CONSTRAINT usage_metric_buckets_key_id_fkey FOREIGN KEY (team_id, key_id) REFERENCES public.ownership_aliases(team_id, legacy_owner_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.usage_metric_buckets
    ADD CONSTRAINT usage_metric_buckets_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.user_portal_sessions
    ADD CONSTRAINT user_portal_sessions_key_id_fkey FOREIGN KEY (key_id) REFERENCES public.credentials(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_checkpoints
    ADD CONSTRAINT v2_migration_checkpoints_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_corpus_items
    ADD CONSTRAINT v2_migration_corpus_items_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_errors
    ADD CONSTRAINT v2_migration_errors_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_exclusions
    ADD CONSTRAINT v2_migration_exclusions_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_gate_results
    ADD CONSTRAINT v2_migration_gate_results_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE ONLY public.v2_migration_operator_actions
    ADD CONSTRAINT v2_migration_operator_actions_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE SET NULL;

ALTER TABLE ONLY public.v2_migration_source_maps
    ADD CONSTRAINT v2_migration_source_maps_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.v2_migration_runs(run_id) ON DELETE CASCADE;

ALTER TABLE public.actor_identities ENABLE ROW LEVEL SECURITY;
