CREATE POLICY actor_identities_context_access ON public.actor_identities USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) OR (EXISTS ( SELECT 1
   FROM public.team_memberships membership
  WHERE ((membership.actor_identity_id = actor_identities.id) AND (membership.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((kind <> 'system'::text) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) OR (EXISTS ( SELECT 1
   FROM public.team_memberships membership
  WHERE ((membership.actor_identity_id = actor_identities.id) AND (membership.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));

ALTER TABLE public.app_config ENABLE ROW LEVEL SECURITY;

CREATE POLICY app_config_system_access ON public.app_config USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.audit_log ENABLE ROW LEVEL SECURITY;

CREATE POLICY audit_log_insert_all ON public.audit_log FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text, 'system'::text])) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR (team_id IS NULL) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));

CREATE POLICY audit_log_private_erasure_update ON public.audit_log FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (memory_space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (memory_space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY audit_log_self_access ON public.audit_log FOR SELECT USING ((team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)));

CREATE POLICY audit_log_system_read_access ON public.audit_log FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE POLICY capture_access ON public.recall_outcomes USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY capture_access ON public.recall_rerank_outcomes USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY community_mode_lock ON public.app_config FOR UPDATE USING (((key = 'ONTOLOGY_MAINTENANCE_ENABLED'::text) AND (current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])))) WITH CHECK (false);

CREATE POLICY community_mode_read ON public.app_config FOR SELECT USING (((key = 'ONTOLOGY_MAINTENANCE_ENABLED'::text) AND (current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text]))));

ALTER TABLE public.community_placement_outcomes ENABLE ROW LEVEL SECURITY;

CREATE POLICY community_work_access ON public.topic_maintenance_community_work USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

ALTER TABLE public.control_token_sessions ENABLE ROW LEVEL SECURITY;

CREATE POLICY control_token_sessions_system_access ON public.control_token_sessions USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.credentials ENABLE ROW LEVEL SECURITY;

CREATE POLICY credentials_context_access ON public.credentials USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.data_migration_checkpoints ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.data_migration_runs ENABLE ROW LEVEL SECURITY;

CREATE POLICY equivalence_outcome_insert ON public.evidence_equivalence_outcomes FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY equivalence_outcome_select ON public.evidence_equivalence_outcomes FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.evidence_conflict_cases ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_conflict_cases_erasure_delete ON public.evidence_conflict_cases FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_conflict_cases_profile_insert ON public.evidence_conflict_cases FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)) AND (status = 'open'::text))));

CREATE POLICY evidence_conflict_cases_select ON public.evidence_conflict_cases FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)))));

CREATE POLICY evidence_conflict_cases_update ON public.evidence_conflict_cases FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)) AND (status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text])))));

ALTER TABLE public.evidence_conflict_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_conflict_events_erasure_delete ON public.evidence_conflict_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_conflict_events_insert ON public.evidence_conflict_events FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)))));

CREATE POLICY evidence_conflict_events_select ON public.evidence_conflict_events FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)))));

ALTER TABLE public.evidence_conflict_positions ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_conflict_positions_erasure_delete ON public.evidence_conflict_positions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_conflict_positions_insert ON public.evidence_conflict_positions FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)))));

CREATE POLICY evidence_conflict_positions_select ON public.evidence_conflict_positions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id,
    s.id
   FROM public.memory_spaces s
  WHERE (s.kind = 'team_shared'::text))) OR public.dense_mem_space_allowed(space_id)))));

