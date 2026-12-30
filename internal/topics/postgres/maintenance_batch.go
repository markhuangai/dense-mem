package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

// Each worker transaction needs the shared space for outcome RLS. Never
// expand an authenticated actor's allowed spaces. Callers check the live
// shared space and generation before reading any assignment history.
func assignmentReadScope(ctx context.Context, id string, generation int64) (context.Context, error) {
	if _, actor := requestctx.ActorFromContext(ctx); actor {
		return ctx, nil
	}
	space, err := uuid.Parse(id)
	if err != nil {
		return ctx, topic.ErrLeaseLost
	}
	return requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: space, Kind: domain.MemorySpaceTeamShared, Generation: generation}}), nil
}

func (s *Store) ClaimMaintenanceBatch(ctx context.Context, turn topic.MaintenanceTurn, windowID string, now time.Time) (*topic.MaintenanceClaim, error) {
	if err := requireAutomatic(ctx); err != nil {
		return nil, err
	}
	ctx, err := assignmentReadScope(ctx, turn.SpaceID, turn.Generation)
	if err != nil {
		return nil, err
	}
	claim := &topic.MaintenanceClaim{ID: uuid.NewString(), WindowID: windowID, TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation, LeaseToken: turn.LeaseToken, LeaseUntil: turn.LeaseUntil, Revisions: map[string]int64{}}
	err = s.withScope(ctx, turn.TeamID, false, func(tx *gorm.DB, fence scope) error {
		if fence.SpaceID != turn.SpaceID || fence.Generation != turn.Generation {
			return topic.ErrLeaseLost
		}
		if err := checkMaintenanceTurn(tx, turn); err != nil {
			return err
		}
		busy, err := maintenanceBusySources(tx, fence)
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(busy))
		for key := range busy {
			keys = append(keys, key)
		}
		var seeds []topic.SourceHandle
		queued := make(map[string]string)
		rows, err := tx.Raw(`SELECT source_kind,source_id,source_version,fingerprint FROM topic_maintenance_sources AS source WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND eligible AND
         NOT (source_kind || ':' || source_id=ANY(?::text[])) AND
         (NOT ? OR (source_kind='evidence' AND source_id=ANY(?::text[]))) AND
         ((?<>'' AND source.last_run_id=NULLIF(?,'')::uuid AND status='failed' AND `+currentSourceFailure+`) OR
         (?='' AND status='pending'))
         ORDER BY pending_at,source_kind,source_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(keys), len(turn.ReassessEvidenceIDs) > 0, pq.Array(turn.ReassessEvidenceIDs), turn.RetryRunID, turn.RetryRunID, turn.RetryRunID, topic.MaintenancePageSize).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var seed topic.SourceHandle
			var fingerprint string
			if err := rows.Scan(&seed.Kind, &seed.ID, &seed.Version, &fingerprint); err != nil {
				_ = rows.Close()
				return err
			}
			queued[seed.ID] = fingerprint
			seeds = append(seeds, seed)
		}
		readErr := rows.Err()
		closeErr := rows.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, seed := range seeds {
			snapshot, err := readSource(tx, fence, seed)
			if err == nil && turn.RetryRunID != "" {
				live, fpErr := topic.SourceFingerprint(snapshot)
				if fpErr != nil {
					return fpErr
				}
				if live != queued[seed.ID] {
					err = topic.ErrSourceStale
				}
			}
			if err != nil && !errors.Is(err, topic.ErrSourceStale) {
				return err
			}
			if errors.Is(err, topic.ErrSourceStale) {
				if err := refreshMaintenanceSource(tx, fence, seed, false); err != nil {
					return err
				}
				continue
			}
			claim.Sources = append(claim.Sources, seed)
			if len(claim.Sources) == topic.MaxOrganizationSources {
				break
			}
		}
		return collectMaintenanceRevisions(tx, fence, claim)
	})
	if err != nil || len(claim.Sources) == 0 {
		return nil, err
	}
	return s.admitMaintenanceBatch(ctx, turn, claim, nil, now)
}

func (s *Store) admitMaintenanceBatch(ctx context.Context, turn topic.MaintenanceTurn, claim *topic.MaintenanceClaim, community *topic.CommunityInput, now time.Time) (*topic.MaintenanceClaim, error) {
	var admitted bool
	err := s.withMaintenanceSystem(ctx, func(tx *gorm.DB) error {
		var err error
		admitted, err = admitMaintenanceBatchTx(ctx, tx, turn, claim, community, now)
		return err
	})
	if err != nil || !admitted {
		return nil, err
	}
	return claim, nil
}

// admitMaintenanceBatchTx admits a claim into its run without waiting on the
// run or team rows. A refusal because either row is unavailable is recorded
// in ctx for the turn's preparation event.
func admitMaintenanceBatchTx(ctx context.Context, tx *gorm.DB, turn topic.MaintenanceTurn, claim *topic.MaintenanceClaim, community *topic.CommunityInput, now time.Time) (bool, error) {
	locked, err := storage.LockSystemWriteTeams(tx, []string{turn.TeamID}, storage.TeamWriteOptions{SkipLocked: true})
	if err != nil {
		return false, err
	}
	if len(locked) == 0 {
		topic.RecordMaintenanceRefusal(ctx, maintenanceBatchKind(claim, community), topic.MaintenanceTeamLocked)
		return false, nil
	}
	paused, err := maintenanceState(tx)
	if err != nil {
		return false, err
	}
	if paused {
		return false, topic.ErrMaintenancePaused
	}
	enabled, err := maintenanceEnabled(tx)
	if err != nil {
		return false, err
	}
	if !enabled {
		return false, topic.ErrMaintenanceDisabled
	}
	if claim.TeamID != turn.TeamID || claim.SpaceID != turn.SpaceID || claim.Generation != turn.Generation || claim.LeaseToken != turn.LeaseToken {
		return false, topic.ErrLeaseLost
	}
	var runID string
	err = tx.Raw(`SELECT run.run_id::text FROM topic_maintenance_runs AS run JOIN topic_maintenance_windows AS win USING(window_id)
		WHERE run.run_id=?::uuid AND run.window_id=?::uuid AND win.ends_at>? AND run.kind IN ('scheduled','run','retry','reassess') AND run.status IN ('pending','running')
		 AND `+runCapacity+`
		 FOR NO KEY UPDATE OF run SKIP LOCKED`, turn.RunID, claim.WindowID, now).Row().Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		topic.RecordMaintenanceRefusal(ctx, maintenanceBatchKind(claim, community), topic.MaintenanceRunUnavailable)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	claim.RunID = runID
	const liveTeamLease = `SELECT true FROM topic_maintenance_teams AS state JOIN teams AS team ON team.id=state.team_id
		JOIN memory_spaces AS space ON space.team_id=state.team_id AND space.id=state.shared_space_id AND space.generation=state.space_generation
		WHERE state.team_id=?::uuid AND state.shared_space_id=?::uuid AND state.space_generation=?
		AND team.status='active' AND team.deleted_at IS NULL AND space.lifecycle_state='active'
		AND state.lease_token=?::uuid AND state.lease_until>clock_timestamp()`
	var valid bool
	leaseArgs := []any{turn.TeamID, turn.SpaceID, turn.Generation, turn.LeaseToken}
	err = tx.Raw(liveTeamLease+` FOR NO KEY UPDATE OF state SKIP LOCKED`, leaseArgs...).Row().Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.Raw(liveTeamLease, leaseArgs...).Row().Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return false, topic.ErrLeaseLost
		}
		if err == nil {
			topic.RecordMaintenanceRefusal(ctx, maintenanceBatchKind(claim, community), topic.MaintenanceTeamLocked)
		}
		return false, err
	}
	if err != nil {
		return false, err
	}

	var communityTopicID string
	if community != nil {
		err := tx.Raw(`SELECT work.topic_id::text FROM topic_maintenance_community_work AS work JOIN topics AS current
			USING(team_id,shared_space_id,space_generation,topic_id)
			WHERE work.team_id=?::uuid AND work.shared_space_id=?::uuid AND work.space_generation=?
			AND work.topic_id=?::uuid AND work.topic_version=? AND work.work_id=?::uuid
			AND work.topic_version=current.definition_version AND NOT current.retired AND `+communityEligible+` AND `+placementAvailable+`
			FOR NO KEY UPDATE OF work SKIP LOCKED`, claim.TeamID, claim.SpaceID, claim.Generation,
			community.Topic.ID, community.Topic.Version, community.WorkID).Row().Scan(&communityTopicID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, topic.ErrSourceStale
		}
		if err != nil {
			return false, err
		}
	}
	sources, err := json.Marshal(claim.Sources)
	if err != nil {
		return false, err
	}
	revisions, err := json.Marshal(claim.Revisions)
	if err != nil {
		return false, err
	}
	kind := maintenanceBatchKind(claim, community)
	claim.Kind = kind
	// Assignment reassessment can change the shared revision while the
	// equivalence input stays identical. Preserve its own recovery fence.
	var equivalenceFingerprints any
	if kind == "equivalence" {
		encoded, err := json.Marshal(claim.Fingerprints)
		if err != nil {
			return false, err
		}
		equivalenceFingerprints = string(encoded)
	}
	if err := tx.Exec(`INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,equivalence_fingerprints,created_at,community_topic_id,batch_kind) VALUES(?::uuid,?::uuid,?::uuid,?::uuid,?::uuid,?,?::uuid,?,?::jsonb,?::jsonb,?::jsonb,?,NULLIF(?,'')::uuid,?)`, claim.ID, runID, claim.WindowID, claim.TeamID, claim.SpaceID, claim.Generation, claim.LeaseToken, claim.LeaseUntil, string(sources), string(revisions), equivalenceFingerprints, now, communityTopicID, kind).Error; err != nil {
		return false, err
	}
	if kind == "assignment" {
		ids := make([]string, 0, len(claim.Sources))
		for _, source := range claim.Sources {
			ids = append(ids, source.ID)
		}
		if err := tx.Exec(`UPDATE topic_maintenance_batches SET assignment_inputs=(
 SELECT jsonb_object_agg(source_id,`+assignmentInputs+`) FROM topic_maintenance_sources
 WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence' AND source_id=ANY(?::text[]))
 WHERE batch_id=?::uuid`, claim.TeamID, claim.SpaceID, claim.Generation, pq.Array(ids), claim.ID).Error; err != nil {
			return false, err
		}
	}
	if err := tx.Exec(`UPDATE topic_maintenance_runs SET status='running',updated_at=clock_timestamp() WHERE run_id=?::uuid`, runID).Error; err != nil {
		return false, err
	}
	if kind == "community" {
		for id, version := range claim.Revisions {
			var material int64
			if err := tx.Raw(`SELECT material_definition_version FROM topics WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND topic_id=?::uuid AND definition_version=? AND NOT retired`, claim.TeamID, claim.SpaceID, claim.Generation, id, version).Row().Scan(&material); err != nil {
				return false, err
			}
			claim.Subjects = append(claim.Subjects, topic.MaintenanceSubject{ID: id, Version: material})
		}
	}
	claim.RetryRunID = turn.RetryRunID
	if turn.RetryRunID != "" && kind == "assignment" {
		for _, source := range claim.Sources {
			if err := checkAssignmentRetry(tx, *claim, source); err != nil {
				return false, err
			}
		}
	}
	if turn.RetryRunID != "" && kind == "equivalence" {
		for _, source := range claim.Sources {
			var valid bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM topic_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=? AND eligible
 AND equivalence_status='failed' AND equivalence_last_run_id=?::uuid AND fingerprint=?)`, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, turn.RetryRunID, claim.Fingerprints[topic.SourceKey(source)]).Row().Scan(&valid); err != nil {
				return false, err
			}
			if !valid {
				return false, topic.ErrSourceStale
			}
		}
	}
	if err := reserveWork(tx, turn, claim); err != nil {
		return false, err
	}
	return true, releaseMaintenanceTurnTx(tx, turn)
}

