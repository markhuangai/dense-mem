CREATE TRIGGER audit_log_append_only BEFORE DELETE OR UPDATE ON public.audit_log FOR EACH ROW EXECUTE FUNCTION public.prevent_audit_log_mutation();

CREATE TRIGGER audit_log_insertion_xid BEFORE INSERT ON public.audit_log FOR EACH ROW EXECUTE FUNCTION public.assign_audit_insertion_xid();

CREATE TRIGGER community_placement_scope BEFORE INSERT ON public.community_placement_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_validate_topic_outcome();

CREATE TRIGGER embedding_contracts_reference_guard BEFORE INSERT OR DELETE OR UPDATE ON public.embedding_contracts FOR EACH ROW EXECUTE FUNCTION public.prevent_reference_definition_mutation();

CREATE TRIGGER equivalence_outcome_append_only BEFORE DELETE OR UPDATE ON public.evidence_equivalence_outcomes FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE CONSTRAINT TRIGGER evidence_conflict_cases_positions_check AFTER INSERT OR UPDATE ON public.evidence_conflict_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_evidence_conflict_case_positions();

CREATE TRIGGER evidence_conflict_cases_state_guard BEFORE DELETE OR UPDATE ON public.evidence_conflict_cases FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_conflict_case_mutation();

CREATE TRIGGER evidence_conflict_events_append_only BEFORE DELETE OR UPDATE ON public.evidence_conflict_events FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_conflict_positions_append_only BEFORE DELETE OR UPDATE ON public.evidence_conflict_positions FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE CONSTRAINT TRIGGER evidence_conflict_positions_case_check AFTER INSERT ON public.evidence_conflict_positions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_evidence_conflict_case_positions();

CREATE CONSTRAINT TRIGGER evidence_conflict_preferred_position_check AFTER INSERT OR UPDATE OF team_id, conflict_id, preferred_position_id ON public.evidence_conflict_cases DEFERRABLE INITIALLY IMMEDIATE FOR EACH ROW EXECUTE FUNCTION public.validate_evidence_conflict_preferred_position();

CREATE TRIGGER evidence_exact_aliases_append_only BEFORE DELETE OR UPDATE ON public.evidence_exact_aliases FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_occurrence_mutation();

CREATE TRIGGER evidence_fragments_append_only BEFORE DELETE OR UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_fragment_mutation();

CREATE TRIGGER evidence_fragments_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_fragments_occurrence_defaults AFTER INSERT ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_evidence_fragment_occurrence_defaults();

CREATE TRIGGER evidence_lifecycle_events_append_only BEFORE DELETE OR UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_lifecycle_events_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_lifecycle_events_occurrence_defaults BEFORE INSERT ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_evidence_lifecycle_occurrence_defaults();

CREATE TRIGGER evidence_lifecycle_operations_append_only BEFORE DELETE OR UPDATE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_lifecycle_operations_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_occurrences_append_only BEFORE DELETE OR UPDATE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_occurrence_mutation();

CREATE TRIGGER evidence_quarantines_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_security_events_append_only BEFORE DELETE OR UPDATE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_security_events_lineage_defaults BEFORE INSERT ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_evidence_security_lineage_defaults();

CREATE TRIGGER evidence_security_events_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_security_signals_append_only BEFORE DELETE OR UPDATE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_security_signals_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_source_revisions_append_only BEFORE DELETE OR UPDATE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER evidence_source_revisions_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER evidence_sources_memory_space_defaults BEFORE INSERT OR UPDATE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.evidence_equivalence_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.evidence_equivalence_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.historical_topic_override_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.historical_topic_override_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.topic_draft_envelopes FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.topic_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.topic_membership_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.topic_membership_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER feature_append_only BEFORE DELETE OR UPDATE ON public.topic_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE CONSTRAINT TRIGGER feature_draft_required AFTER INSERT ON public.topic_draft_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_draft();

CREATE CONSTRAINT TRIGGER feature_payload_consistent AFTER INSERT ON public.evidence_equivalence_revision_payloads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_payload();

CREATE CONSTRAINT TRIGGER feature_payload_consistent AFTER INSERT ON public.historical_topic_override_revision_payloads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_payload();

