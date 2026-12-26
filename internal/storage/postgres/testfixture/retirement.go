//go:build integration

package testfixture

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
)

// SeedRetirement inserts synthetic operator approvals in a disposable
// fixture transaction. It never grants the runtime role write access.
func SeedRetirement(ctx context.Context, tx *sql.Tx) error {
	runID, teamID := uuid.NewString(), uuid.NewString()
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_runs (
				run_id, migration_contract_version, corpus_version, source_kind, state,
				preflight_approved, backup_reference, preflight_checks
			) VALUES (
				$1::uuid, 'retirement-test', 'retirement-test', 'neo4j', 'cut_over',
				true, 'backup://retirement-fixture',
				'{
				  "detached_release_deployed": true,
				  "current_main_rehearsal": true,
				  "backup_restore_rehearsal": true,
				  "coordinated_stop": true,
				  "catalog_preflight": true,
				  "row_counts": {
				    "v2_migration_runs": 1,
				    "v2_migration_corpus_items": 1,
				    "v2_migration_source_maps": 1,
				    "v2_migration_checkpoints": 1,
				    "v2_migration_errors": 1,
				    "v2_migration_exclusions": 1,
				    "v2_migration_gate_results": 5,
				    "v2_migration_operator_actions": 1
				  }
				}'::jsonb
			)
		`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_corpus_items (
				run_id, team_id, source_kind, source_id, item_kind, outcome
			) VALUES ($1::uuid, $2::uuid, 'neo4j', 'retirement-source', 'evidence', 'accepted')
		`, runID, teamID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_source_maps (
				run_id, source_kind, source_id, target_type, target_id
			) VALUES ($1::uuid, 'neo4j', 'retirement-source', 'evidence', 'retirement-target')
		`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_checkpoints (run_id, checkpoint_key)
			VALUES ($1::uuid, 'retirement-checkpoint')
		`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_errors (run_id, phase, error_code, message)
			VALUES ($1::uuid, 'retirement', 'fixture', 'fixture error')
		`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_exclusions (run_id, source_id, reason)
			VALUES ($1::uuid, 'retirement-source', 'fixture exclusion')
		`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_gate_results (
				run_id, gate_name, outcome, evidence_ref, evidence_hash, message
			)
			SELECT $1::uuid, gate_name, 'pass', evidence_ref, evidence_hash, 'fixture gate passed'
			  FROM (VALUES
				  ('detached_release_deployed', 'fixture://detached-release', 'sha256:retirement-detached'),
				  ('current_main_rehearsal', 'fixture://current-main', 'sha256:retirement-current-main'),
				  ('backup_restore_rehearsal', 'fixture://backup-restore', 'sha256:retirement-backup-restore'),
				  ('coordinated_stop', 'fixture://coordinated-stop', 'sha256:retirement-stop'),
				  ('catalog_preflight', 'fixture://catalog', 'sha256:retirement-catalog')
				) AS gate_fixture(gate_name, evidence_ref, evidence_hash)
		`, runID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
			INSERT INTO v2_migration_operator_actions (run_id, action, actor, reason, metadata)
			VALUES (
				$1::uuid, 'retire_migration_control', 'integration-test',
				'verified retirement preflight fixture',
				'{
				  "approved_commit": "fixture",
				  "detached_release_receipt": "fixture://detached-release",
				  "current_main_rehearsal": "fixture://current-main",
				  "backup_restore_rehearsal": "fixture://backup-restore",
				  "coordinated_stop": "fixture://coordinated-stop",
				  "node_fence": "fixture://coordinated-stop",
				  "catalog_preflight": "fixture://catalog"
				}'::jsonb
			)
		`, runID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
			INSERT INTO v2_compatibility_markers (
				marker_kind, version, status, run_id, corpus_hash, gate_report_hash, metadata
			) VALUES (
				'v2_retirement_fixture', 'v1', 'compatible', $1::uuid,
				'retirement-corpus', 'retirement-gates', '{"fixture":true}'::jsonb
			)
		`, runID)
	return err
}