// Match maintenanceBusySources in reads that cannot acquire a claim.
const sourceBusy = `EXISTS (SELECT FROM topic_maintenance_batches live
 WHERE (live.team_id,live.shared_space_id,live.space_generation)=(source.team_id,source.shared_space_id,source.space_generation)
 AND live.status='running' AND live.lease_until>statement_timestamp()
 AND live.sources @> jsonb_build_array(jsonb_build_object('id',source.source_id)))`

func maintenanceBusySources(tx *gorm.DB, fence scope) (map[string]bool, error) {
	rows, err := tx.Raw(`SELECT sources FROM topic_maintenance_batches WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND status='running' AND lease_until>clock_timestamp()`, fence.TeamID, fence.SpaceID, fence.Generation).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	busy := map[string]bool{}
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var sources []topic.SourceHandle
		if err := json.Unmarshal(body, &sources); err != nil {
			return nil, err
		}
		for _, source := range sources {
			busy[topic.SourceKey(source)] = true
		}
	}
	return busy, rows.Err()
}

func hasMaintenanceSource(sources []topic.SourceHandle, source topic.SourceHandle) bool {
	for _, existing := range sources {
		if topic.SourceKey(existing) == topic.SourceKey(source) {
			return true
		}
	}
	return false
}

func (s *Store) maintenanceGroupClosure(tx *gorm.DB, fence scope, initial []topic.SourceHandle) ([]topic.SourceHandle, bool, error) {
	handles := append([]topic.SourceHandle{}, initial...)
	for {
		if len(handles) > topic.MaxOrganizationSources {
			return nil, true, nil
		}
		records, err := organizationSourceRecords(tx, fence, handles, true)
		if err != nil {
			return nil, false, err
		}
		views, err := s.organizationViews(tx, fence, records)
		if err != nil {
			return nil, false, err
		}
		before := len(handles)
		for _, record := range views {
			var members []topic.SourceHandle
			if !record.Retired && record.Group != nil {
				members = record.Group.Members
			}
			for _, member := range members {
				if hasMaintenanceSource(handles, member) {
					continue
				}
				latest, err := latestMaintenanceHandle(tx, fence, member)
				if err != nil {
					return nil, false, err
				}
				if !record.Current {
					// Withdrawn members remain in immutable history. They cannot
					// participate in a new assessment of the remaining peers.
					snapshot, err := readSource(tx, fence, latest)
					if errors.Is(err, topic.ErrSourceStale) || err == nil && !snapshot.Eligible {
						continue
					}
					if err != nil {
						return nil, false, err
					}
				}
				handles = append(handles, latest)
			}
		}
		if len(handles) == before {
			sort.Slice(handles, func(i, j int) bool { return topic.SourceKey(handles[i]) < topic.SourceKey(handles[j]) })
			return handles, false, nil
		}
	}
}

