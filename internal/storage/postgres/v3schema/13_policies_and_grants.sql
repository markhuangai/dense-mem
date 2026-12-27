CREATE POLICY remember_submitted_items_select ON public.remember_submitted_items FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.search_documents ENABLE ROW LEVEL SECURITY;

CREATE POLICY search_documents_insert ON public.search_documents FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY search_documents_pe_d93bd661 ON public.search_documents FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY search_documents_select ON public.search_documents FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY search_documents_update ON public.search_documents FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.search_projection_generations ENABLE ROW LEVEL SECURITY;

CREATE POLICY search_projection_generations_insert ON public.search_projection_generations FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY search_projection_generations_select ON public.search_projection_generations FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

CREATE POLICY search_projection_generations_update ON public.search_projection_generations FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.search_reconciliation_runs ENABLE ROW LEVEL SECURITY;

CREATE POLICY search_reconciliation_runs_system_access ON public.search_reconciliation_runs USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.semantic_assessments ENABLE ROW LEVEL SECURITY;

CREATE POLICY semantic_assessments_delete ON public.semantic_assessments FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (EXISTS ( SELECT 1
   FROM public.remember_attempts attempt
  WHERE ((attempt.team_id = semantic_assessments.team_id) AND (attempt.attempt_id = semantic_assessments.attempt_id) AND (attempt.owner_profile_id = semantic_assessments.owner_profile_id) AND (attempt.space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid))))));

CREATE POLICY semantic_assessments_immutable_delete ON public.semantic_assessments FOR DELETE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY semantic_assessments_immutable_update ON public.semantic_assessments FOR UPDATE USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY semantic_assessments_insert ON public.semantic_assessments FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

CREATE POLICY semantic_assessments_select ON public.semantic_assessments FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.session_events ENABLE ROW LEVEL SECURITY;

CREATE POLICY session_events_delete ON public.session_events FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY session_events_insert ON public.session_events FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_events.team_id) AND (space.id = session_events.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY session_events_select ON public.session_events FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY session_events_update ON public.session_events FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text)))));

ALTER TABLE public.session_extraction_checkpoints ENABLE ROW LEVEL SECURITY;

CREATE POLICY session_extraction_checkpoints_delete ON public.session_extraction_checkpoints FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY session_extraction_checkpoints_insert ON public.session_extraction_checkpoints FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_extraction_checkpoints.team_id) AND (space.id = session_extraction_checkpoints.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY session_extraction_checkpoints_select ON public.session_extraction_checkpoints FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.session_submission_diagnostics ENABLE ROW LEVEL SECURITY;

CREATE POLICY session_submission_diagnostics_delete ON public.session_submission_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY session_submission_diagnostics_insert ON public.session_submission_diagnostics FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_submission_diagnostics.team_id) AND (space.id = session_submission_diagnostics.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY session_submission_diagnostics_retention ON public.session_submission_diagnostics FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (current_setting('app.session_diagnostic_purge'::text, true) = 'true'::text) AND (expires_at <= clock_timestamp()) AND (NOT (EXISTS ( SELECT 1
   FROM public.private_memory_legal_holds
  WHERE ((private_memory_legal_holds.space_id = session_submission_diagnostics.space_id) AND (private_memory_legal_holds.released_at IS NULL)))))));

CREATE POLICY session_submission_diagnostics_select ON public.session_submission_diagnostics FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.session_submission_receipts ENABLE ROW LEVEL SECURITY;

CREATE POLICY session_submission_receipts_delete ON public.session_submission_receipts FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY session_submission_receipts_insert ON public.session_submission_receipts FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_submission_receipts.team_id) AND (space.id = session_submission_receipts.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY session_submission_receipts_select ON public.session_submission_receipts FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

ALTER TABLE public.session_submissions ENABLE ROW LEVEL SECURITY;

CREATE POLICY session_submissions_delete ON public.session_submissions FOR DELETE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (space_id = (NULLIF(current_setting('app.private_erasure_space_id'::text, true), ''::text))::uuid)));

CREATE POLICY session_submissions_insert ON public.session_submissions FOR INSERT WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_submissions.team_id) AND (space.id = session_submissions.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id)))));

CREATE POLICY session_submissions_select ON public.session_submissions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))));