ALTER TABLE public.evidence_equivalence_draft_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.evidence_equivalence_outcomes ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.evidence_equivalence_revision_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.evidence_equivalences ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.evidence_exact_aliases ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_exact_aliases_insert ON public.evidence_exact_aliases FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (alias_owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_exact_aliases_private_erasure_delete ON public.evidence_exact_aliases FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_exact_aliases_select ON public.evidence_exact_aliases FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_fragments ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_fragments_insert ON public.evidence_fragments FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_fragments_pe_ce531c71 ON public.evidence_fragments FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_fragments_select ON public.evidence_fragments FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_lifecycle_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_lifecycle_events_insert ON public.evidence_lifecycle_events FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_lifecycle_events_pe_dd7e0dcb ON public.evidence_lifecycle_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_lifecycle_events_select ON public.evidence_lifecycle_events FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_lifecycle_operations ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_lifecycle_operations_insert ON public.evidence_lifecycle_operations FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_lifecycle_operations_pe_3a4d2f9e ON public.evidence_lifecycle_operations FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_lifecycle_operations_select ON public.evidence_lifecycle_operations FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_occurrences ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_occurrences_insert ON public.evidence_occurrences FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_occurrences_private_erasure_delete ON public.evidence_occurrences FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_occurrences_select ON public.evidence_occurrences FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_quarantines ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_quarantines_insert ON public.evidence_quarantines FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_quarantines_pe_e9052c46 ON public.evidence_quarantines FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_quarantines_select ON public.evidence_quarantines FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_quarantines_update ON public.evidence_quarantines FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_security_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_security_events_insert ON public.evidence_security_events FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_security_events_pe_7990f4f7 ON public.evidence_security_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_security_events_select ON public.evidence_security_events FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_security_signals ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_security_signals_insert ON public.evidence_security_signals FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_security_signals_pe_b24ee280 ON public.evidence_security_signals FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_security_signals_select ON public.evidence_security_signals FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_source_revisions ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_source_revisions_insert ON public.evidence_source_revisions FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_source_revisions_pe_e84cf09f ON public.evidence_source_revisions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_source_revisions_select ON public.evidence_source_revisions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.evidence_sources ENABLE ROW LEVEL SECURITY;

CREATE POLICY evidence_sources_insert ON public.evidence_sources FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_sources_pe_27fc0bdf ON public.evidence_sources FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY evidence_sources_select ON public.evidence_sources FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY evidence_sources_update ON public.evidence_sources FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_insert ON public.evidence_equivalence_draft_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.evidence_equivalence_revision_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.topic_draft_envelopes FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.topic_draft_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.topic_membership_draft_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.topic_membership_revision_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_insert ON public.topic_revision_payloads FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));

CREATE POLICY feature_read ON public.evidence_equivalence_draft_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_read ON public.evidence_equivalence_revision_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY feature_read ON public.historical_topic_override_draft_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_read ON public.historical_topic_override_revision_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY feature_read ON public.topic_draft_envelopes FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_read ON public.topic_draft_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_read ON public.topic_membership_draft_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY feature_read ON public.topic_membership_revision_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY feature_read ON public.topic_revision_payloads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY heading_create ON public.recall_heading_vectors FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY heading_create ON public.remember_headings FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

ALTER TABLE public.heading_maintenance ENABLE ROW LEVEL SECURITY;

CREATE POLICY heading_maintenance ON public.recall_heading_vectors USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY heading_maintenance ON public.remember_headings USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY heading_progress ON public.heading_maintenance USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY heading_read ON public.recall_heading_vectors FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY heading_read ON public.remember_headings FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

ALTER TABLE public.historical_organization_assessments ENABLE ROW LEVEL SECURITY;

CREATE POLICY historical_organization_assessments_insert ON public.historical_organization_assessments FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY historical_organization_assessments_select ON public.historical_organization_assessments FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.historical_topic_marker_dispositions ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.historical_topic_override_draft_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.historical_topic_override_revision_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.identity_external_links ENABLE ROW LEVEL SECURITY;