func maintenanceRelatedSources(tx *gorm.DB, fence scope, snapshot topic.SourceSnapshot) ([]topic.SourceHandle, error) {
	query := maintenanceLexicalQuery(snapshot)
	rows, err := tx.Raw(`SELECT source_kind,source_id,source_version FROM topic_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
	 AND eligible AND source_kind=? AND source_id<>? AND ((meaning_key<>'' AND meaning_key=?) OR (?!='' AND search_tsv@@websearch_to_tsquery('simple',?)))
	 ORDER BY (meaning_key<>'' AND meaning_key=?) DESC,ts_rank_cd(search_tsv,websearch_to_tsquery('simple',?)) DESC,source_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, snapshot.Kind, snapshot.ID, snapshot.MeaningKey, query, query, snapshot.MeaningKey, query, topic.MaxOrganizationSources-1).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []topic.SourceHandle{}
	for rows.Next() {
		var handle topic.SourceHandle
		if err := rows.Scan(&handle.Kind, &handle.ID, &handle.Version); err != nil {
			return nil, err
		}
		result = append(result, handle)
	}
	return result, rows.Err()
}

func collectMaintenanceRevisions(tx *gorm.DB, fence scope, claim *topic.MaintenanceClaim) error {
	if len(claim.Sources) == 0 {
		return nil
	}
	ids := make([]string, len(claim.Sources))
	positions := make(map[string]int, len(claim.Sources))
	for i, source := range claim.Sources {
		ids[i], positions[source.ID] = source.ID, i
	}
	rows, err := tx.Raw(`SELECT source_id,revision,source_version,
		CASE WHEN topic_maintenance_sources.force_reassessment OR
 `+assignmentSupportChanged+`
 THEN '' ELSE COALESCE((SELECT outcome.input_hash FROM topic_assignment_outcomes outcome WHERE
			(outcome.team_id,outcome.shared_space_id,outcome.space_generation,outcome.evidence_id)=
			(topic_maintenance_sources.team_id,topic_maintenance_sources.shared_space_id,topic_maintenance_sources.space_generation,topic_maintenance_sources.source_id::uuid)
			AND outcome.status IN ('assigned','uncategorized','ambiguous')
			ORDER BY outcome.created_at DESC,outcome.outcome_id LIMIT 1),topic_maintenance_sources.last_assignment_input_hash,'') END
		FROM topic_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence'
		AND source_id=ANY(?::text[])`, fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids)).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	claim.PriorAssignmentHashes = make(map[string]string, len(ids))
	for rows.Next() {
		var id, hash string
		var revision, version int64
		if err := rows.Scan(&id, &revision, &version, &hash); err != nil {
			return err
		}
		index := positions[id]
		key := topic.SourceKey(claim.Sources[index])
		claim.Sources[index].Version = version
		claim.Revisions[key], claim.PriorAssignmentHashes[key] = revision, hash
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(claim.Revisions) != len(ids) {
		return topic.ErrSourceStale
	}
	return nil
}

func (s *Store) CompleteMaintenanceBatch(ctx context.Context, claim topic.MaintenanceClaim, result topic.OrganizationResult, failure string, now time.Time) error {
	started, phase := time.Now(), "batch_fence"
	// Only the transaction context carries the claim, for lock-wait reports.
	err := s.withMaintenanceTeam(topic.WithMaintenanceClaim(ctx, claim), claim.TeamID, func(tx *gorm.DB) error {
		if err := completeMaintenanceBatch(tx, claim, result, failure, now, &phase); err != nil {
			return err
		}
		phase = "commit"
		return nil
	})
	return maintenanceFinalizationError(ctx, claim, phase, started, err)
}

// maintenanceBatchKind is the batch_kind a claim is recorded with.
func maintenanceBatchKind(claim *topic.MaintenanceClaim, community *topic.CommunityInput) string {
	switch {
	case community != nil:
		return "community"
	case claim.Kind == "":
		return "assignment"
	default:
		return claim.Kind
	}
}

func interrupted(code string) bool {
	switch code {
	case "maintenance_paused", "maintenance_disabled", "window_closed", "configuration_invalid", "request_cancelled", "lease_lost":
		return true
	}
	return false
}

func completeMaintenanceBatch(tx *gorm.DB, claim topic.MaintenanceClaim, result topic.OrganizationResult, failure string, now time.Time, phase *string) error {
	*phase = "batch_fence"
	var status string
	var live bool
	err := timeMaintenanceLock(tx, topic.LockWait{Lock: "batch_fence", Phase: "batch_completion", Stage: claim.Kind, TeamID: claim.TeamID, RunID: claim.RunID, BatchID: claim.ID}, func() error {
		return tx.Raw(`SELECT status,lease_until>? AND lease_until>clock_timestamp() FROM topic_maintenance_batches
		 WHERE batch_id=?::uuid AND run_id=?::uuid AND window_id=?::uuid AND team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND lease_token=?::uuid FOR UPDATE`, now, claim.ID, claim.RunID, claim.WindowID, claim.TeamID, claim.SpaceID, claim.Generation, claim.LeaseToken).Row().Scan(&status, &live)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return topic.ErrLeaseLost
	}
	if err != nil {
		return err
	}
	if status == "completed" {
		return nil
	}
	if status != "running" || !live {
		return topic.ErrLeaseLost
	}
	*phase = "receipt_revalidation"
	receipt, revisions, err := currentMaintenanceCompletion(tx, claim, result, failure)
	if err != nil {
		return err
	}
	fingerprints := map[string]string{}
	if receipt != nil {
		result = receipt.Result
		for _, source := range receipt.Sources {
			fingerprints[topic.SourceKey(source.SourceHandle)] = source.Fingerprint
		}
	}

	progress := false
	outcomes := map[string]topic.OrganizationOutcome{}
	for _, outcome := range result.Outcomes {
		outcomes[topic.SourceKey(outcome.Source)] = outcome
	}
	*phase = "source_updates"
	if len(claim.Sources) > 0 {
		if err := lockMaintenanceProgressTeam(tx, scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}); err != nil {
			return err
		}
	}
	for _, source := range claim.Sources {
		key := topic.SourceKey(source)
		out := outcomes[key]
		// Admission interrupts cannot turn a previously failed source into fresh work.
		// An item with its own successful publication has already been checkpointed.
		if interrupted(failure) || interrupted(out.Reason) || out.Status == "pending" {
			var sent bool
			if err := tx.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_attempts WHERE NOT canceled_before_dispatch AND batch_id=?::uuid AND (participants IS NULL OR ?=ANY(participants)))`, claim.ID, source.ID).Row().Scan(&sent); err != nil {
				return err
			}
			if !sent {
				continue
			}
			if out.Status != "completed" && out.Status != "organized" && out.Status != "uncategorized" {
				outcomes[key] = topic.OrganizationOutcome{Source: source, Status: "failed", Reason: cmp.Or(out.Reason, failure, "publication_unconfirmed")}
			}
		}
		if claim.Kind == "equivalence" {
			outcome, exists := outcomes[key]
			state := "failed"
			if exists {
				state = outcome.Status
			}
			if state != "completed" && state != "failed" && state != "pending" {
				return topic.ErrInvalid
			}
			updated := tx.Exec(`UPDATE topic_maintenance_sources SET equivalence_batch_id=?::uuid,equivalence_status=?,equivalence_reason=NULLIF(?,''),equivalence_last_run_id=?::uuid,updated_at=clock_timestamp()
				WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=?
				AND eligible AND fingerprint=? AND equivalence_fingerprint=? AND equivalence_status IN ('pending','failed')`,
				claim.ID, state, cmp.Or(outcome.Reason, failure), claim.RunID, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, claim.Fingerprints[key], claim.Fingerprints[key])
			if updated.Error != nil {
				return updated.Error
			}
			if claim.Dispositions != nil && state == "failed" && updated.RowsAffected == 1 {
				previous := "pending"
				if claim.RetryRunID != "" {
					previous = "failed"
				}
				*claim.Dispositions = append(*claim.Dispositions, topic.WorkDisposition{Limits: claim.LimitFailures, ID: source.ID, Revision: claim.Revisions[key], Previous: previous, State: state, Reason: cmp.Or(outcome.Reason, failure)})
			}
			progress = progress || (state == "completed" && updated.RowsAffected > 0)
			// The seed receipt can already have checkpointed this exact batch.
			if !progress && state == "completed" {
				if err := tx.Raw(`SELECT EXISTS(SELECT FROM topic_maintenance_sources WHERE team_id=?::uuid AND shared_space_id=?::uuid
 AND space_generation=? AND source_kind=? AND source_id=? AND eligible AND fingerprint=? AND equivalence_fingerprint=fingerprint
 AND equivalence_batch_id=?::uuid AND equivalence_status='completed')`, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, claim.Fingerprints[key], claim.ID).Row().Scan(&progress); err != nil {
					return err
				}
			}
			continue
		}
		revision, reuse := revisions[key]
		if !reuse {
			revision = claim.Revisions[key]
		}
		outcome, exists := outcomes[key]
		if !exists {
			outcome = topic.OrganizationOutcome{Source: source, Status: "failed", Reason: failure}
		}
		state := topic.MaintenanceOutcomeState(outcome, result, failure)
		reason := outcome.Reason
		if result.IsolatedOutcomes && exists {
			switch outcome.Status {
			case "pending", "failed":
				state = outcome.Status
			default:
				// Successful items were finalized in their own transactions.
				continue
			}
		} else if failure != "" {
			if interrupted(failure) {
				state = "failed"
			}
			reason = failure
		}
		var assessmentID any
		if result.AssessmentID != "" {
			assessmentID = result.AssessmentID
		}
		legacyEquivalence := claim.Kind == "assignment" && !result.IsolatedOutcomes && result.Current && failure == "" && result.FailureCode == "" && result.AssessmentID != "" && (state == "organized" || state == "uncategorized")
		updated := tx.Exec(`UPDATE topic_maintenance_sources SET force_reassessment=force_reassessment OR (?='failed' AND `+assignmentSupportChanged+`),
 assignment_support=`+assignmentSupport+`,failure_dependencies=CASE WHEN ?='failed' THEN `+assignmentDependencies+` END,assignment_batch_id=?::uuid,status=?,reason=?,eligible=CASE WHEN ?='unavailable' THEN false ELSE eligible END,assessment_id=?::uuid,last_run_id=?::uuid,
		 equivalence_status=CASE WHEN ? THEN 'completed' ELSE equivalence_status END,
		 equivalence_fingerprint=CASE WHEN ? THEN fingerprint ELSE equivalence_fingerprint END,updated_at=clock_timestamp()
		 WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind=? AND source_id=? AND revision=?
		 AND (?<>'failed' OR EXISTS (SELECT 1 FROM topic_maintenance_batches b WHERE b.batch_id=?::uuid
 AND (b.assignment_inputs IS NULL OR b.assignment_inputs->topic_maintenance_sources.source_id=`+assignmentInputs+`)))
 AND NOT (last_run_id=?::uuid AND status IN ('organized','uncategorized'))
		 AND (NOT ? OR (eligible AND status='pending' AND source_version=? AND fingerprint=?))`, state, state, claim.ID, state, reason, state, assessmentID, claim.RunID, legacyEquivalence, legacyEquivalence, claim.TeamID, claim.SpaceID, claim.Generation, source.Kind, source.ID, revision, state, claim.ID, claim.RunID, reuse, source.Version, fingerprints[key])
		if updated.Error != nil {
			return updated.Error
		}
		if claim.Dispositions != nil && state == "failed" && updated.RowsAffected == 1 {
			previous := "pending"
			if claim.RetryRunID != "" {
				previous = "failed"
			}
			*claim.Dispositions = append(*claim.Dispositions, topic.WorkDisposition{Limits: claim.LimitFailures, ID: source.ID, Revision: revision, Previous: previous, State: state, Reason: reason})
		}
		progress = progress || ((state == "organized" || state == "uncategorized") && updated.RowsAffected > 0)
	}
	*phase = "batch_update"
	updated := tx.Exec(`UPDATE topic_maintenance_batches SET status='completed',failure_code=?,completed_at=clock_timestamp() WHERE batch_id=?::uuid AND status='running' AND lease_until>clock_timestamp()`, failure, claim.ID)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return topic.ErrLeaseLost
	}
	if claim.Kind == "consolidation" {
		if err := finishTopicConsolidation(tx, claim); err != nil {
			return err
		}
	}
	if err := finishWork(tx, claim, failure, now); err != nil {
		return err
	}
	if err := recordDisposition(tx, claim); err != nil {
		return err
	}
	if claim.Kind == "community" {
		if err := tx.Exec(`UPDATE topic_maintenance_community_work SET lease_batch_id=NULL,lease_until=NULL
			WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND topic_id=ANY(?::uuid[]) AND lease_batch_id=?::uuid`,
			claim.TeamID, claim.SpaceID, claim.Generation, pq.Array(claimTopicIDs(claim)), claim.ID).Error; err != nil {
			return err
		}
	}
	// Every waiting path locks state, batch, catalog, team, names, Topics,
	// Evidence and sources, work or embeddings before the run row.
	*phase = "run_fence"
	if err := lockMaintenanceRun(tx, claim.RunID); err != nil {
		return err
	}
	*phase = "run_update"
	var bounded, lost bool
	var runFailure string
	if err := tx.Raw(`UPDATE topic_maintenance_runs run SET completed_batches=completed_batches+1,failure_code=CASE WHEN ?<>'' THEN ? ELSE failure_code END,
	 updated_at=clock_timestamp() WHERE run_id=?::uuid RETURNING CASE WHEN max_batches>0 THEN completed_batches+`+chargedLosses+`>=max_batches ELSE false END,
 max_batches>0 AND completed_batches<max_batches,failure_code`, failure, failure, claim.RunID).Row().Scan(&bounded, &lost, &runFailure); err != nil {
		return err
	}
	if bounded {
		requiredFailure := failure
		if lost {
			requiredFailure = "lease_lost"
		}
		if requiredFailure == "" {
			requiredFailure = result.FailureCode
		}
		// A healthy sibling can finish last after the bounded run was interrupted.
		if requiredFailure == "" && interrupted(runFailure) {
			requiredFailure = runFailure
		}
		if err := completeMaintenanceRun(tx, claim.RunID, "", false, requiredFailure); err != nil {
			return err
		}
	}
	if progress && failure == "" && result.FailureCode == "" && result.Current {
		return recordTeamMaintenanceProgress(tx, claim.TeamID, claim.SpaceID, claim.Generation)
	}
	return nil
}