CREATE CONSTRAINT TRIGGER feature_payload_consistent AFTER INSERT ON public.topic_membership_revision_payloads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_payload();

CREATE CONSTRAINT TRIGGER feature_payload_consistent AFTER INSERT ON public.topic_revision_payloads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_payload();

CREATE CONSTRAINT TRIGGER feature_payload_required AFTER INSERT ON public.topic_record_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_check_feature_payload();

CREATE TRIGGER historical_organization_assessments_append_only BEFORE DELETE OR UPDATE ON public.historical_organization_assessments FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER knowledge_ingests_memory_space_defaults BEFORE INSERT OR UPDATE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER knowledge_ingests_private_content_at AFTER INSERT ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_note_private_content();

CREATE TRIGGER operation_log_project_attrs BEFORE INSERT OR UPDATE OF attrs ON public.operation_logs FOR EACH ROW EXECUTE FUNCTION public.dense_mem_project_operation_log_attrs();

CREATE TRIGGER outcome_append_only BEFORE UPDATE ON public.community_placement_outcomes FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER outcome_append_only BEFORE UPDATE ON public.topic_assignment_outcomes FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_conflict_cases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_conflict_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_conflict_positions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_exact_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.recall_feedback_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_invocation_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_item_partitions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.remember_submitted_items FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.search_documents FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.session_extraction_checkpoints FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.session_submission_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.session_submission_receipts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_generation_rebase_guard BEFORE UPDATE ON public.session_submissions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_generation_rebase();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_conflict_cases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_conflict_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_conflict_positions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_exact_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.recall_feedback_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.remember_invocation_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.search_documents FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.session_extraction_checkpoints FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.session_submission_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.session_submission_receipts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_held_deletion BEFORE DELETE ON public.session_submissions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_private_hold();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.actor_identities FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.audit_log FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.credentials FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_cases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_positions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_exact_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.membership_grants FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.memory_spaces FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.ownership_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.recall_feedback_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.remember_invocation_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.search_documents FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.session_extraction_checkpoints FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.session_submission_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.session_submission_receipts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.session_submissions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER private_memory_maintenance_gate BEFORE INSERT OR DELETE OR UPDATE ON public.team_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_private_migration_write_gate();

CREATE TRIGGER recall_feedback_events_memory_space_defaults BEFORE INSERT OR UPDATE ON public.recall_feedback_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER remember_attempt_diagnostics_append_only BEFORE DELETE OR UPDATE ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.prevent_remember_attempt_diagnostics_mutation();

CREATE TRIGGER remember_attempt_diagnostics_inherited_scope BEFORE INSERT ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_inherited_private_scope();

CREATE TRIGGER remember_attempt_events_append_only BEFORE DELETE OR UPDATE ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER remember_attempt_events_inherited_scope BEFORE INSERT ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_inherited_private_scope();

CREATE TRIGGER remember_attempts_append_only BEFORE DELETE OR UPDATE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER remember_attempts_generation BEFORE INSERT ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_synchronous_write_space_generation();

CREATE TRIGGER remember_attempts_replay_integrity BEFORE INSERT OR UPDATE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_synchronous_write_replay();

CREATE TRIGGER remember_failure_artifacts_append_only BEFORE DELETE OR UPDATE ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER remember_failure_artifacts_inherited_scope BEFORE INSERT ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_inherited_private_scope();

CREATE TRIGGER remember_invocation_diagnostics_append_only BEFORE DELETE OR UPDATE ON public.remember_invocation_diagnostics FOR EACH ROW EXECUTE FUNCTION public.prevent_remember_invocation_diagnostic_mutation();

CREATE TRIGGER remember_item_partitions_append_only BEFORE DELETE OR UPDATE ON public.remember_item_partitions FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_occurrence_mutation();

CREATE CONSTRAINT TRIGGER remember_item_partitions_reconstruction AFTER INSERT ON public.remember_item_partitions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_validate_remember_reconstruction();

CREATE TRIGGER remember_submitted_items_append_only BEFORE DELETE OR UPDATE ON public.remember_submitted_items FOR EACH ROW EXECUTE FUNCTION public.prevent_evidence_occurrence_mutation();

