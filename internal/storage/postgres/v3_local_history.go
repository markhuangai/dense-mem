package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"gorm.io/gorm"
)

const localHistoryStep = 7

// The old journal prefixes still refer to the activation table. Only the
// historical readers need to distinguish those rows from local v2 conversions.
func originSQL(query string, local bool) string {
	if local {
		return query
	}
	return strings.ReplaceAll(query, "historical_team_origins",
		"(SELECT team_id FROM team_transfer_fences WHERE direction='destination' AND state='active')")
}

// These guards predate the final offline step. A reservation can block an
// unrelated OAuth update, even if the destination never published any rows.
// Leave released sources and activated destinations intact for the immutable
// intervening migrations. A pause and the corresponding archive must end in
// the same transaction, including when the upgrade is interrupted.
func clearLegacyReservations(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
 DELETE FROM team_transfer_comparisons;
 DELETE FROM team_transfer_privacy_hold_spaces;
 UPDATE team_transfer_jobs SET body=body #- '{review,destination_name}'
 WHERE direction='destination' AND phase NOT IN ('completed','aborted')
 AND body#>'{review,destination_name}' IS NOT NULL;
 DO $$
 DECLARE paused uuid; previous_team text := current_setting('app.current_team_id', true);
 BEGIN
   FOR paused IN UPDATE team_transfer_fences SET state='aborted'
     WHERE direction='source' AND state='paused' RETURNING team_id
   LOOP
     PERFORM set_config('app.current_team_id',paused::text,true);
     UPDATE teams SET status='active' WHERE id=paused AND deleted_at IS NULL AND status='archived';
   END LOOP;
   PERFORM set_config('app.current_team_id',coalesce(previous_team,''),true);
 END $$;`)
	return err
}

// Direct archive work is invalid. Stop it before the deletion migration's
// UPDATE encounters a released source guard. Never claim erasure of content.
func fenceArchiveClaims(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DO $$
 DECLARE target record; previous_job text := current_setting('app.transfer_job_id',true);
 BEGIN
   FOR target IN SELECT o.id, f.job_id FROM private_memory_erasure_operations o
     JOIN memory_spaces s ON s.id=o.space_id AND s.team_id=o.team_id
     JOIN team_transfer_fences f ON f.team_id=o.team_id AND f.state='released'
     WHERE s.migration_archive AND o.status IN ('queued','processing')
   LOOP
     PERFORM set_config('app.transfer_job_id',target.job_id::text,true);
     UPDATE private_memory_erasure_operations SET status='failed',last_error_code='archive_target',
       worker_id='',lease_until=NULL,next_attempt_at=NULL,fence=fence+1,updated_at=now(),completed_at=now()
     WHERE id=target.id;
   END LOOP;
   PERFORM set_config('app.transfer_job_id',coalesce(previous_job,''),true);
 END $$;`)
	return err
}

// An API key may be changed or retired while its already-purged space is
// still sealed. Only local lifecycle events for the owning credential can
// have appeared since the purge. Never excuse an inherited audit mapping.
const pendingCredentialAudit = `a.entity_type='api_key' AND a.operation IN ('UPDATE','ROTATE_KEY','REVOKE','DELETE')
 AND NOT EXISTS (SELECT FROM private_memory_migration_records m
   WHERE m.team_id=a.team_id AND m.source_table='audit_log' AND m.destination_key=jsonb_build_array(a.id))
 AND EXISTS (SELECT FROM credentials c JOIN team_memberships m
   ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
   JOIN actor_identities actor ON actor.id=m.actor_identity_id AND actor.kind='api_client'
   WHERE c.team_id=o.team_id AND c.kind='api_key' AND m.id=s.owner_membership_id AND a.entity_id=c.id::text
     AND (a.operation<>'DELETE' OR (o.retire_space AND o.target_credential_id=c.id AND c.status='disabled'))
     AND (a.operation<>'REVOKE' OR c.status IN ('revoked','disabled')))`

const auditHasPayload = `(a.before_payload IS NOT NULL OR a.after_payload IS NOT NULL
 OR a.metadata IS DISTINCT FROM '{"private_content_erased":true}'::jsonb)`

