-- Lock/rewrite impact: ALTER POLICY takes a brief ACCESS EXCLUSIVE lock on each of the 79 policy tables
--   inside one transaction (lock_timeout 5s); no table rewrite, no index change.
-- RLS impact: row visibility and write checks are unchanged. Per-row calls to the plpgsql helpers
--   dense_mem_team_shared_space, dense_mem_active_space_generation and dense_mem_team_shared_generation
--   become uncorrelated subqueries over memory_spaces, evaluated once per statement under the caller's
--   memory_spaces RLS. Every rewritten arm already requires the current team or system/migration mode,
--   which is exactly what memory_spaces RLS exposes. private_memory_generation_rebase is intentionally unchanged.
--   Approved edge (issue #874): a team/profile transaction with no team ID now sees no rows instead of
--   raising in dense_mem_team_shared_space; the Go RLS helper rejects such transactions first.
-- Backfill: none.
-- Backward compatibility: older binaries refuse this newer schema (migration_startup.go); deploy with
--   ADR 0021's offline upgrade procedure.
-- Rollback: goose down with this binary restores every original expression verbatim before writes
--   reopen; otherwise restore the verified backup.

-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';
-- +goose StatementEnd

-- +goose StatementBegin
DO $precondition$
DECLARE mismatched TEXT;
BEGIN
    CREATE TEMP TABLE statement_scoped_policy_expectation(tablename TEXT, policyname TEXT, qual TEXT, with_check TEXT) ON COMMIT DROP;
    INSERT INTO statement_scoped_policy_expectation VALUES
    ('community_placement_outcomes', 'outcome_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('community_placement_outcomes', 'outcome_write', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id))))$expr$),
    ('evidence_conflict_cases', 'evidence_conflict_cases_profile_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)) AND (status = 'open'::text)))$expr$),
    ('evidence_conflict_cases', 'evidence_conflict_cases_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$, NULL),
    ('evidence_conflict_cases', 'evidence_conflict_cases_update', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)) AND (status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text]))))$expr$),
    ('evidence_conflict_events', 'evidence_conflict_events_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$),
    ('evidence_conflict_events', 'evidence_conflict_events_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$, NULL),
    ('evidence_conflict_positions', 'evidence_conflict_positions_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$),
    ('evidence_conflict_positions', 'evidence_conflict_positions_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id))))$expr$, NULL),
    ('evidence_equivalence_draft_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))))$expr$),
    ('evidence_equivalence_draft_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))$expr$, NULL),
    ('evidence_equivalence_outcomes', 'equivalence_outcome_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('evidence_equivalence_outcomes', 'equivalence_outcome_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('evidence_equivalence_revision_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))))$expr$),
    ('evidence_equivalence_revision_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('evidence_equivalences', 'topic_relational_scope', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL),
    ('historical_organization_assessments', 'historical_organization_assessments_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('historical_organization_assessments', 'historical_organization_assessments_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('historical_topic_override_draft_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))$expr$, NULL),
    ('historical_topic_override_revision_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('remember_attempt_diagnostics', 'private_memory_archive_isolation', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('remember_attempt_events', 'private_memory_archive_isolation', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('remember_failure_artifacts', 'private_memory_archive_isolation', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('remember_item_partitions', 'remember_item_partitions_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('remember_item_partitions', 'remember_item_partitions_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('remember_submitted_items', 'remember_submitted_items_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('remember_submitted_items', 'remember_submitted_items_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('semantic_assessments', 'private_memory_archive_isolation', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_events', 'session_events_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_events.team_id) AND (space.id = session_events.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('session_events', 'session_events_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_events', 'session_events_update', $expr$((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))$expr$),
    ('session_extraction_checkpoints', 'session_extraction_checkpoints_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_extraction_checkpoints.team_id) AND (space.id = session_extraction_checkpoints.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('session_extraction_checkpoints', 'session_extraction_checkpoints_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_submission_diagnostics', 'session_submission_diagnostics_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_diagnostics.team_id) AND (space.id = session_submission_diagnostics.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('session_submission_diagnostics', 'session_submission_diagnostics_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_submission_receipts', 'session_submission_receipts_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_receipts.team_id) AND (space.id = session_submission_receipts.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('session_submission_receipts', 'session_submission_receipts_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_submissions', 'session_submissions_insert', NULL, $expr$((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submissions.team_id) AND (space.id = session_submissions.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id))))$expr$),
    ('session_submissions', 'session_submissions_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))$expr$, NULL),
    ('session_submissions', 'session_submissions_update', $expr$((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))$expr$),
    ('topic_assignment_outcomes', 'outcome_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_assignment_outcomes', 'outcome_write', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id))))$expr$),
    ('topic_catalog_heads', 'topic_catalog_heads_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_catalog_heads', 'topic_catalog_heads_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_catalog_heads', 'topic_catalog_heads_update', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))$expr$),
    ('topic_consolidation_assessments', 'topic_derived_scope', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL),
    ('topic_draft_envelopes', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))))$expr$),
    ('topic_draft_envelopes', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))$expr$, NULL),
    ('topic_draft_heads', 'topic_draft_heads_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_draft_heads', 'topic_draft_heads_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_draft_heads', 'topic_drafts_update', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_draft_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))))$expr$),
    ('topic_draft_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))$expr$, NULL),
    ('topic_draft_revisions', 'topic_draft_revisions_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_draft_revisions', 'topic_draft_revisions_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_embeddings', 'topic_derived_scope', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL),
    ('topic_maintenance_batches', 'topic_shared', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$),
    ('topic_maintenance_community_work', 'community_work_access', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL),
    ('topic_maintenance_sources', 'topic_shared', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$),
    ('topic_maintenance_teams', 'topic_shared', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$),
    ('topic_membership_draft_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))))$expr$),
    ('topic_membership_draft_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))$expr$, NULL),
    ('topic_membership_revision_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))))$expr$),
    ('topic_membership_revision_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_memberships', 'topic_relational_scope', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL),
    ('topic_publications', 'topic_publications_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_publications', 'topic_publications_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_record_heads', 'topic_record_heads_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_record_heads', 'topic_record_heads_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_record_heads', 'topic_record_heads_update', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))$expr$),
    ('topic_record_revisions', 'topic_record_revisions_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_record_revisions', 'topic_record_revisions_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_revision_dependencies', 'topic_revision_dependencies_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_revision_dependencies', 'topic_revision_dependencies_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_revision_payloads', 'feature_insert', NULL, $expr$((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))))$expr$),
    ('topic_revision_payloads', 'feature_read', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topic_source_dependencies', 'topic_source_dependencies_insert', NULL, $expr$((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))$expr$),
    ('topic_source_dependencies', 'topic_source_dependencies_select', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id))))$expr$, NULL),
    ('topics', 'topic_relational_scope', $expr$((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id))))$expr$, NULL);
    SELECT string_agg(e.tablename || '.' || e.policyname, ', ') INTO mismatched
    FROM statement_scoped_policy_expectation e
    LEFT JOIN pg_policies p ON p.schemaname = 'public' AND p.tablename = e.tablename AND p.policyname = e.policyname
    WHERE p.policyname IS NULL OR p.qual IS DISTINCT FROM e.qual OR p.with_check IS DISTINCT FROM e.with_check;
    IF mismatched IS NOT NULL THEN
        RAISE EXCEPTION 'statement-scoped space policies: unexpected policy definitions: %', mismatched;
    END IF;
    SELECT string_agg(p.tablename || '.' || p.policyname, ', ') INTO mismatched
    FROM pg_policies p
    LEFT JOIN statement_scoped_policy_expectation e ON e.tablename = p.tablename AND e.policyname = p.policyname
    WHERE p.schemaname = 'public' AND e.policyname IS NULL AND p.policyname <> 'private_memory_generation_rebase'
      AND concat(p.qual, ' ', p.with_check) ~ 'dense_mem_(team_shared_space|active_space_generation|team_shared_generation)\(';
    IF mismatched IS NOT NULL THEN
        RAISE EXCEPTION 'statement-scoped space policies: unlisted policies call a space helper: %', mismatched;
    END IF;