CREATE CONSTRAINT TRIGGER remember_submitted_items_reconstruction AFTER INSERT ON public.remember_submitted_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.dense_mem_validate_remember_reconstruction();

CREATE TRIGGER search_documents_memory_space_defaults BEFORE INSERT OR UPDATE ON public.search_documents FOR EACH ROW EXECUTE FUNCTION public.dense_mem_memory_space_defaults();

CREATE TRIGGER search_index_generations_lifecycle_guard BEFORE INSERT OR DELETE OR UPDATE ON public.search_index_generations FOR EACH ROW EXECUTE FUNCTION public.guard_search_index_generation_lifecycle();

CREATE TRIGGER semantic_assessments_append_only BEFORE DELETE OR UPDATE ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER semantic_assessments_inherited_scope BEFORE INSERT ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_inherited_private_scope();

CREATE TRIGGER session_events_guard BEFORE DELETE OR UPDATE ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_session_projection();

CREATE TRIGGER session_events_private_content_at AFTER INSERT ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_note_private_content();

CREATE TRIGGER session_extraction_checkpoints_guard BEFORE DELETE OR UPDATE ON public.session_extraction_checkpoints FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER session_submission_diagnostics_guard BEFORE DELETE OR UPDATE ON public.session_submission_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_session_diagnostic();

CREATE TRIGGER session_submission_receipts_guard BEFORE DELETE OR UPDATE ON public.session_submission_receipts FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER session_submissions_guard BEFORE DELETE OR UPDATE ON public.session_submissions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_session_projection();

CREATE TRIGGER sso_authority_cache AFTER UPDATE ON public.sso_providers FOR EACH ROW WHEN ((old.authority_revision IS DISTINCT FROM new.authority_revision)) EXECUTE FUNCTION public.dense_mem_sso_invalidate_cache();

CREATE TRIGGER sso_authority_revision BEFORE UPDATE ON public.sso_providers FOR EACH ROW EXECUTE FUNCTION public.dense_mem_sso_authority_revision();

CREATE TRIGGER sso_directory_authority_changed AFTER INSERT OR DELETE OR UPDATE OF status ON public.sso_directory_connectors FOR EACH ROW EXECUTE FUNCTION public.dense_mem_sso_directory_authority_changed();

CREATE TRIGGER team_memberships_memory_space_defaults AFTER INSERT ON public.team_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_initialize_membership_private_space();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.actor_identities FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.identity_external_links FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_directory_connectors FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_directory_group_bindings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_directory_group_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_directory_groups FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_directory_users FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_group_mappings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_identities FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.sso_providers FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_access_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.team_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_invalidate_access();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.actor_identities FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.community_placement_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.credentials FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.embedding_contracts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_cases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_conflict_positions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_equivalence_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_equivalence_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_equivalence_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_equivalences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_exact_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_lifecycle_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_security_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_security_signals FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_source_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.historical_organization_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.historical_topic_marker_dispositions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.historical_topic_override_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.historical_topic_override_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.identity_external_links FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.membership_grants FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.memory_spaces FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.oauth_authorization_codes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.oauth_grants FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.ownership_aliases FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.private_memory_erased_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.private_memory_erasure_operations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.private_memory_legal_holds FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.private_memory_migration_records FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.recall_feedback_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.recall_heading_vectors FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.recall_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.recall_rerank_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempt_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempt_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_failure_artifacts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_headings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_invocation_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_item_partitions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.remember_submitted_items FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.search_documents FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.search_projection_generations FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.semantic_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.session_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.session_extraction_checkpoints FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.session_submission_diagnostics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.session_submission_receipts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.session_submissions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_directory_connectors FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_directory_group_bindings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_directory_group_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_directory_groups FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_directory_users FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_group_mappings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_identities FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_providers FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.sso_sessions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.team_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.teams FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_assignment_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_catalog_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_consolidation_assessments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_draft_envelopes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_draft_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_draft_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_embeddings FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_maintenance_batches FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_maintenance_community_work FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_maintenance_markers FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_maintenance_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_maintenance_teams FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_membership_draft_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_membership_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_memberships FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_publications FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_record_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_record_revisions FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_revision_dependencies FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_revision_payloads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topic_source_dependencies FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.topics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.usage_credential_buckets FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER team_transfer_write_guard BEFORE INSERT OR DELETE OR UPDATE ON public.usage_metric_buckets FOR EACH ROW EXECUTE FUNCTION public.dense_mem_transfer_guard();