CREATE POLICY session_submissions_update ON public.session_submissions FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND public.dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text)))));

ALTER TABLE public.sso_control_admin_groups ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_control_admin_groups_system_access ON public.sso_control_admin_groups USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_control_oauth_states ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_control_oauth_states_system_access ON public.sso_control_oauth_states USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_control_sessions ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_control_sessions_system_access ON public.sso_control_sessions USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_connectors ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_connectors_system_access ON public.sso_directory_connectors USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_group_bindings ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_group_bindings_system_access ON public.sso_directory_group_bindings USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_group_memberships ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_group_memberships_system_access ON public.sso_directory_group_memberships USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_groups ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_groups_system_access ON public.sso_directory_groups USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_issues ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_issues_system_access ON public.sso_directory_issues USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_oauth_tokens ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_oauth_tokens_system_access ON public.sso_directory_oauth_tokens USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_directory_users ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_directory_users_system_access ON public.sso_directory_users USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_entitlement_cache ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_entitlement_cache_system_access ON public.sso_entitlement_cache USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_group_mappings ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_group_mappings_system_access ON public.sso_group_mappings USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE POLICY sso_group_mappings_team_read ON public.sso_group_mappings FOR SELECT USING ((team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)));

ALTER TABLE public.sso_identities ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_identities_system_access ON public.sso_identities USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_oauth_states ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_oauth_states_system_access ON public.sso_oauth_states USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_providers ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_providers_system_access ON public.sso_providers USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.sso_sessions ENABLE ROW LEVEL SECURITY;

CREATE POLICY sso_sessions_system_access ON public.sso_sessions USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.team_memberships ENABLE ROW LEVEL SECURITY;

CREATE POLICY team_memberships_context_access ON public.team_memberships USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.team_transfer_choices ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_comparison_progress ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_comparisons ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_copies ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_embedding_mappings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_fences ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_fragments ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_group_comparisons ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_history ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_identity ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_identity_mappings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_jobs ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_mapping_snapshots ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_nonces ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_pairings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_parts ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_privacy_hold_spaces ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_privacy_operations ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_privacy_peer_polls ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_privacy_targets ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_rebuild_consents ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_rebuild_documents ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_rebuild_history ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_record_copies ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_reviews ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_snapshot_cursors ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_start_receipts ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.team_transfer_validated_rows ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.teams ENABLE ROW LEVEL SECURITY;

CREATE POLICY teams_directory_system_insert ON public.teams FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((directory_managed AND (directory_connector_id IS NOT NULL) AND (directory_group_id IS NOT NULL)) OR ((NOT directory_managed) AND (directory_connector_id IS NULL) AND (directory_group_id IS NULL)))));

CREATE POLICY teams_directory_system_update ON public.teams FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND directory_managed)) WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND ((directory_managed AND (directory_connector_id IS NOT NULL) AND (directory_group_id IS NOT NULL)) OR ((NOT directory_managed) AND (directory_connector_id IS NULL) AND (directory_group_id IS NULL)))));

CREATE POLICY teams_self_access ON public.teams USING ((id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))) WITH CHECK ((id = COALESCE((NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid, (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)));

CREATE POLICY teams_system_read_access ON public.teams FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.topic_assignment_outcomes ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_catalog_heads ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_catalog_heads_insert ON public.topic_catalog_heads FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_catalog_heads_select ON public.topic_catalog_heads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_catalog_heads_update ON public.topic_catalog_heads FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text))))))) WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.topic_consolidation_assessments ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_derived_scope ON public.topic_consolidation_assessments USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

CREATE POLICY topic_derived_scope ON public.topic_embeddings USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

ALTER TABLE public.topic_draft_envelopes ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_draft_heads ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_draft_heads_insert ON public.topic_draft_heads FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_draft_heads_select ON public.topic_draft_heads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.topic_draft_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_draft_revisions ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_draft_revisions_insert ON public.topic_draft_revisions FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_draft_revisions_select ON public.topic_draft_revisions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_drafts_update ON public.topic_draft_heads FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE (s.lifecycle_state = 'active'::text)))))) WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));