// The old worker committed its result and the queue marker with the purge.
// Recompute its exact proof before the migration can finalize the space. No
// remote signature or acknowledgement is needed for this local decision.
func verifyPendingPurges(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT (
  o.status='queued' AND s.lifecycle_state='sealed' AND s.generation=o.target_generation+1
  AND o.manifest_position>0 AND j.team_id=o.team_id AND p.kind='erasure' AND p.space_id=s.id
  AND p.owner_membership_id IS NOT DISTINCT FROM s.owner_membership_id
  AND p.body->'local_purged'='true'::jsonb
  AND p.body#>'{local_inventory,generation}'=to_jsonb(o.target_generation)
  AND p.body#>'{local_inventory,canonical_rows}'=p.body#>'{local_result,canonical_rows}'
  AND (NOT o.retire_space OR EXISTS (
    SELECT FROM credentials c JOIN team_memberships m
      ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
    WHERE c.id=o.target_credential_id AND c.team_id=o.team_id AND c.kind='api_key'
      AND c.status='disabled' AND m.id=s.owner_membership_id))
  AND NOT EXISTS (SELECT FROM audit_log a WHERE a.team_id=o.team_id AND a.memory_space_id=o.space_id
    AND `+auditHasPayload+` AND NOT (`+pendingCredentialAudit+`))
 ) IS TRUE,coalesce(p.id::text,''),coalesce(p.job_id::text,''),
  coalesce((p.body#>>'{local_result,canonical_rows}')::bigint,-1),
  coalesce((p.body#>>'{local_result,fragments}')::bigint,-1),
  coalesce((p.body#>>'{local_result,rebuild_documents}')::bigint,-1),
  coalesce(p.body#>>'{local_result,verification}','')
 FROM private_memory_erasure_operations o
 LEFT JOIN memory_spaces s ON s.id=o.space_id AND s.team_id=o.team_id
 LEFT JOIN team_transfer_privacy_operations p ON p.local_operation_id=o.id
 LEFT JOIN team_transfer_jobs j ON j.id=p.job_id
 WHERE o.status IN ('queued','processing') AND o.last_error_code='transfer_peer_pending'
   AND s.migration_archive IS NOT TRUE`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending bool
	for rows.Next() {
		var valid bool
		var intent, job, verification string
		var canonical, fragments, documents int64
		if err := rows.Scan(&valid, &intent, &job, &canonical, &fragments, &documents, &verification); err != nil {
			return err
		}
		if !valid || canonical < 0 || fragments < 0 || documents < 0 || verification != privacy.Hash("dense-mem.transfer-copy-purged.v1", intent, job, fmt.Sprint(canonical, fragments, documents)) {
			return refused("v3_local_history", "invalid local purge result")
		}
		pending = true
	}
	if err := rows.Err(); err != nil || !pending {
		return err
	}

	// The admitted space tables differ before and after Recall retirement.
	// Use only the verified catalog and quote every relation in PostgreSQL.
	var spaces string
	if err := tx.QueryRowContext(ctx, `SELECT string_agg(format('SELECT space_id FROM public.%I',c.relname),' UNION ALL ')
 FROM pg_class c JOIN pg_attribute a ON a.attrelid=c.oid
 WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')
 AND a.attname='space_id' AND NOT a.attisdropped AND NOT starts_with(c.relname,'team_transfer_')
 AND c.relname NOT IN ('private_memory_erasure_operations','private_memory_legal_holds','retired_memory_spaces')`).Scan(&spaces); err != nil {
		return err
	}
	var remaining bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT FROM private_memory_erasure_operations o JOIN memory_spaces s ON s.id=o.space_id AND s.team_id=o.team_id
 WHERE o.status='queued' AND o.last_error_code='transfer_peer_pending' AND NOT s.migration_archive
 AND o.space_id IN (`+spaces+`))`).Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return refused("v3_local_history", "local purge has remaining content")
	}
	return nil
}

// Fenced admission verified every pending local result. Apply the same
// event predicate with the existing per-space erasure policy and trigger.
func scrubPendingCredentialAudits(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DO $$
 DECLARE event record; previous_space text:=current_setting('app.private_erasure_space_id',true);
 BEGIN
  FOR event IN SELECT a.id,a.memory_space_id FROM private_memory_erasure_operations o
    JOIN memory_spaces s ON s.id=o.space_id AND s.team_id=o.team_id AND NOT s.migration_archive
    JOIN audit_log a ON a.memory_space_id=s.id AND a.team_id=s.team_id
    WHERE o.status='queued' AND o.last_error_code='transfer_peer_pending'
      AND `+auditHasPayload+` AND `+pendingCredentialAudit+`
  LOOP
    PERFORM set_config('app.private_erasure_space_id',event.memory_space_id::text,true);
    UPDATE audit_log SET before_payload=NULL,after_payload=NULL,metadata='{"private_content_erased":true}'
      WHERE id=event.id AND memory_space_id=event.memory_space_id;
    IF NOT FOUND THEN RAISE EXCEPTION 'credential audit scrub failed'; END IF;
  END LOOP;
  PERFORM set_config('app.private_erasure_space_id',coalesce(previous_space,''),true);
 END $$`)
	return err
}

// Bind the immutable portion of inherited history independently from this
// host's original integrity receipt. A missing origin must be detectable even
// when that team had no private mappings. Stream one fixed-size hash per row.
func localHistoryDigest(ctx context.Context, tx gorm.ConnPool) (inventoryDigest, error) {
	return digestRows(ctx, tx, `SELECT fingerprint FROM (
 SELECT 1 AS section,team_id,team_id AS id,
   sha256(convert_to(jsonb_build_array(team_id,mapping_count)::text,'UTF8')) AS fingerprint
 FROM historical_team_origins
 UNION ALL
 SELECT 2,m.team_id,m.record_id,`+mappingFingerprint+`
 FROM private_memory_migration_records m JOIN historical_team_origins h USING (team_id)
 UNION ALL
 SELECT 3,team_id,source_event_id,
   sha256(convert_to(jsonb_build_array(team_id,source_event_id,occurred_at AT TIME ZONE 'UTC',
   operation,entity_type,entity_id,actor_reference,memory_space_id,entity_reference_omitted)::text,'UTF8'))
 FROM historical_audit_events
 ) inventory ORDER BY section,team_id,id`)
}

func publishLocalHistory(ctx context.Context, tx *sql.Tx) error {
	proof, err := localHistoryDigest(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE POLICY history_publish ON v2_compatibility_markers FOR INSERT
 WITH CHECK (current_setting('app.tx_mode',true)='system' AND marker_kind='v3_local_history'
 AND version='dense-mem.v3.local-history.v1' AND status='compatible')`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO v2_compatibility_markers(marker_kind,version,status,metadata,gate_report_hash)
 VALUES ('v3_local_history','dense-mem.v3.local-history.v1','compatible',jsonb_build_object('rows',$1::bigint),$2)`, proof.Count, proof.Digest); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DROP POLICY history_publish ON v2_compatibility_markers")
	return err
}

func verifyLocalHistory(ctx context.Context, tx gorm.ConnPool) error {
	proof, err := localHistoryDigest(ctx, tx)
	if err != nil {
		return err
	}
	var valid bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM v2_compatibility_markers
 WHERE marker_kind='v3_local_history' AND version='dense-mem.v3.local-history.v1' AND status='compatible'
 AND metadata=jsonb_build_object('rows',$1::bigint) AND gate_report_hash=$2)
 AND NOT EXISTS (SELECT FROM historical_team_origins h WHERE
   h.mapping_count<>(SELECT count(*) FROM private_memory_migration_records m WHERE m.team_id=h.team_id)
   OR (NOT EXISTS(SELECT FROM teams t WHERE t.id=h.team_id)
    AND NOT EXISTS(SELECT FROM team_deletions d WHERE d.team_id=h.team_id)))`, proof.Count, proof.Digest).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return refused("v3_local_history", "missing or inconsistent historical ownership or audit proof")
	}
	return nil
}