CREATE POLICY identity_external_links_context_access ON public.identity_external_links USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (EXISTS ( SELECT 1
   FROM public.team_memberships membership
  WHERE ((membership.actor_identity_id = identity_external_links.identity_id) AND (membership.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (EXISTS ( SELECT 1
   FROM public.team_memberships membership
  WHERE ((membership.actor_identity_id = identity_external_links.identity_id) AND (membership.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));

ALTER TABLE public.knowledge_ingests ENABLE ROW LEVEL SECURITY;

CREATE POLICY knowledge_ingests_insert ON public.knowledge_ingests FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY knowledge_ingests_pe_196dcbc6 ON public.knowledge_ingests FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY knowledge_ingests_select ON public.knowledge_ingests FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY knowledge_ingests_update ON public.knowledge_ingests FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY marker_history_copy ON public.historical_topic_marker_dispositions FOR INSERT WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'migration'::text));

CREATE POLICY marker_history_read ON public.historical_topic_marker_dispositions FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.membership_grants ENABLE ROW LEVEL SECURITY;

CREATE POLICY membership_grants_context_access ON public.membership_grants USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (EXISTS ( SELECT 1
   FROM public.team_memberships m
  WHERE ((m.id = membership_grants.membership_id) AND (m.team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (EXISTS ( SELECT 1
   FROM public.team_memberships m
  WHERE ((m.id = membership_grants.membership_id) AND (m.team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))))));

ALTER TABLE public.memory_spaces ENABLE ROW LEVEL SECURITY;

CREATE POLICY memory_spaces_delete ON public.memory_spaces FOR DELETE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY memory_spaces_select ON public.memory_spaces FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)));

CREATE POLICY memory_spaces_update ON public.memory_spaces FOR UPDATE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY memory_spaces_write ON public.memory_spaces FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)));

CREATE POLICY migration_read ON public.data_migration_checkpoints FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY migration_read ON public.data_migration_runs FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY migration_write ON public.data_migration_checkpoints USING ((current_setting('app.tx_mode'::text, true) = 'migration'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'migration'::text));

CREATE POLICY migration_write ON public.data_migration_runs USING ((current_setting('app.tx_mode'::text, true) = 'migration'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'migration'::text));

ALTER TABLE public.oauth_access_tokens ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_access_tokens_system_access ON public.oauth_access_tokens USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.oauth_auth_requests ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_auth_requests_system_access ON public.oauth_auth_requests USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.oauth_authorization_codes ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_authorization_codes_system_access ON public.oauth_authorization_codes USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.oauth_clients ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_clients_system_access ON public.oauth_clients USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.oauth_grants ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_grants_system_access ON public.oauth_grants USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.oauth_refresh_tokens ENABLE ROW LEVEL SECURITY;

CREATE POLICY oauth_refresh_tokens_system_access ON public.oauth_refresh_tokens USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.operation_logs ENABLE ROW LEVEL SECURITY;

CREATE POLICY operation_logs_system_access ON public.operation_logs USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE POLICY outcome_read ON public.community_placement_outcomes FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(shared_space_id) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY outcome_read ON public.topic_assignment_outcomes FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(shared_space_id) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY outcome_write ON public.community_placement_outcomes FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(shared_space_id)))));

CREATE POLICY outcome_write ON public.topic_assignment_outcomes FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(shared_space_id)))));

ALTER TABLE public.ownership_aliases ENABLE ROW LEVEL SECURITY;