END
$precondition$;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_read ON community_placement_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_write ON community_placement_outcomes
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_profile_insert ON evidence_conflict_cases
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)) AND (status = 'open'::text))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_select ON evidence_conflict_cases
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_update ON evidence_conflict_cases
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)) AND (status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text])))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_events_insert ON evidence_conflict_events
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_events_select ON evidence_conflict_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_positions_insert ON evidence_conflict_positions
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_positions_select ON evidence_conflict_positions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (((team_id, space_id) IN ( SELECT s.team_id, s.id FROM memory_spaces s WHERE (s.kind = 'team_shared'::text))) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON evidence_equivalence_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON evidence_equivalence_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY equivalence_outcome_insert ON evidence_equivalence_outcomes
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY equivalence_outcome_select ON evidence_equivalence_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON evidence_equivalence_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON evidence_equivalence_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON evidence_equivalences
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY historical_organization_assessments_insert ON historical_organization_assessments
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY historical_organization_assessments_select ON historical_organization_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON historical_topic_override_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON historical_topic_override_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_attempt_diagnostics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_attempt_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_failure_artifacts
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_item_partitions_insert ON remember_item_partitions
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_item_partitions_select ON remember_item_partitions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_submitted_items_insert ON remember_submitted_items
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_submitted_items_select ON remember_submitted_items
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON semantic_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_insert ON session_events
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_events.team_id) AND (space.id = session_events.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_select ON session_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_update ON session_events
    USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_extraction_checkpoints_insert ON session_extraction_checkpoints
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_extraction_checkpoints.team_id) AND (space.id = session_extraction_checkpoints.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_extraction_checkpoints_select ON session_extraction_checkpoints
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_diagnostics_insert ON session_submission_diagnostics
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_diagnostics.team_id) AND (space.id = session_submission_diagnostics.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_diagnostics_select ON session_submission_diagnostics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_receipts_insert ON session_submission_receipts
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_receipts.team_id) AND (space.id = session_submission_receipts.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_receipts_select ON session_submission_receipts
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_insert ON session_submissions
    WITH CHECK ((((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submissions.team_id) AND (space.id = session_submissions.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_select ON session_submissions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_update ON session_submissions
    USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND ((team_id, space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_read ON topic_assignment_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_write ON topic_assignment_outcomes
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_insert ON topic_catalog_heads
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_select ON topic_catalog_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_update ON topic_catalog_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))))
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_derived_scope ON topic_consolidation_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_draft_envelopes
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_draft_envelopes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_heads_insert ON topic_draft_heads
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_heads_select ON topic_draft_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_drafts_update ON topic_draft_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE (s.lifecycle_state = 'active'::text))))))
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_revisions_insert ON topic_draft_revisions
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_revisions_select ON topic_draft_revisions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_derived_scope ON topic_embeddings
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_batches
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY community_work_access ON topic_maintenance_community_work
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_sources
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_teams
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_membership_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_membership_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_membership_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_membership_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON topic_memberships
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_publications_insert ON topic_publications
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_publications_select ON topic_publications
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_insert ON topic_record_heads
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_select ON topic_record_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_update ON topic_record_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))))
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_revisions_insert ON topic_record_revisions
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_revisions_select ON topic_record_revisions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_revision_dependencies_insert ON topic_revision_dependencies
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_revision_dependencies_select ON topic_revision_dependencies
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR (((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_source_dependencies_insert ON topic_source_dependencies
    WITH CHECK ((((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_source_dependencies_select ON topic_source_dependencies
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON topics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((team_id, shared_space_id, space_generation) IN ( SELECT s.team_id, s.id, s.generation FROM memory_spaces s WHERE ((s.kind = 'team_shared'::text) AND (s.lifecycle_state = 'active'::text)))) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
DO $postcondition$
DECLARE remaining TEXT;
BEGIN
    SELECT string_agg(tablename || '.' || policyname, ', ') INTO remaining
    FROM pg_policies
    WHERE schemaname = 'public' AND policyname <> 'private_memory_generation_rebase'
      AND concat(qual, ' ', with_check) ~ 'dense_mem_(team_shared_space|active_space_generation|team_shared_generation)\(';
    IF remaining IS NOT NULL THEN
        RAISE EXCEPTION 'statement-scoped space policies: helpers remain in %', remaining;
    END IF;
END
$postcondition$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_read ON community_placement_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_write ON community_placement_outcomes
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_profile_insert ON evidence_conflict_cases
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)) AND (status = 'open'::text))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_select ON evidence_conflict_cases
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_cases_update ON evidence_conflict_cases
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)) AND (status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text])))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_events_insert ON evidence_conflict_events
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_events_select ON evidence_conflict_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_positions_insert ON evidence_conflict_positions
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY evidence_conflict_positions_select ON evidence_conflict_positions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND ((space_id = dense_mem_team_shared_space(team_id)) OR dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON evidence_equivalence_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON evidence_equivalence_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY equivalence_outcome_insert ON evidence_equivalence_outcomes
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY equivalence_outcome_select ON evidence_equivalence_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'team'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON evidence_equivalence_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON evidence_equivalence_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON evidence_equivalences
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY historical_organization_assessments_insert ON historical_organization_assessments
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY historical_organization_assessments_select ON historical_organization_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON historical_topic_override_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON historical_topic_override_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_attempt_diagnostics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_attempt_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON remember_failure_artifacts
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_item_partitions_insert ON remember_item_partitions
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_item_partitions_select ON remember_item_partitions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_submitted_items_insert ON remember_submitted_items
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY remember_submitted_items_select ON remember_submitted_items
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY private_memory_archive_isolation ON semantic_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (space_id IS NULL) OR (dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_insert ON session_events
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_events.team_id) AND (space.id = session_events.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_select ON session_events
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_events_update ON session_events
    USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_extraction_checkpoints_insert ON session_extraction_checkpoints
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_extraction_checkpoints.team_id) AND (space.id = session_extraction_checkpoints.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_extraction_checkpoints_select ON session_extraction_checkpoints
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_diagnostics_insert ON session_submission_diagnostics
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_diagnostics.team_id) AND (space.id = session_submission_diagnostics.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_diagnostics_select ON session_submission_diagnostics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_receipts_insert ON session_submission_receipts
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submission_receipts.team_id) AND (space.id = session_submission_receipts.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submission_receipts_select ON session_submission_receipts
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_insert ON session_submissions
    WITH CHECK (((space_generation = dense_mem_active_space_generation(team_id, space_id)) AND (EXISTS ( SELECT 1
   FROM memory_spaces space
  WHERE ((space.team_id = session_submissions.team_id) AND (space.id = session_submissions.space_id) AND (space.kind = 'private'::text)))) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_select ON session_submissions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY session_submissions_update ON session_submissions
    USING (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(space_id) AND (space_generation = dense_mem_active_space_generation(team_id, space_id))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_read ON topic_assignment_outcomes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY outcome_write ON topic_assignment_outcomes
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_insert ON topic_catalog_heads
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_select ON topic_catalog_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_catalog_heads_update ON topic_catalog_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_derived_scope ON topic_consolidation_assessments
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_draft_envelopes
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_draft_envelopes
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_heads_insert ON topic_draft_heads
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_heads_select ON topic_draft_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_drafts_update ON topic_draft_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_revisions_insert ON topic_draft_revisions
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_draft_revisions_select ON topic_draft_revisions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_derived_scope ON topic_embeddings
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_batches
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY community_work_access ON topic_maintenance_community_work
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_sources
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_shared ON topic_maintenance_teams
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_membership_draft_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_membership_draft_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND (current_setting('app.tx_mode'::text, true) = 'profile'::text) AND (owner_profile_id = (NULLIF(current_setting('app.current_profile_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_membership_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_membership_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON topic_memberships
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_publications_insert ON topic_publications
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_publications_select ON topic_publications
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_insert ON topic_record_heads
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_select ON topic_record_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_heads_update ON topic_record_heads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))))
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_revisions_insert ON topic_record_revisions
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_record_revisions_select ON topic_record_revisions
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_revision_dependencies_insert ON topic_revision_dependencies
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_revision_dependencies_select ON topic_revision_dependencies
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_insert ON topic_revision_payloads
    WITH CHECK (((current_setting('app.tx_mode'::text, true) = 'migration'::text) OR ((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'system'::text) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid))))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY feature_read ON topic_revision_payloads
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_source_dependencies_insert ON topic_source_dependencies
    WITH CHECK (((shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_source_dependencies_select ON topic_source_dependencies
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['system'::text, 'migration'::text])) OR ((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['team'::text, 'profile'::text])) AND (team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)))));
-- +goose StatementEnd

-- +goose StatementBegin
ALTER POLICY topic_relational_scope ON topics
    USING (((current_setting('app.tx_mode'::text, true) = ANY (ARRAY['migration'::text, 'system'::text])) OR ((team_id = (NULLIF(current_setting('app.current_team_id'::text, true), ''::text))::uuid) AND (shared_space_id = dense_mem_team_shared_space(team_id)) AND (space_generation = dense_mem_active_space_generation(team_id, shared_space_id)) AND ((current_setting('app.tx_mode'::text, true) = 'team'::text) OR dense_mem_space_allowed(shared_space_id)))));
-- +goose StatementEnd
