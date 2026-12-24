package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

var maintenanceSourceKinds = []topic.SourceKind{topic.EvidenceSource}

func (s *Store) DiscoverMaintenance(ctx context.Context, turn topic.MaintenanceTurn, limit int) (result topic.MaintenanceDiscoveryResult, err error) {
	started := time.Now()
	defer func() { result.Duration = time.Since(started) }()
	if limit < 1 || limit > topic.MaintenancePageSize {
		return result, topic.ErrInvalid
	}
	ctx, err = assignmentReadScope(ctx, turn.SpaceID, turn.Generation)
	if err != nil {
		return result, err
	}
	stats := newMaintenanceDiscoveryStats()
	ctx = context.WithValue(ctx, maintenanceDiscoveryStatsKey{}, stats)
	err = s.withScope(ctx, turn.TeamID, false, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		var kind int
		var cursor string
		var due bool
		if err := tx.Raw(`SELECT discovery_kind,discovery_cursor,next_discovery_at<=clock_timestamp() FROM topic_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid FOR UPDATE`, fence.TeamID, fence.SpaceID, fence.Generation, turn.LeaseToken).Row().Scan(&kind, &cursor, &due); err != nil {
			return err
		}
		if due && kind >= len(maintenanceSourceKinds) {
			kind, cursor = 0, ""
		}
		if kind < len(maintenanceSourceKinds) {
			handles, err := maintenanceSourcePage(tx, fence, maintenanceSourceKinds[kind], cursor, limit+1)
			if err != nil {
				return err
			}
			more := len(handles) > limit
			if more {
				handles = handles[:limit]
			}
			known, err := knownMaintenanceSources(tx, fence, handles)
			if err != nil {
				return err
			}
			for _, handle := range handles {
				if err := refreshDiscoveredSource(tx, fence, handle, known[handle.ID]); err != nil {
					return err
				}
				stats.counts.InitialSources++
				cursor = handle.ID
			}
			if !more {
				kind++
				cursor = ""
			}
			if err := tx.Exec(`UPDATE topic_maintenance_teams SET discovery_kind=?,discovery_cursor=?,
				next_discovery_at=CASE WHEN ?<1 THEN next_discovery_at ELSE
				clock_timestamp()+COALESCE((SELECT (policy->>'cadence_hours')::int FROM topic_maintenance_windows AS win
				JOIN topic_maintenance_runs AS run ON run.window_id=win.window_id WHERE run.run_id=?::uuid),12)*interval '1 hour' END
				WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid`, kind, cursor, kind, turn.RunID, fence.TeamID, fence.SpaceID, fence.Generation, turn.LeaseToken).Error; err != nil {
				return err
			}
		}
		stats.markerExpansion = true
		return expandMaintenanceMarkers(tx, fence, limit)
	})
	result.Attempted = stats.counts
	if err == nil {
		result.Committed, result.Counts = true, stats.counts
	}
	return result, err
}

func maintenanceSourcePage(tx *gorm.DB, fence scope, kind topic.SourceKind, cursor string, limit int) ([]topic.SourceHandle, error) {
	if kind != topic.EvidenceSource {
		return nil, topic.ErrInvalid
	}
	query := maintenanceEvidencePageSQL
	rows, err := tx.Raw(query, fence.TeamID, fence.SpaceID, fence.Generation, cursor, limit).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []topic.SourceHandle{}
	for rows.Next() {
		handle := topic.SourceHandle{Kind: kind}
		if err := rows.Scan(&handle.ID, &handle.Version); err != nil {
			return nil, err
		}
		result = append(result, handle)
	}
	return result, rows.Err()
}

// RestoreTransferredSeeds records only successful seed fingerprints, never
// neighbor completion or host scheduling. Empty source fingerprints force
// ordinary paged discovery to verify the live mapped Evidence before reuse.
func RestoreTransferredSeeds(tx *gorm.DB, team string) error {
	return tx.Exec(`INSERT INTO topic_maintenance_sources(team_id,shared_space_id,space_generation,source_kind,source_id,source_version,equivalence_status,equivalence_fingerprint)
 SELECT DISTINCT ON (o.shared_space_id,o.space_generation,d.item->>'id')
 o.team_id,o.shared_space_id,o.space_generation,'evidence',d.item->>'id',1,'uninitialized',d.item->>'fingerprint'
 FROM evidence_equivalence_outcomes o
 CROSS JOIN LATERAL jsonb_array_elements(o.body->'sources') d(item)
 WHERE o.team_id=?::uuid AND o.body->'result'->>'current'='true'
 AND COALESCE(o.body->'result'->>'failure_code','')=''
 AND o.operation_key ~ '^equivalence:[0-9a-f-]{36}:[0-9a-f-]{36}$'
 AND split_part(o.operation_key,':',3)=d.item->>'id'
 AND d.item->>'kind'='evidence' AND d.item->>'version'='1' AND d.item->>'fingerprint'<>''
 ORDER BY o.shared_space_id,o.space_generation,d.item->>'id',o.created_at DESC,o.operation_key
 ON CONFLICT DO NOTHING`, team).Error
}