CREATE POLICY ownership_aliases_context_access ON public.ownership_aliases USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY private_memory_archive_isolation ON public.remember_attempt_diagnostics AS RESTRICTIVE FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY private_memory_archive_isolation ON public.remember_attempt_events AS RESTRICTIVE FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY private_memory_archive_isolation ON public.remember_failure_artifacts AS RESTRICTIVE FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY private_memory_archive_isolation ON public.semantic_assessments AS RESTRICTIVE FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.private_memory_erased_operations ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_erased_operations_owner ON public.private_memory_erased_operations FOR SELECT USING (((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_erased_operations_system ON public.private_memory_erased_operations USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.private_memory_erasure_idempotency_keys ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_erasure_idempotency_keys_system_access ON public.private_memory_erasure_idempotency_keys USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.private_memory_erasure_operations ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_erasure_operations_system_access ON public.private_memory_erasure_operations USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY private_memory_generation_rebase ON public.evidence_conflict_cases FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_conflict_cases.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_conflict_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_conflict_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_conflict_positions FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_conflict_positions.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_exact_aliases FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_exact_aliases.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_fragments FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_fragments.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_lifecycle_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_lifecycle_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_lifecycle_operations FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_lifecycle_operations.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_occurrences FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_occurrences.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_quarantines FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_quarantines.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_security_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_security_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_security_signals FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_security_signals.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_source_revisions FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_source_revisions.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.evidence_sources FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = evidence_sources.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.knowledge_ingests FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = knowledge_ingests.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.recall_feedback_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = recall_feedback_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_attempt_diagnostics FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_attempt_diagnostics.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_attempt_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_attempt_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_attempts FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_attempts.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_failure_artifacts FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_failure_artifacts.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_invocation_diagnostics FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_invocation_diagnostics.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_item_partitions FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_item_partitions.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.remember_submitted_items FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = remember_submitted_items.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.search_documents FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = search_documents.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.semantic_assessments FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = semantic_assessments.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.session_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = session_events.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.session_extraction_checkpoints FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = session_extraction_checkpoints.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.session_submission_diagnostics FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = session_submission_diagnostics.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.session_submission_receipts FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = session_submission_receipts.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

CREATE POLICY private_memory_generation_rebase ON public.session_submissions FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (EXISTS ( SELECT 1
   FROM public.private_memory_erasure_operations operation
  WHERE ((operation.id = (NULLIF(current_setting('app.private_erasure_operation_id'::text, true), ''::text))::uuid) AND (operation.status = 'processing'::text) AND (operation.team_id = session_submissions.team_id)))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_rebase_space_id'::text, true), ''::text))::uuid) AND (space_generation = public.dense_mem_active_space_generation(team_id, space_id))));

ALTER TABLE public.private_memory_legal_holds ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_legal_holds_system_access ON public.private_memory_legal_holds USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.private_memory_migration_constraints ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.private_memory_migration_records ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.private_memory_migration_state ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_migration_system ON public.private_memory_migration_constraints USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY private_memory_migration_system ON public.private_memory_migration_records USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY private_memory_migration_system ON public.private_memory_migration_state USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY private_memory_placement_erasure ON public.evidence_conflict_cases FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_conflict_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_conflict_positions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_exact_aliases FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_fragments FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_lifecycle_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_lifecycle_operations FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_occurrences FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_quarantines FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_security_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_security_signals FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_source_revisions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.evidence_sources FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.knowledge_ingests FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.recall_feedback_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.remember_attempt_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.remember_attempt_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.remember_attempts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.remember_failure_artifacts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.remember_invocation_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.search_documents FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.semantic_assessments FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.session_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.session_extraction_checkpoints FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.session_submission_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.session_submission_receipts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY private_memory_placement_erasure ON public.session_submissions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

ALTER TABLE public.private_memory_retention_runs ENABLE ROW LEVEL SECURITY;

CREATE POLICY private_memory_retention_runs_system_access ON public.private_memory_retention_runs USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.recall_feedback_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY recall_feedback_events_pe_cd4af7a3 ON public.recall_feedback_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY recall_feedback_events_system_access ON public.recall_feedback_events USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.recall_heading_vectors ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.recall_outcomes ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.recall_rerank_outcomes ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.remember_attempt_diagnostics ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_attempt_diagnostics_delete ON public.remember_attempt_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) AND ((current_setting('app.remember_attempt_diagnostic_purge'::text, true) = 'true'::text) OR (current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (EXISTS ( SELECT 1
   FROM public.remember_attempts attempt
  WHERE ((attempt.team_id = remember_attempt_diagnostics.team_id) AND (attempt.attempt_id = remember_attempt_diagnostics.attempt_id) AND (attempt.owner_profile_id = remember_attempt_diagnostics.owner_profile_id) AND (attempt.space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)))))));

CREATE POLICY remember_attempt_diagnostics_insert ON public.remember_attempt_diagnostics FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_attempt_diagnostics_select ON public.remember_attempt_diagnostics FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_attempt_diagnostics_update ON public.remember_attempt_diagnostics FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (((NULLIF(current_setting('app.remember_attempt_diagnostic_retention_space_id'::text, true), ''::text))::uuid IS NOT NULL) OR (current_setting('app.remember_attempt_diagnostic_purge'::text, true) = 'true'::text))));