ALTER TABLE public.topic_embeddings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_attempts ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_batches ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_community_work ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_markers ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_runs ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_sources ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_state ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_teams ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_windows ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_maintenance_work ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_membership_draft_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_membership_revision_payloads ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_memberships ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.topic_publications ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_publications_insert ON public.topic_publications FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_publications_select ON public.topic_publications FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.topic_record_heads ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_record_heads_insert ON public.topic_record_heads FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_record_heads_select ON public.topic_record_heads FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_record_heads_update ON public.topic_record_heads FOR UPDATE USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text))))))) WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));

ALTER TABLE public.topic_record_revisions ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_record_revisions_insert ON public.topic_record_revisions FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_record_revisions_select ON public.topic_record_revisions FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_relational_scope ON public.evidence_equivalences USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

CREATE POLICY topic_relational_scope ON public.topic_memberships USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

CREATE POLICY topic_relational_scope ON public.topics USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id)))));

ALTER TABLE public.topic_revision_dependencies ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_revision_dependencies_insert ON public.topic_revision_dependencies FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_revision_dependencies_select ON public.topic_revision_dependencies FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.topic_revision_payloads ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_shared ON public.topic_maintenance_batches USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text))))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_shared ON public.topic_maintenance_markers USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((shared_space_id, space_generation) = ( SELECT space.id,
    space.generation
   FROM public.memory_spaces space
  WHERE ((space.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (space.kind = 'team_shared'::text) AND (space.lifecycle_state = 'active'::text))))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((shared_space_id, space_generation) = ( SELECT space.id,
    space.generation
   FROM public.memory_spaces space
  WHERE ((space.team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (space.kind = 'team_shared'::text) AND (space.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_shared ON public.topic_maintenance_sources USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text))))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_shared ON public.topic_maintenance_teams USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text))))))) WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

ALTER TABLE public.topic_source_dependencies ENABLE ROW LEVEL SECURITY;

CREATE POLICY topic_source_dependencies_insert ON public.topic_source_dependencies FOR INSERT WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));

CREATE POLICY topic_source_dependencies_select ON public.topic_source_dependencies FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id,
    s.id,
    s.generation
   FROM public.memory_spaces s
  WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));

CREATE POLICY topic_system ON public.topic_maintenance_attempts USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY topic_system ON public.topic_maintenance_runs USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY topic_system ON public.topic_maintenance_state USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY topic_system ON public.topic_maintenance_windows USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY topic_work_scope ON public.topic_maintenance_work FOR SELECT USING (((( SELECT current_setting('app.tx_mode'::text, true) AS current_setting) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = ( SELECT (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid AS "nullif")) AND (shared_space_id = public.dense_mem_team_shared_space(team_id)) AND (space_generation = public.dense_mem_active_space_generation(team_id, shared_space_id)) AND ((( SELECT current_setting('app.tx_mode'::text, true) AS current_setting) = 'team'::text) OR public.dense_mem_space_allowed(shared_space_id))));

CREATE POLICY topic_work_system ON public.topic_maintenance_work USING ((( SELECT current_setting('app.tx_mode'::text, true) AS current_setting) = ANY (ARRAY['system'::text, 'migration'::text])));

ALTER TABLE public.topics ENABLE ROW LEVEL SECURITY;

CREATE POLICY transfer_history_insert ON public.remember_item_partitions FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = remember_item_partitions.team_id) AND (space.id = remember_item_partitions.space_id) AND (space.generation >= remember_item_partitions.space_generation) AND ((NOT false) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_history_insert ON public.remember_submitted_items FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = remember_submitted_items.team_id) AND (space.id = remember_submitted_items.space_id) AND (space.generation >= remember_submitted_items.space_generation) AND ((NOT false) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_history_insert ON public.session_events FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_events.team_id) AND (space.id = session_events.space_id) AND (space.generation >= session_events.space_generation) AND ((NOT true) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_history_insert ON public.session_extraction_checkpoints FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_extraction_checkpoints.team_id) AND (space.id = session_extraction_checkpoints.space_id) AND (space.generation >= session_extraction_checkpoints.space_generation) AND ((NOT true) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_history_insert ON public.session_submission_receipts FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_submission_receipts.team_id) AND (space.id = session_submission_receipts.space_id) AND (space.generation >= session_submission_receipts.space_generation) AND ((NOT true) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_history_insert ON public.session_submissions FOR INSERT WITH CHECK ((public.dense_mem_transfer_staging_team(team_id) AND (space_generation > 0) AND (EXISTS ( SELECT 1
   FROM public.memory_spaces space
  WHERE ((space.team_id = session_submissions.team_id) AND (space.id = session_submissions.space_id) AND (space.generation >= session_submissions.space_generation) AND ((NOT true) OR (space.kind = 'private'::text)))))));

CREATE POLICY transfer_internal ON public.team_transfer_choices USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_comparison_progress USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_comparisons USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_copies USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_embedding_mappings USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_fences USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_fragments USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_group_comparisons USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_history USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_identity USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_identity_mappings USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_jobs USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_mapping_snapshots USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_nonces USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_pairings USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_parts USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_privacy_hold_spaces USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_privacy_operations USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_privacy_peer_polls USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_privacy_targets USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_rebuild_consents USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_rebuild_documents USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_rebuild_history USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_record_copies USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_reviews USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_snapshot_cursors USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_start_receipts USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_internal ON public.team_transfer_validated_rows USING ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text]))) WITH CHECK ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])));