func currentMaintenanceCompletion(tx *gorm.DB, claim topic.MaintenanceClaim, result topic.OrganizationResult, failure string) (*topic.OrganizationReceipt, map[string]int64, error) {
	if failure != "" || result.FailureCode != "" || !result.Current || result.AssessmentID == "" {
		return nil, nil, nil
	}
	type queuedSource struct {
		handle              topic.SourceHandle
		revision            int64
		fingerprint, status string
		eligible            bool
	}
	keys := make([]string, 0, len(claim.Sources))
	for _, source := range claim.Sources {
		keys = append(keys, topic.SourceKey(source))
	}
	rows, err := tx.Raw(`SELECT source_kind,source_id,source_version,revision,fingerprint,status,eligible FROM topic_maintenance_sources
	 WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind || ':' || source_id=ANY(?::text[])`, claim.TeamID, claim.SpaceID, claim.Generation, pq.Array(keys)).Rows()
	if err != nil {
		return nil, nil, err
	}
	var pending []queuedSource
	for rows.Next() {
		var source queuedSource
		if err := rows.Scan(&source.handle.Kind, &source.handle.ID, &source.handle.Version, &source.revision, &source.fingerprint, &source.status, &source.eligible); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if source.revision > claim.Revisions[topic.SourceKey(source.handle)] && source.eligible && source.status == "pending" {
			pending = append(pending, source)
		}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	if len(pending) == 0 {
		return nil, nil, nil
	}
	fence := scope{TeamID: claim.TeamID, SpaceID: claim.SpaceID, Generation: claim.Generation}
	if err := lockOrganizationCatalog(tx, fence); err != nil {
		return nil, nil, err
	}
	var active bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM memory_spaces AS space JOIN teams AS team ON team.id=space.team_id
	 WHERE team.id=?::uuid AND team.status='active' AND team.deleted_at IS NULL AND space.id=?::uuid
	 AND space.kind='team_shared' AND space.lifecycle_state='active' AND space.generation=?)`, claim.TeamID, claim.SpaceID, claim.Generation).Row().Scan(&active); err != nil {
		return nil, nil, err
	}
	if !active {
		return nil, nil, nil
	}
	receipt, found, err := organizationByKey(tx, fence, "maintenance:"+claim.ID, false)
	if err != nil {
		return nil, nil, err
	}
	if !found || receipt.ID != result.AssessmentID || receipt.Result.FailureCode != "" || !receipt.Result.Current {
		return nil, nil, nil
	}
	hash, err := topic.OrganizationInputHash(topic.OrganizationInput{Sources: claim.Sources}, receipt.ProviderIdentity)
	if err != nil {
		return nil, nil, err
	}
	if hash != receipt.InputHash {
		return nil, nil, nil
	}
	if err := validateMaintenanceReceipt(claim, receipt); err != nil {
		return nil, nil, err
	}
	current, err := (&Store{}).organizationCurrent(tx, fence, receipt)
	if err != nil || !current {
		return nil, nil, err
	}
	if err := maintenancePublicationFence(topic.WithMaintenanceClaim(tx.Statement.Context, claim), tx, fence); err != nil {
		return nil, nil, err
	}
	revisions := map[string]int64{}
	for _, source := range pending {
		for _, dependency := range receipt.Sources {
			if source.handle == dependency.SourceHandle && source.fingerprint == dependency.Fingerprint {
				revisions[topic.SourceKey(source.handle)] = source.revision
			}
		}
	}
	return &receipt, revisions, nil
}