ALTER TABLE public.remember_attempt_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_attempt_events_delete ON public.remember_attempt_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (EXISTS ( SELECT 1
   FROM public.remember_attempts attempt
  WHERE ((attempt.team_id = remember_attempt_events.team_id) AND (attempt.attempt_id = remember_attempt_events.attempt_id) AND (attempt.owner_profile_id = remember_attempt_events.owner_profile_id) AND (attempt.space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid))))));

CREATE POLICY remember_attempt_events_immutable_delete ON public.remember_attempt_events FOR DELETE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_attempt_events_immutable_update ON public.remember_attempt_events FOR UPDATE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_attempt_events_insert ON public.remember_attempt_events FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_attempt_events_select ON public.remember_attempt_events FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.remember_attempts ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_attempts_delete ON public.remember_attempts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY remember_attempts_immutable_delete ON public.remember_attempts FOR DELETE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_attempts_immutable_update ON public.remember_attempts FOR UPDATE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_attempts_insert ON public.remember_attempts FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_attempts_select ON public.remember_attempts FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.remember_failure_artifacts ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_failure_artifacts_delete ON public.remember_failure_artifacts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) AND (EXISTS ( SELECT 1
   FROM public.remember_attempts attempt
  WHERE ((attempt.team_id = remember_failure_artifacts.team_id) AND (attempt.attempt_id = remember_failure_artifacts.attempt_id) AND (attempt.owner_profile_id = remember_failure_artifacts.owner_profile_id) AND ((current_setting('app.remember_failure_artifact_purge'::text, true) = 'true'::text) OR ((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (attempt.space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid))))))));

CREATE POLICY remember_failure_artifacts_immutable_delete ON public.remember_failure_artifacts FOR DELETE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_failure_artifacts_immutable_update ON public.remember_failure_artifacts FOR UPDATE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_failure_artifacts_insert ON public.remember_failure_artifacts FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_failure_artifacts_select ON public.remember_failure_artifacts FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_failure_artifacts_update ON public.remember_failure_artifacts FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((NULLIF(current_setting('app.remember_failure_artifact_retention_space_id'::text, true), ''::text))::uuid IS NOT NULL))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((NULLIF(current_setting('app.remember_failure_artifact_retention_space_id'::text, true), ''::text))::uuid IS NOT NULL)));

ALTER TABLE public.remember_headings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.remember_invocation_diagnostics ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_invocation_diagnostics_delete ON public.remember_invocation_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) AND ((current_setting('app.remember_attempt_diagnostic_purge'::text, true) = 'true'::text) OR (current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_invocation_diagnostics_insert ON public.remember_invocation_diagnostics FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY remember_invocation_diagnostics_select ON public.remember_invocation_diagnostics FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY remember_invocation_diagnostics_update ON public.remember_invocation_diagnostics FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((NULLIF(current_setting('app.remember_attempt_diagnostic_retention_space_id'::text, true), ''::text))::uuid = space_id))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((NULLIF(current_setting('app.remember_attempt_diagnostic_retention_space_id'::text, true), ''::text))::uuid = space_id)));

ALTER TABLE public.remember_item_partitions ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_item_partitions_delete ON public.remember_item_partitions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY remember_item_partitions_insert ON public.remember_item_partitions FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY remember_item_partitions_select ON public.remember_item_partitions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.remember_submitted_items ENABLE ROW LEVEL SECURITY;

CREATE POLICY remember_submitted_items_delete ON public.remember_submitted_items FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY remember_submitted_items_insert ON public.remember_submitted_items FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));