func knownMaintenanceSources(tx *gorm.DB, fence scope, handles []topic.SourceHandle) (map[string]int64, error) {
	known := make(map[string]int64, len(handles))
	if len(handles) == 0 {
		return known, nil
	}
	ids := make([]string, 0, len(handles))
	for _, handle := range handles {
		ids = append(ids, handle.ID)
	}
	// A merge can move a membership after the losing Topic's last marker.
	// A stale failed-run identity belongs to ordinary discovery again.
	if err := tx.Exec(`UPDATE topic_maintenance_sources SET status='pending',reason='',pending_at=clock_timestamp(),
        force_reassessment=force_reassessment OR `+assignmentSupportChanged+`,revision=revision+1,updated_at=clock_timestamp()
        WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence'
        AND source_id=ANY(?::text[]) AND eligible AND status='failed' AND NOT `+failedAssignmentCurrent,
		fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec(`UPDATE topic_maintenance_sources AS src SET last_assignment_input_hash='',status='pending',reason='',
		pending_at=CASE WHEN status='pending' THEN pending_at ELSE clock_timestamp() END,
		revision=revision+1,updated_at=clock_timestamp()
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence'
		  AND source_id=ANY(?::text[]) AND eligible
          AND (status='organized' OR (status='pending' AND last_assignment_input_hash IS NULL))
          AND (status='pending' OR force_reassessment OR EXISTS (
 SELECT 1 FROM (SELECT o.topic_ids FROM topic_assignment_outcomes o
 WHERE (o.team_id,o.shared_space_id,o.space_generation,o.evidence_id)=(src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid)
 ORDER BY o.created_at DESC,o.outcome_id LIMIT 1) accepted
 WHERE (src.last_assignment_input_hash IS NULL OR EXISTS (
   SELECT FROM unnest(accepted.topic_ids) expected(id)
   WHERE NOT EXISTS (SELECT FROM topic_memberships m
    WHERE (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id,m.topic_id)=
      (src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid,expected.id) AND NOT m.retired)
   AND NOT EXISTS (SELECT FROM topics t WHERE (t.team_id,t.shared_space_id,t.space_generation,t.topic_id)=
      (src.team_id,src.shared_space_id,src.space_generation,expected.id) AND t.retired))
   OR EXISTS (SELECT FROM topic_record_heads h WHERE
      (h.team_id,h.shared_space_id,h.space_generation,h.evidence_id)=(src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid)
      AND h.kind='assignment' AND NOT h.retired AND NOT EXISTS (SELECT FROM topic_memberships m
        WHERE (m.team_id,m.shared_space_id,m.space_generation,m.record_id)=(h.team_id,h.shared_space_id,h.space_generation,h.record_id) AND NOT m.retired)))
 AND ARRAY(SELECT unnest(accepted.topic_ids) ORDER BY 1)<>ARRAY(
 SELECT m.topic_id FROM topic_memberships m WHERE (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=
 (src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid) AND NOT m.retired ORDER BY m.topic_id))
 OR NOT EXISTS (
           SELECT 1 FROM topic_memberships m WHERE (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=
           (src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid) AND NOT m.retired)
           OR EXISTS (SELECT 1 FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
           WHERE (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=
           (src.team_id,src.shared_space_id,src.space_generation,src.source_id::uuid) AND NOT m.retired AND
           (m.source_fingerprint<>src.fingerprint OR t.retired OR m.topic_version<t.material_definition_version)))`,
		fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Error; err != nil {
		return nil, err
	}
	rows, err := tx.Raw(`SELECT source_id,source_version FROM topic_maintenance_sources
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence' AND fingerprint<>'' AND source_id=ANY(?::text[])`,
		fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var version int64
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		known[id] = version
	}
	return known, rows.Err()
}

func refreshDiscoveredSource(tx *gorm.DB, fence scope, handle topic.SourceHandle, version int64) error {
	if version == handle.Version {
		return nil
	}
	return refreshMaintenanceSource(tx, fence, handle, false)
}

const assignmentSupport = `topic_assignment_support(topic_maintenance_sources.team_id,topic_maintenance_sources.shared_space_id,topic_maintenance_sources.space_generation,topic_maintenance_sources.source_id::uuid)`

// Legacy rows have only the support recorded on the linked definitions.
// Keep the need for a fresh assessment even when a failed attempt snapshots
// the latest support for change detection.
const assignmentSupportChanged = `COALESCE(topic_maintenance_sources.assignment_support,
 topic_assignment_support(topic_maintenance_sources.team_id,topic_maintenance_sources.shared_space_id,topic_maintenance_sources.space_generation,topic_maintenance_sources.source_id::uuid,false))<>` + assignmentSupport

// A marker is a hint. Compare the linked inputs before reopening a failure.
const assignmentDependencies = `(SELECT COALESCE(jsonb_object_agg(m.topic_id::text,jsonb_build_array(t.material_definition_version,t.retired,m.source_fingerprint,m.topic_version)),'{}'::jsonb)
 FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE NOT m.retired AND (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=
 (topic_maintenance_sources.team_id,topic_maintenance_sources.shared_space_id,topic_maintenance_sources.space_generation,topic_maintenance_sources.source_id::uuid))`

// A delayed failure belongs only to the linked definitions and support
// visible at claim time. Later edits may still be waiting for discovery.
const assignmentInputs = `jsonb_build_array(` + assignmentDependencies + `,` + assignmentSupport + `)`

// Discovery can still be paging through a definition marker. A changed
// member belongs to ordinary repair, even while its queue row says failed.
const failedAssignmentCurrent = `(topic_maintenance_sources.failure_dependencies IS NULL OR
 jsonb_build_array(topic_maintenance_sources.failure_dependencies,topic_maintenance_sources.assignment_support)=` + assignmentInputs + `)`

var currentSourceFailure = strings.ReplaceAll(failedAssignmentCurrent, "topic_maintenance_sources.", "source.")

func refreshMaintenanceSource(tx *gorm.DB, fence scope, handle topic.SourceHandle, force bool) error {
	return refreshSourceSnapshot(tx, fence, handle, force, false)
}

// A delayed definition marker is only a hint. Unlike explicit revalidation,
// it cannot supersede a live assignment that already saw the same inputs.
func refreshSourceSnapshot(tx *gorm.DB, fence scope, handle topic.SourceHandle, force, definitionMarker bool) error {
	snapshot, err := readSource(tx, fence, handle)
	if err != nil && !errors.Is(err, topic.ErrSourceStale) {
		return err
	}
	if errors.Is(err, topic.ErrSourceStale) {
		latest, latestErr := latestMaintenanceHandle(tx, fence, handle)
		if latestErr != nil {
			return latestErr
		}
		if latest != handle {
			handle = latest
			snapshot, err = readSource(tx, fence, handle)
			if err != nil && !errors.Is(err, topic.ErrSourceStale) {
				return err
			}
		}
	}
	fingerprint, err := topic.SourceFingerprint(snapshot)
	if err != nil {
		return err
	}
	status, reason := "pending", ""
	if !snapshot.Eligible {
		status, reason = "unavailable", "source_unavailable"
	}
	equivalenceStatus := "pending"
	if !snapshot.Eligible {
		equivalenceStatus = "unavailable"
	}
	text := []rune(topic.SourceDisplayText(snapshot))
	_, vocabularyWords := topic.VocabularyQuery([]topic.SourceSnapshot{snapshot})
	if len(text) > 8192 {
		text = text[:8192]
	}
	// A first fingerprint establishes a baseline, not a change to a historical
	// failure. Only an uninitialized import may carry a completed seed hint.
	// A pending revision may already be inside a live provider call with an older Topic shortlist.
	write := tx.Exec(`INSERT INTO topic_maintenance_sources(team_id,shared_space_id,space_generation,source_kind,source_id,source_version,fingerprint,meaning_key,search_tsv,vocabulary_words,eligible,status,reason,equivalence_status,equivalence_fingerprint)
	 VALUES(?::uuid,?::uuid,?,?,?,?,?,?,to_tsvector('simple',?),?::text[],?,?,?,?,?)
	 ON CONFLICT(team_id,shared_space_id,space_generation,source_kind,source_id) DO UPDATE SET
	 source_version=EXCLUDED.source_version,fingerprint=EXCLUDED.fingerprint,meaning_key=EXCLUDED.meaning_key,search_tsv=EXCLUDED.search_tsv,vocabulary_words=EXCLUDED.vocabulary_words,eligible=EXCLUDED.eligible,
     equivalence_status=CASE WHEN topic_maintenance_sources.fingerprint='' AND EXCLUDED.eligible AND topic_maintenance_sources.equivalence_status='failed' THEN 'failed'
      WHEN topic_maintenance_sources.fingerprint='' AND EXCLUDED.eligible AND NOT topic_maintenance_sources.eligible AND topic_maintenance_sources.equivalence_status='uninitialized'
      AND topic_maintenance_sources.equivalence_fingerprint=EXCLUDED.fingerprint THEN 'completed'
      WHEN topic_maintenance_sources.fingerprint<>EXCLUDED.fingerprint THEN EXCLUDED.equivalence_status ELSE topic_maintenance_sources.equivalence_status END,
	 equivalence_fingerprint=CASE WHEN topic_maintenance_sources.fingerprint<>EXCLUDED.fingerprint THEN EXCLUDED.equivalence_fingerprint ELSE topic_maintenance_sources.equivalence_fingerprint END,
	 equivalence_last_run_id=CASE WHEN topic_maintenance_sources.fingerprint='' AND EXCLUDED.eligible AND topic_maintenance_sources.equivalence_status='failed' THEN topic_maintenance_sources.equivalence_last_run_id
      WHEN topic_maintenance_sources.fingerprint<>EXCLUDED.fingerprint THEN NULL ELSE topic_maintenance_sources.equivalence_last_run_id END,
	 force_reassessment=topic_maintenance_sources.force_reassessment OR `+assignmentSupportChanged+`,
 revision=topic_maintenance_sources.revision+1,
     status=CASE WHEN topic_maintenance_sources.fingerprint='' AND EXCLUDED.eligible AND topic_maintenance_sources.status='failed' THEN 'failed' ELSE EXCLUDED.status END,
     reason=CASE WHEN topic_maintenance_sources.fingerprint='' AND EXCLUDED.eligible AND topic_maintenance_sources.status='failed' THEN topic_maintenance_sources.reason ELSE EXCLUDED.reason END,
	 pending_at=CASE WHEN topic_maintenance_sources.status='pending' THEN topic_maintenance_sources.pending_at ELSE clock_timestamp() END,
	 updated_at=clock_timestamp() WHERE topic_maintenance_sources.fingerprint<>EXCLUDED.fingerprint OR (? AND
     (topic_maintenance_sources.status<>'failed' OR topic_maintenance_sources.failure_dependencies<>`+assignmentDependencies+` OR topic_maintenance_sources.assignment_support<>`+assignmentSupport+`) AND (
	 topic_maintenance_sources.status<>'pending' OR EXISTS (
	   SELECT 1 FROM topic_maintenance_batches AS batch
	   WHERE (batch.team_id,batch.shared_space_id,batch.space_generation)=(EXCLUDED.team_id,EXCLUDED.shared_space_id,EXCLUDED.space_generation)
	     AND batch.status='running' AND batch.lease_until>clock_timestamp()
	     AND batch.revisions->>(EXCLUDED.source_kind || ':' || EXCLUDED.source_id)=topic_maintenance_sources.revision::text
         AND (NOT ? OR (batch.batch_kind='assignment' AND batch.assignment_inputs->topic_maintenance_sources.source_id IS DISTINCT FROM `+assignmentInputs+`))
	 )))`, fence.TeamID, fence.SpaceID, fence.Generation, handle.Kind, handle.ID, handle.Version, fingerprint, snapshot.MeaningKey, string(text), pq.Array(vocabularyWords), snapshot.Eligible, status, reason, equivalenceStatus, fingerprint, force, definitionMarker)
	if write.Error == nil && write.RowsAffected > 0 && status == "pending" {
		observeMaintenanceSource(tx.Statement.Context, fence, handle, "source_requeued", nil)
	}
	return write.Error
}

func latestMaintenanceHandle(tx *gorm.DB, fence scope, handle topic.SourceHandle) (topic.SourceHandle, error) {
	if handle.Kind != topic.EvidenceSource {
		return handle, topic.ErrInvalid
	}
	return handle, nil
}

func refreshMaintenanceInvalidation(tx *gorm.DB, fence scope, handle topic.SourceHandle, definition bool) error {
	if err := refreshSourceSnapshot(tx, fence, handle, definition, definition); err != nil {
		return err
	}
	if !definition {
		if err := enqueueMaintenanceDependencies(tx, fence, handle); err != nil {
			return err
		}

	}
	return nil
}

func enqueueMaintenanceDependencies(tx *gorm.DB, fence scope, handle topic.SourceHandle) error {
	return tx.Exec(`INSERT INTO topic_maintenance_markers(team_id,shared_space_id,space_generation,anchor_kind,anchor_id,target_kind,target_id)
 SELECT ?::uuid,?::uuid,?,'source_dependency',?,'definition',? WHERE EXISTS(
 SELECT 1 FROM topic_source_dependencies AS dependency JOIN topic_record_heads AS head
 ON head.team_id=dependency.team_id AND head.shared_space_id=dependency.shared_space_id AND head.space_generation=dependency.space_generation AND head.record_id=dependency.record_id AND head.version=dependency.record_version
 WHERE dependency.team_id=?::uuid AND dependency.shared_space_id=?::uuid AND dependency.space_generation=? AND dependency.source_kind=? AND dependency.source_id=? AND NOT head.retired)
 ON CONFLICT(team_id,shared_space_id,space_generation,anchor_kind,anchor_id) DO UPDATE SET marker_sequence=nextval('topic_maintenance_marker_seq'),cursor=''`, fence.TeamID, fence.SpaceID, fence.Generation, topic.SourceKey(handle), handle.ID, fence.TeamID, fence.SpaceID, fence.Generation, handle.Kind, handle.ID).Error
}

func maintenanceMarkerSources(tx *gorm.DB, fence scope, marker maintenanceMarker, limit int) ([]topic.SourceHandle, error) {
	result := []topic.SourceHandle{}
	appendRows := func(query string, args ...any) error {
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var handle topic.SourceHandle
			if err := rows.Scan(&handle.Kind, &handle.ID, &handle.Version); err != nil {
				return err
			}
			result = append(result, handle)
		}
		return rows.Err()
	}
	if marker.TargetKind == "definition" {
		kind, id, _ := strings.Cut(marker.Cursor, ":")
		recordID, sourceKind, sourceID := marker.TargetID, "", ""
		if marker.AnchorKind == "source_dependency" {
			recordID = ""
			sourceKind, _, _ = strings.Cut(marker.AnchorID, ":")
			sourceID = marker.TargetID
		}
		err := appendRows(maintenanceDefinitionPageSQL, fence.TeamID, fence.SpaceID, fence.Generation, recordID, sourceKind, sourceID, kind, id, limit)
		return result, err
	}
	direct := topic.SourceHandle{ID: marker.TargetID, Version: 1}
	switch marker.TargetKind {
	case "evidence":
		direct.Kind = topic.EvidenceSource
	case "source", "ingest":
	default:
		return nil, fmt.Errorf("%w: unknown invalidation kind", topic.ErrInvalid)
	}
	if direct.Kind != "" && topic.SourceKey(direct) > marker.Cursor {
		latest, err := latestMaintenanceHandle(tx, fence, direct)
		if err != nil {
			return nil, err
		}
		result = append(result, latest)
	}
	if len(result) == limit || marker.TargetKind == "evidence" {
		return result, nil
	}
	cursorKind, cursorID, _ := strings.Cut(marker.Cursor, ":")
	if marker.TargetKind == "source" || marker.TargetKind == "ingest" {
		if cursorKind <= "evidence" {
			after := "00000000-0000-0000-0000-000000000000"
			if cursorKind == "evidence" {
				after = cursorID
			}
			column := "source_id"
			if marker.TargetKind == "ingest" {
				column = "ingest_id"
			}
			err := appendRows(`SELECT 'evidence',fragment_id::text AS id,1::bigint FROM evidence_fragments WHERE team_id=?::uuid AND space_id=?::uuid AND space_generation=? AND `+column+`=?::uuid AND fragment_id>?::uuid ORDER BY fragment_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, marker.TargetID, after, limit-len(result))
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func maintenanceLexicalQuery(snapshot topic.SourceSnapshot) string {
	text := topic.SourceDisplayText(snapshot)
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r > 127)
	})
	if len(words) > 64 {
		words = words[:64]
	}
	return topic.LooseVocabularyQuery(words)
}