CREATE POLICY transfer_marker_history_insert ON public.historical_topic_marker_dispositions FOR INSERT WITH CHECK (public.dense_mem_transfer_staging_team(team_id));

ALTER TABLE public.usage_credential_buckets ENABLE ROW LEVEL SECURITY;

CREATE POLICY usage_credential_buckets_system_access ON public.usage_credential_buckets USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE POLICY usage_credential_buckets_team_read ON public.usage_credential_buckets FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = 'team'::text) AND ((team_id)::text = current_setting('app.current_team_id'::text, true))));

ALTER TABLE public.usage_metric_buckets ENABLE ROW LEVEL SECURITY;

CREATE POLICY usage_metric_buckets_system_access ON public.usage_metric_buckets USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

CREATE POLICY usage_metric_buckets_team_read ON public.usage_metric_buckets FOR SELECT USING (((current_setting('app.tx_mode'::text, true) = 'team'::text) AND ((team_id)::text = current_setting('app.current_team_id'::text, true))));

ALTER TABLE public.usage_metric_flushes ENABLE ROW LEVEL SECURITY;

CREATE POLICY usage_metric_flushes_system_access ON public.usage_metric_flushes USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.user_portal_sessions ENABLE ROW LEVEL SECURITY;

CREATE POLICY user_portal_sessions_system_access ON public.user_portal_sessions USING ((current_setting('app.tx_mode'::text, true) = 'system'::text)) WITH CHECK ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_compatibility_markers ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_compatibility_markers_system_insert ON public.v2_compatibility_markers FOR INSERT WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'system'::text) AND (marker_kind = 'v2_cutover'::text) AND (status = 'compatible'::text)));

CREATE POLICY v2_compatibility_markers_system_select ON public.v2_compatibility_markers FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_checkpoints ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_checkpoints_system_select ON public.v2_migration_checkpoints FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_corpus_items ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_corpus_items_system_select ON public.v2_migration_corpus_items FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_errors ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_errors_system_select ON public.v2_migration_errors FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_exclusions ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_exclusions_system_select ON public.v2_migration_exclusions FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_gate_results ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_gate_results_system_select ON public.v2_migration_gate_results FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_operator_actions ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_operator_actions_system_select ON public.v2_migration_operator_actions FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_runs ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_runs_system_select ON public.v2_migration_runs FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE public.v2_migration_source_maps ENABLE ROW LEVEL SECURITY;

CREATE POLICY v2_migration_source_maps_system_select ON public.v2_migration_source_maps FOR SELECT USING ((current_setting('app.tx_mode'::text, true) = 'system'::text));

REVOKE ALL ON FUNCTION public.dense_mem_active_space_generation(p_team_id uuid, p_space_id uuid) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.dense_mem_create_operation_log_partition(p_parent regclass, p_day date) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.dense_mem_lock_memory_space(p_team_id uuid, p_space_id uuid) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.dense_mem_maintain_operation_log_partitions(p_retention_days integer, p_max_bytes bigint, p_precreate_days integer, p_lock_timeout_ms integer) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.dense_mem_measure_operation_log_storage() FROM PUBLIC;

REVOKE ALL ON FUNCTION public.validate_synchronous_write_space_generation() FROM PUBLIC;
