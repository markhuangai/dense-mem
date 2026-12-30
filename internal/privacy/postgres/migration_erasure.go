package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

type privateErasureDestination struct {
	retiring   bool
	ID         uuid.UUID
	Generation int64
	State      domain.MemorySpaceLifecycleState
}

func lockPrivateMemoryLineageTx(ctx context.Context, tx *gorm.DB, team, space uuid.UUID, legacy *uuid.UUID, lockTimeout time.Duration) ([]privateErasureDestination, error) {
	if err := tx.WithContext(ctx).Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))`, team.String()).Error; err != nil {
		return nil, err
	}
	// Bound every later lock wait, including deferred constraint checks at
	// COMMIT. It is set after the team lock so a same-team erasure on another
	// worker still waits its turn without a limit.
	if err := tx.WithContext(ctx).Exec(`SELECT set_config('lock_timeout', ?, true)`, fmt.Sprintf("%dms", lockTimeout.Milliseconds())).Error; err != nil {
		return nil, err
	}
	rows, err := tx.Raw(`SELECT id,generation,lifecycle_state FROM memory_spaces
 WHERE team_id=? AND kind='private' AND id IN (SELECT space_id FROM dense_mem_private_lineage_spaces(?,?))
 ORDER BY id FOR UPDATE`, team, space, legacy).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var destinations []privateErasureDestination
	for rows.Next() {
		var d privateErasureDestination
		if err := rows.Scan(&d.ID, &d.Generation, &d.State); err != nil {
			return nil, err
		}
		destinations = append(destinations, d)
	}
	return destinations, rows.Err()
}

func preparePrivateMemoryPurgeRowsTx(ctx context.Context, tx *gorm.DB, space *domain.MemorySpace, legacy *uuid.UUID, ordered []string, tables map[string]*privateMigrationTable) (pq.StringArray, *uuid.UUID, error) {
	if err := tx.Exec(`CREATE TEMP TABLE private_memory_purge_rows(table_name TEXT NOT NULL,row_key JSONB NOT NULL,space_id UUID NOT NULL,PRIMARY KEY(table_name,row_key)) ON COMMIT DROP`).Error; err != nil {
		return nil, nil, err
	}
	var originOwner *uuid.UUID
	if err := tx.Raw(`SELECT CASE WHEN migration_archive THEN NULL ELSE owner_membership_id END FROM memory_spaces WHERE id=?`, space.ID).Row().Scan(&originOwner); err != nil {
		return nil, nil, err
	}

	deleted, err := deletedTeamTx(tx, space.TeamID)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range ordered {
		table := tables[name]
		key := migrationKeySQL("row", table.Key)
		if space.Kind == domain.MemorySpaceTeamShared {
			if err := collectTeamPurgeRows(tx, space.TeamID, name, key); err != nil {
				return nil, nil, err
			}
			continue
		}
		query := `INSERT INTO private_memory_purge_rows SELECT ?,` + key + `,row.space_id FROM ` + pq.QuoteIdentifier(name) + ` row WHERE row.team_id=? AND row.space_id IS NOT NULL AND (row.space_id=? OR EXISTS(
   SELECT 1 FROM private_memory_migration_records mapping WHERE mapping.team_id=row.team_id AND mapping.source_table=? AND mapping.destination_key=` + key + ` AND mapping.purged_at IS NULL AND mapping.completed AND (mapping.original_membership_ids @> ARRAY[?::uuid] OR mapping.source_space_id=?::uuid))) ON CONFLICT DO NOTHING`
		args := []any{name, space.TeamID, space.ID, name, originOwner, legacy}
		if deleted {
			// After deletion the converter's original array can include unrelated
			// writers. Use only the identities actually retained on this installation.
			query = `INSERT INTO private_memory_purge_rows SELECT ?,` + key + `,row.space_id FROM ` + pq.QuoteIdentifier(name) + ` row
 WHERE row.team_id=? AND row.space_id IS NOT NULL AND (row.space_id=? OR EXISTS(
 SELECT FROM private_memory_migration_records m JOIN retained_team_records r USING(team_id,record_id)
 WHERE m.team_id=row.team_id AND m.source_table=? AND m.destination_key=` + key + `
 AND m.destination_space_id=row.space_id AND m.purged_at IS NULL AND r.disposition<>'support'
 AND ?::uuid=ANY(r.human_memberships))) ON CONFLICT DO NOTHING`
			args = args[:5]
		}
		if err := tx.Exec(query, args...).Error; err != nil {
			return nil, nil, err
		}
	}
	for {
		changed := int64(0)
		for _, name := range ordered {
			child := tables[name]
			for _, fk := range child.ForeignKeys {
				parent := tables[fk.Parent]
				if space.Kind == domain.MemorySpaceTeamShared && detachableColumn(name, fk.Parent) != "" {
					continue
				}
				if parent == nil {
					continue
				}
				join := ""
				for i, column := range fk.Columns {
					if i > 0 {
						join += " AND "
					}
					join += "child." + pq.QuoteIdentifier(column) + "=parent." + pq.QuoteIdentifier(fk.ParentColumns[i])
				}
				result := tx.Exec(`INSERT INTO private_memory_purge_rows SELECT ?,`+migrationKeySQL("child", child.Key)+`,child.space_id FROM `+pq.QuoteIdentifier(name)+` child
     JOIN `+pq.QuoteIdentifier(parent.Name)+` parent ON `+join+` JOIN private_memory_purge_rows target ON target.table_name=? AND target.row_key=`+migrationKeySQL("parent", parent.Key)+`
     JOIN memory_spaces space ON space.team_id=child.team_id AND space.id=child.space_id AND space.kind='private'
     WHERE child.team_id=? ON CONFLICT DO NOTHING`, name, parent.Name, space.TeamID)
				if result.Error != nil {
					return nil, nil, result.Error
				}
				changed += result.RowsAffected
			}
		}
		if deleted || space.Kind == domain.MemorySpaceTeamShared {
			if changed == 0 {
				break
			}
			continue
		}
		// Provider diagnostics can contain exact copies of erased Evidence.
		for _, statement := range []string{
			`INSERT INTO private_memory_purge_rows SELECT 'semantic_assessments',jsonb_build_array(assessment.team_id,assessment.semantic_assessment_id),assessment.space_id
 FROM semantic_assessments assessment JOIN evidence_occurrences occurrence ON occurrence.team_id=assessment.team_id AND occurrence.ingest_id=assessment.attempt_id
 JOIN private_memory_purge_rows target ON target.table_name='evidence_occurrences' AND target.row_key=jsonb_build_array(occurrence.team_id,occurrence.occurrence_id)
 WHERE assessment.space_id IS NOT NULL ON CONFLICT DO NOTHING`,
			`INSERT INTO private_memory_purge_rows SELECT 'remember_attempt_diagnostics',jsonb_build_array(diagnostic.team_id,diagnostic.diagnostic_id),diagnostic.space_id
    FROM remember_attempt_diagnostics diagnostic JOIN semantic_assessments assessment ON assessment.team_id=diagnostic.team_id AND assessment.attempt_id=diagnostic.attempt_id
    JOIN private_memory_purge_rows target ON target.table_name='semantic_assessments' AND target.row_key=jsonb_build_array(assessment.team_id,assessment.semantic_assessment_id) WHERE diagnostic.space_id IS NOT NULL ON CONFLICT DO NOTHING`,
			`INSERT INTO private_memory_purge_rows SELECT 'remember_invocation_diagnostics',jsonb_build_array(diagnostic.team_id,diagnostic.invocation_id),diagnostic.space_id
    FROM remember_invocation_diagnostics diagnostic JOIN semantic_assessments assessment ON assessment.team_id=diagnostic.team_id AND assessment.attempt_id=diagnostic.canonical_attempt_id
    JOIN private_memory_purge_rows target ON target.table_name='semantic_assessments' AND target.row_key=jsonb_build_array(assessment.team_id,assessment.semantic_assessment_id) ON CONFLICT DO NOTHING`,
		} {
			result := tx.Exec(statement)
			if result.Error != nil {
				return nil, nil, result.Error
			}
			changed += result.RowsAffected
		}
		if changed == 0 {
			break
		}
	}
	for _, name := range []string{"recall_outcomes", "recall_rerank_outcomes"} {
		if err := tx.Exec(`INSERT INTO private_memory_purge_rows SELECT ?,jsonb_build_array(child.recall_id),parent.space_id
			FROM `+pq.QuoteIdentifier(name)+` child JOIN recall_feedback_events parent USING(recall_id)
			JOIN private_memory_purge_rows target ON target.table_name='recall_feedback_events' AND target.row_key=jsonb_build_array(parent.recall_id)
			WHERE parent.team_id=? ON CONFLICT DO NOTHING`, name, space.TeamID).Error; err != nil {
			return nil, nil, err
		}
	}
	// Search projections are content-bearing copies even though their source references are polymorphic.
	if err := tx.Exec(`INSERT INTO private_memory_purge_rows SELECT 'search_documents',jsonb_build_array(document.team_id,document.search_document_id),document.space_id FROM search_documents document
  JOIN private_memory_purge_rows target ON target.space_id=document.space_id AND target.table_name=CASE document.source_kind WHEN 'evidence' THEN 'evidence_fragments' ELSE '' END AND target.row_key=jsonb_build_array(document.team_id,document.source_id)
  ON CONFLICT DO NOTHING`).Error; err != nil {
		return nil, nil, err
	}

	var actual pq.StringArray
	if err := tx.Raw(`SELECT COALESCE(array_agg(DISTINCT space_id::text),ARRAY[]::text[]) FROM private_memory_purge_rows`).Row().Scan(&actual); err != nil {
		return nil, nil, err
	}
	if space.Kind == domain.MemorySpaceTeamShared {
		return actual, originOwner, nil
	}
	if err := tx.Exec(`INSERT INTO private_memory_purge_rows SELECT 'session_extraction_checkpoints',jsonb_build_array(checkpoint.team_id,checkpoint.space_id,checkpoint.submission_id,checkpoint.window_index),checkpoint.space_id
  FROM session_extraction_checkpoints checkpoint JOIN session_submissions submission USING(team_id,space_id,submission_id)
  WHERE checkpoint.space_id=ANY(?::uuid[]) AND (submission.result IS NULL OR submission.result->>'processing_state'<>'completed') ON CONFLICT DO NOTHING`, pq.Array(actual)).Error; err != nil {
		return nil, nil, err
	}
	return actual, originOwner, nil
}

func purgePrivateMemoryLineageTx(ctx context.Context, tx *gorm.DB, space *domain.MemorySpace, legacy *uuid.UUID, destinations []privateErasureDestination, ordered []string, tables map[string]*privateMigrationTable, observe privacycontract.ErasureProgressObserver) (map[string]int64, error) {
	actual, originOwner, err := preparePrivateMemoryPurgeRowsTx(ctx, tx, space, legacy, ordered, tables)
	if err != nil {
		return nil, err
	}
	return purgePreparedLineageTx(ctx, tx, space, legacy, destinations, ordered, tables, observe, actual, originOwner)
}

func purgePreparedLineageTx(ctx context.Context, tx *gorm.DB, space *domain.MemorySpace, legacy *uuid.UUID, destinations []privateErasureDestination, ordered []string, tables map[string]*privateMigrationTable, observe privacycontract.ErasureProgressObserver, actual pq.StringArray, originOwner *uuid.UUID) (map[string]int64, error) {
	var err error
	var transferOperation string
	if err := tx.Raw("SELECT COALESCE(current_setting('app.private_erasure_operation_id',true),'')").Row().Scan(&transferOperation); err != nil {
		return nil, err
	}
	if transferOperation != "" {
		id, err := uuid.Parse(transferOperation)
		if err != nil {
			return nil, err
		}
		if err := verifyTransferCanonicalTargetsTx(tx, id); err != nil {
			return nil, err
		}
	}
	counts := map[string]int64{}
	for _, id := range actual {
		locked := false
		for _, destination := range destinations {
			if destination.ID.String() == id {
				locked = true
				break
			}
		}
		if !locked {
			return nil, fmt.Errorf("%w: dependent destination was not locked", ErrPrivateMemoryManifest)
		}
	}
	if space.Kind == domain.MemorySpaceTeamShared {
		if err := purgeLocalTransferCopies(tx, space.TeamID); err != nil {
			return nil, err
		}
		if err := purgeOrganizationTx(tx, space.TeamID); err != nil {
			return nil, err
		}
		if err := detachSurvivorsTx(tx, space.TeamID, ordered, tables); err != nil {
			return nil, err
		}
	}
	if err := privateMemoryRetryTombstonesTx(tx); err != nil {
		return nil, err
	}
	for _, name := range ordered {
		started := time.Now()
		var rows int64
		if space.Kind == domain.MemorySpaceTeamShared {
			if err := tx.Exec("DELETE FROM "+pq.QuoteIdentifier(name)+" WHERE team_id=? AND space_id IS NULL", space.TeamID).Error; err != nil {
				return nil, fmt.Errorf("purge unscoped %s: %w", name, err)
			}
		}
		for _, destination := range destinations {
			if err := tx.Exec(`SELECT set_config('app.private_erasure_space_id',?,true)`, destination.ID.String()).Error; err != nil {
				return nil, err
			}
			result := tx.Exec(`DELETE FROM `+pq.QuoteIdentifier(name)+` row USING private_memory_purge_rows target WHERE target.table_name=? AND target.space_id=? AND target.row_key=`+migrationKeySQL("row", tables[name].Key), name, destination.ID)
			if result.Error != nil {
				return nil, fmt.Errorf("purge private lineage %s: %w", name, result.Error)
			}
			rows += result.RowsAffected
		}
		counts[name] += rows
		reportErasureProgress(observe, privacycontract.ErasureProgress{Step: privacycontract.ErasureStepTablePurged, Phase: "lineage", Table: name, Rows: rows, Elapsed: time.Since(started)})
	}
	for _, name := range ordered {
		var remaining int64
		if err := tx.Raw(`SELECT count(*) FROM `+pq.QuoteIdentifier(name)+` row JOIN private_memory_purge_rows target ON target.table_name=? AND target.row_key=`+migrationKeySQL("row", tables[name].Key), name).Row().Scan(&remaining); err != nil {
			return nil, err
		}
		if remaining != 0 {
			return nil, fmt.Errorf("%w: lineage purge retained %s rows", ErrPrivateMemoryManifest, name)
		}
	}
	for _, name := range []string{"recall_outcomes", "recall_rerank_outcomes"} {
		var remaining int64
		if err := tx.Raw(`SELECT count(*) FROM `+pq.QuoteIdentifier(name)+` row JOIN private_memory_purge_rows target ON target.table_name=? AND target.row_key=jsonb_build_array(row.recall_id)`, name).Row().Scan(&remaining); err != nil {
			return nil, err
		}
		if remaining != 0 {
			return nil, fmt.Errorf("%w: recall outcome cascade retained rows", ErrPrivateMemoryManifest)
		}
	}

	if err := tx.Exec(`UPDATE private_memory_migration_records mapping SET purged_at=now() FROM private_memory_purge_rows target WHERE mapping.source_table=target.table_name AND mapping.destination_key=target.row_key AND mapping.destination_space_id=target.space_id`).Error; err != nil {
		return nil, err
	}
	if space.Kind == domain.MemorySpaceTeamShared {
		err = scrubDeletedTeamAudit(tx, space.TeamID)
	} else {
		counts["audit_log"], err = scrubPrivateMemoryLineageAuditTx(ctx, tx, space, originOwner, legacy, destinations)
		if err == nil && originOwner != nil {
			err = purgeLocalSupportTx(tx, space.TeamID, *originOwner, ordered, tables)
		}
	}
	if err != nil {
		return nil, err
	}
	for _, destination := range destinations {
		if destination.ID == space.ID || destination.State != domain.MemorySpaceActive || destination.retiring {
			continue
		}
		affected := false
		for _, id := range actual {
			if destination.ID.String() == id {
				affected = true
				break
			}
		}
		if !affected {
			continue
		}
		if err := tx.Exec(`UPDATE memory_spaces SET generation=generation+1,updated_at=now() WHERE id=? AND generation=? AND lifecycle_state='active'`, destination.ID, destination.Generation).Error; err != nil {
			return nil, err
		}
		if err := tx.Exec(`SELECT set_config('app.private_erasure_rebase_space_id',?,true)`, destination.ID.String()).Error; err != nil {
			return nil, err
		}
		for _, name := range ordered {
			if err := tx.Exec(`UPDATE `+pq.QuoteIdentifier(name)+` SET space_generation=space_generation+1 WHERE space_id=? AND space_generation=?`, destination.ID, destination.Generation).Error; err != nil {
				return nil, err
			}
		}
		if err := tx.Exec(`UPDATE private_memory_migration_records SET destination_generation=destination_generation+1 WHERE destination_space_id=? AND destination_generation=? AND purged_at IS NULL`, destination.ID, destination.Generation).Error; err != nil {
			return nil, err
		}
	}
	if err := tx.Exec(`SELECT set_config('app.private_erasure_rebase_space_id','',true),set_config('app.private_erasure_space_id',?,true)`, space.ID.String()).Error; err != nil {
		return nil, err
	}
	return counts, nil
}

func scrubPrivateMemoryLineageAuditTx(ctx context.Context, tx *gorm.DB, space *domain.MemorySpace, owner, legacy *uuid.UUID, destinations []privateErasureDestination) (int64, error) {
	var count int64
	for _, destination := range destinations {
		if err := tx.Exec(`SELECT set_config('app.private_erasure_space_id',?,true)`, destination.ID.String()).Error; err != nil {
			return 0, err
		}
		predicate := `audit.team_id=? AND audit.memory_space_id=? AND (audit.memory_space_id=? OR EXISTS(
 SELECT 1 FROM private_memory_migration_records mapping WHERE mapping.team_id=audit.team_id AND mapping.source_table='audit_log'
 AND mapping.destination_key=jsonb_build_array(audit.id) AND mapping.destination_space_id=audit.memory_space_id AND mapping.completed AND mapping.purged_at IS NULL
 AND (mapping.original_membership_ids @> ARRAY[?::uuid] OR mapping.source_space_id=?::uuid)))`
		args := []any{space.TeamID, destination.ID, space.ID, owner, legacy}
		deleted, err := deletedTeamTx(tx, space.TeamID)
		if err != nil {
			return 0, err
		}
		if deleted {
			predicate = `audit.team_id=? AND audit.memory_space_id=? AND (audit.memory_space_id=? OR EXISTS(
 SELECT FROM private_memory_migration_records m JOIN retained_team_records r USING(team_id,record_id)
 WHERE m.team_id=audit.team_id AND m.source_table='audit_log' AND m.destination_key=jsonb_build_array(audit.id)
 AND m.destination_space_id=audit.memory_space_id AND m.purged_at IS NULL AND ?::uuid=ANY(r.human_memberships)))`
			args = args[:4]
		}
		result := tx.WithContext(ctx).Exec(`UPDATE audit_log audit SET before_payload=NULL,after_payload=NULL,metadata=?::jsonb WHERE `+predicate+`
 AND (before_payload IS NOT NULL OR after_payload IS NOT NULL OR metadata IS DISTINCT FROM ?::jsonb)`, append(append([]any{privateMemoryAuditMetadataJSON}, args...), privateMemoryAuditMetadataJSON)...)
		if result.Error != nil {
			return 0, fmt.Errorf("scrub private audit lineage: %w", result.Error)
		}
		count += result.RowsAffected
		if err := tx.Exec(`UPDATE private_memory_migration_records mapping SET purged_at=now() WHERE mapping.source_table='audit_log' AND mapping.purged_at IS NULL
 AND EXISTS(SELECT 1 FROM audit_log audit WHERE `+predicate+` AND mapping.destination_key=jsonb_build_array(audit.id) AND mapping.destination_space_id=audit.memory_space_id)`, args...).Error; err != nil {
			return 0, err
		}
	}
	return count, nil
}

func privateMemoryRetryTombstonesTx(tx *gorm.DB) error {
	for _, entry := range []struct{ Table, Kind, ID string }{{"knowledge_ingests", "remember", "ingest_id"}, {"remember_attempts", "remember", "attempt_id"}, {"session_submissions", "session", "submission_id"}} {
		key := `jsonb_build_array(row.team_id,row.` + entry.ID + `)`
		if entry.Kind == "session" {
			key = `jsonb_build_array(row.team_id,row.space_id,row.submission_id)`
		}
		if err := tx.Exec(`INSERT INTO private_memory_erased_operations(team_id,owner_profile_id,operation_kind,key_hash)
   SELECT row.team_id,row.owner_profile_id,?,encode(sha256(convert_to(row.idempotency_key,'UTF8')),'hex') FROM `+pq.QuoteIdentifier(entry.Table)+` row
   JOIN private_memory_purge_rows target ON target.table_name=? AND target.row_key=`+key+` WHERE row.idempotency_key<>'' ON CONFLICT DO NOTHING`, entry.Kind, entry.Table).Error; err != nil {
			return err
		}
	}
	return nil
}

func reportErasureProgress(observe privacycontract.ErasureProgressObserver, progress privacycontract.ErasureProgress) {
	if observe != nil {
		observe(progress)
	}
}