CREATE TRIGGER teams_memory_space_defaults AFTER INSERT ON public.teams FOR EACH ROW EXECUTE FUNCTION public.dense_mem_initialize_team_shared_space();

CREATE TRIGGER topic_allowance_guard BEFORE DELETE OR UPDATE ON public.topic_maintenance_runs FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_allowance();

CREATE TRIGGER topic_allowance_retirement_guard BEFORE INSERT ON public.topic_maintenance_runs FOR EACH ROW EXECUTE FUNCTION public.dense_mem_reject_topic_allowance();

CREATE TRIGGER topic_assignment_scope BEFORE INSERT ON public.topic_assignment_outcomes FOR EACH ROW EXECUTE FUNCTION public.dense_mem_validate_topic_outcome();

CREATE TRIGGER topic_catalog_head_guard BEFORE DELETE OR UPDATE ON public.topic_catalog_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_head();

CREATE TRIGGER topic_draft_head_guard BEFORE DELETE OR UPDATE ON public.topic_draft_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_draft();

CREATE TRIGGER topic_draft_revision_guard BEFORE DELETE OR UPDATE ON public.topic_draft_revisions FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER topic_maintenance_attempt_admission_guard BEFORE INSERT ON public.topic_maintenance_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_attempt();

CREATE TRIGGER topic_maintenance_attempt_guard BEFORE DELETE OR UPDATE ON public.topic_maintenance_attempts FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_attempt();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.evidence_fragments FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_evidence_fragments();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.evidence_lifecycle_events FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_evidence_lifecycle_events();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.evidence_occurrences FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_evidence_occurrences();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.evidence_quarantines FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_evidence_quarantines();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.evidence_sources FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_evidence_sources();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.knowledge_ingests FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_knowledge_ingests();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.memory_spaces FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_memory_spaces();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.teams FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_teams();

CREATE TRIGGER topic_maintenance_dirty AFTER INSERT OR DELETE OR UPDATE ON public.topic_record_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_dirty_topic_record_heads();

CREATE TRIGGER topic_maintenance_window_admission_guard BEFORE INSERT ON public.topic_maintenance_windows FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_window();

CREATE TRIGGER topic_maintenance_window_guard BEFORE DELETE OR UPDATE ON public.topic_maintenance_windows FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_window();

CREATE TRIGGER topic_membership_pair BEFORE INSERT OR UPDATE ON public.topic_record_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_project_membership_pair();

CREATE TRIGGER topic_publications_append_only BEFORE DELETE OR UPDATE ON public.topic_publications FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER topic_record_head_guard BEFORE DELETE OR UPDATE ON public.topic_record_heads FOR EACH ROW EXECUTE FUNCTION public.dense_mem_guard_topic_head();

CREATE TRIGGER topic_record_revisions_append_only BEFORE DELETE OR UPDATE ON public.topic_record_revisions FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER topic_revision_dependencies_append_only BEFORE DELETE OR UPDATE ON public.topic_revision_dependencies FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();

CREATE TRIGGER topic_schedule_community AFTER INSERT OR UPDATE ON public.topic_record_heads FOR EACH ROW WHEN ((new.kind = 'topic'::text)) EXECUTE FUNCTION public.dense_mem_schedule_community_placement();

CREATE TRIGGER topic_search_vector BEFORE INSERT OR UPDATE OF topic_key, label, description, aliases ON public.topics FOR EACH ROW EXECUTE FUNCTION public.dense_mem_topic_search_vector();

CREATE TRIGGER topic_source_dependencies_append_only BEFORE DELETE OR UPDATE ON public.topic_source_dependencies FOR EACH ROW EXECUTE FUNCTION public.prevent_append_only_mutation();
