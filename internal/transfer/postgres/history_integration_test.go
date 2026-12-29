//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	recallpg "github.com/markhuangai/dense-mem/internal/recall/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
	sessionpg "github.com/markhuangai/dense-mem/internal/session/postgres"
	sessionservice "github.com/markhuangai/dense-mem/internal/session/service"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func transferHistoryCredential(t *testing.T, f *transferDatabaseFixture, team uuid.UUID) *domain.Credential {
	t.Helper()
	key := &domain.Credential{ID: uuid.New(), TeamID: team, Name: "history owner " + uuid.NewString(), KeyHash: transferFixtureVerifier(t),
		KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], Scopes: []string{"read", "write"}}
	owner := accesspg.NewCredentialRepository(f.App, f.RLS, nil)
	require.NoError(t, owner.CreateCredential(t.Context(), key))
	result, err := owner.GetByIDForTeam(t.Context(), team, key.ID)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func transferHistoryContext(ctx context.Context, key *domain.Credential) context.Context {
	return requestctx.WithActor(ctx, requestctx.Actor{TeamID: key.TeamID, OwnerID: key.OwnerID, IdentityID: key.ActorIdentityID,
		MembershipID: key.MembershipID, CredentialID: &key.ID, AuthMethod: "api_key", Role: "manager", Grants: []string{"read", "write"}, AllowedSpaces: key.MemorySpaces()})
}

func transferRelationSnapshot(t *testing.T, f *transferDatabaseFixture, team uuid.UUID, name string) string {
	t.Helper()
	item := inventory[sectionFor(name)]
	var result string
	require.NoError(t, f.RLS.WithSystemTx(t.Context(), f.App, func(tx *gorm.DB) error {
		return tx.Raw("SELECT COALESCE(jsonb_agg(body ORDER BY body::text),'[]'::jsonb)::text FROM (SELECT "+item.Projection+" AS body FROM "+pq.QuoteIdentifier(name)+" t WHERE "+item.Scope+") selected", team).Row().Scan(&result)
	}))
	require.NotEqual(t, "[]", result, name)
	return result
}

func seedTransferSessionHistory(t *testing.T, f *transferDatabaseFixture, key *domain.Credential) {
	t.Helper()
	ctx := transferHistoryContext(t.Context(), key)
	request := session.Request{IdempotencyKey: uuid.NewString(), Framework: "generic", AppName: "transfer-history", UserID: key.ID.String(), SessionID: uuid.NewString(), Events: []session.Event{{EventID: "original", Text: "An original session event with no extracted memory."}}}
	windows, err := sessionservice.BuildWindows(request, "o200k_base")
	require.NoError(t, err)
	hash, err := sessionservice.RequestHash(request)
	require.NoError(t, err)
	intake := session.Intake{Scope: session.Scope{TeamID: key.TeamID.String(), OwnerProfileID: key.OwnerID.String(), SpaceID: key.MemorySpaceID.String(), SpaceGeneration: key.MemorySpaceGeneration}, Request: request, RequestHash: hash, Windows: windows, ExtractionVersion: session.ExtractionVersion, Tokenizer: "o200k_base"}
	owner := sessionpg.New(f.App, f.RLS, f.Knowledge.CommitEvidenceTx, f.Knowledge.WithSubmissionLock)
	submission, err := owner.StageSession(ctx, intake)
	require.NoError(t, err)
	for _, window := range submission.Intake.Windows {
		response := session.ExtractionResponse{RequestID: fmt.Sprintf("session:%s:window:%d", submission.ID, window.Index), Coverage: []string{}, Excerpts: []session.Excerpt{}, SecuritySignals: []session.ExtractionSignal{}}
		for _, segment := range window.Core {
			response.Coverage = append(response.Coverage, segment.Ref)
		}
		body, err := json.Marshal(response)
		require.NoError(t, err)
		require.NoError(t, owner.SaveSessionExtraction(ctx, intake.Scope, submission.ID, window.Index, body))
	}
	_, err = owner.CommitSession(ctx, intake.Scope, submission.ID, nil, session.Result{ContractVersion: domain.ContractVersion, SubmissionID: submission.ID, SubmissionKind: "session_ingest", AcceptedEventCount: 1, ProcessingState: "completed", MemoryOutcome: "no_memory", SearchState: "not_required", Events: []session.EventResult{{EventID: "original", Disposition: "accepted", ProcessingState: "completed", EvidenceIDs: []string{}}}, Errors: []session.Error{}})
	require.NoError(t, err)
}

func TestTeamTransferCompleteCanonicalHistory(t *testing.T) {
	a := newTransferDatabase(t)
	b := newTransferDatabaseWithInstaller(t, "transfer-fixture-model", 3, func(ctx context.Context, db *gorm.DB) error {
		if err := storage.RunLegacyUp(ctx, db); err != nil {
			return err
		}
		return storage.RunUp(ctx, db)
	})
	ctx := t.Context()
	team, first := a.team(t, "complete-history")
	second := transferHistoryCredential(t, a, team)
	sealed, retired := transferHistoryCredential(t, a, team), transferHistoryCredential(t, a, team)
	other, _ := b.team(t, "existing-history-host")
	_, _, _ = a.sso(t, team, "inactive-destination-human")
	_, destinationHuman, _ := b.sso(t, other, "inactive-destination-human")
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE actor_identities SET active=false WHERE id=?", destinationHuman.ID).Error
	}))
	shared := a.remember(t, first, domain.MemorySpaceTeamShared, "Same Unicode Evidence by distinct authors: café 記憶 🚀")
	duplicate := a.remember(t, second, domain.MemorySpaceTeamShared, "Same Unicode Evidence by distinct authors: café 記憶 🚀")
	retracted := a.remember(t, first, domain.MemorySpaceTeamShared, "A statement later retracted.")
	quarantined := a.remember(t, second, domain.MemorySpaceTeamShared, "A statement later quarantined.")
	a.remember(t, sealed, domain.MemorySpacePrivate, "Retained sealed private history.")
	a.remember(t, retired, domain.MemorySpacePrivate, "Retained retired private history.")
	seedTransferSessionHistory(t, a, sealed)
	require.NoError(t, recallpg.NewFeedbackStore(a.App, a.RLS).RecordSnapshot(ctx, domain.RecallFeedbackEvent{
		RecallID: "rec_" + uuid.NewString(), TeamID: &team, ProfileID: &first.OwnerID, KeyID: &first.ID,
		SpaceID: &first.TeamSharedSpaceID, SpaceGeneration: first.TeamSharedSpaceGeneration, AuthMethod: "api_key",
		Query: "prior query", ToolArgs: map[string]any{"input": map[string]any{"valid_at": "2025-01-01T00:00:00Z"}},
		ContractVersion: domain.ContractVersion, SearchState: string(domain.SearchProjectionCurrent),
		SnapshotMetadata: map[string]any{"decision_stages": []any{"optional_failure"}},
	}))
	_, err := a.Knowledge.RetractEvidence(transferHistoryContext(ctx, first), knowledge.RetractEvidenceInput{TeamID: team.String(),
		OwnerProfileID: first.OwnerID.String(), EvidenceIDs: []string{retracted}, Reason: "Owner withdrew this statement", IdempotencyKey: "history-retraction", RequestHash: transfer.Digest([]byte("history-retraction"))})
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		source, parent, child := uuid.New(), uuid.New(), uuid.New()
		var parentKey, childKey string
		if err := tx.Raw("SELECT dense_mem_transfer_copy_key('evidence_source_revisions',jsonb_build_array(?::uuid,?::uuid)),dense_mem_transfer_copy_key('evidence_source_revisions',jsonb_build_array(?::uuid,?::uuid))", team, parent, team, child).Row().Scan(&parentKey, &childKey); err != nil {
			return err
		}
		if parentKey < childKey {
			parent, child = child, parent
		}
		if err := tx.Exec("INSERT INTO evidence_sources(team_id,source_id,owner_profile_id,source_key,space_id,space_generation) VALUES(?,?,?,'history-source',?,?)", team, source, first.OwnerID, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO evidence_source_revisions(team_id,source_revision_id,source_id,owner_profile_id,revision_token,content_hash,envelope,space_id,space_generation) VALUES(?,?,?,?,'v1','source-v1',?::jsonb,?,?)", team, parent, source, first.OwnerID, `{"original":"first source revision"}`, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO evidence_source_revisions(team_id,source_revision_id,source_id,owner_profile_id,revision_token,expected_previous_revision_token,supersedes_revision_id,content_hash,envelope,space_id,space_generation) VALUES(?,?,?,?,'v2','v1',?,'source-v2',?::jsonb,?,?)", team, child, source, first.OwnerID, parent, `{"original":"second source revision"}`, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE evidence_sources SET current_revision_id=?,current_revision_token='v2' WHERE team_id=? AND source_id=?", child, team, source).Error; err != nil {
			return err
		}
		for _, key := range []*domain.Credential{sealed, retired} {
			canonical, replay := uuid.New(), uuid.New()
			if err := tx.Raw("SELECT dense_mem_transfer_copy_key('remember_attempts',jsonb_build_array(?::uuid,?::uuid)),dense_mem_transfer_copy_key('remember_attempts',jsonb_build_array(?::uuid,?::uuid))", team, canonical, team, replay).Row().Scan(&parentKey, &childKey); err != nil {
				return err
			}
			if parentKey < childKey {
				canonical, replay = replay, canonical
			}
			operation := "historical-replay-" + key.ID.String()
			if err := tx.Exec("INSERT INTO remember_attempts(team_id,attempt_id,owner_profile_id,space_id,space_generation,idempotency_key,request_hash,contract_version,outcome,public_result) VALUES(?,?,?,?,?,?,?,'dense-mem.v2.8.0','completed',?::jsonb)", team, canonical, key.OwnerID, key.MemorySpaceID, key.MemorySpaceGeneration, operation, transfer.Digest([]byte(operation)), `{"saved":"exact canonical receipt"}`).Error; err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO remember_attempts(team_id,attempt_id,owner_profile_id,space_id,space_generation,idempotency_key,request_hash,contract_version,outcome,canonical_attempt_id,public_result) VALUES(?,?,?,?,?,?,?,'dense-mem.v2.8.0','replayed',?,?::jsonb)", team, replay, key.OwnerID, key.MemorySpaceID, key.MemorySpaceGeneration, operation, transfer.Digest([]byte(operation)), canonical, `{"saved":"exact replay receipt"}`).Error; err != nil {
				return err
			}
		}
		for _, status := range []string{"open", "resolved"} {
			conflict, position := uuid.New(), uuid.New()
			if err := tx.Exec("INSERT INTO evidence_conflict_cases(team_id,conflict_id,space_id,space_generation,case_key) VALUES(?,?,?,?,?)", team, conflict, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, "history-"+status).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO evidence_conflict_positions(team_id,conflict_id,space_id,space_generation,position_id,position_key,canonical_evidence_id,canonical_owner_profile_id,occurrence_id,occurrence_owner_profile_id,quote,span_start,span_end,authority)
                SELECT team_id,?,space_id,space_generation,?,'history-position',canonical_fragment_id,canonical_owner_profile_id,occurrence_id,owner_profile_id,'Same',0,4,'primary' FROM evidence_occurrences WHERE team_id=? AND canonical_fragment_id=? LIMIT 1`, conflict, position, team, shared).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO evidence_conflict_positions(team_id,conflict_id,space_id,space_generation,position_id,position_key,canonical_evidence_id,canonical_owner_profile_id,occurrence_id,occurrence_owner_profile_id,quote,span_start,span_end,authority,submitted)
                SELECT team_id,?,space_id,space_generation,?,'history-submitted',canonical_fragment_id,canonical_owner_profile_id,occurrence_id,owner_profile_id,'A statement',0,11,'primary',true FROM evidence_occurrences WHERE team_id=? AND canonical_fragment_id=? LIMIT 1`, conflict, uuid.New(), team, quarantined).Error; err != nil {
				return err
			}
			if status == "resolved" {
				if err := tx.Exec("UPDATE evidence_conflict_cases SET status='resolved',version=version+1,preferred_position_id=?,resolved_at=clock_timestamp(),resolution_reason='Verified original citation' WHERE team_id=? AND conflict_id=?", position, team, conflict).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Exec(`INSERT INTO evidence_security_events(team_id,fragment_id,ingest_id,owner_profile_id,event_kind,decision,reason,space_id,space_generation)
            SELECT team_id,fragment_id,ingest_id,owner_profile_id,'reviewer_signal','quarantine','Historical security decision',space_id,space_generation FROM evidence_fragments WHERE team_id=? AND fragment_id=?`, team, quarantined).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO evidence_quarantines(team_id,fragment_id,ingest_id,owner_profile_id,reason,space_id,space_generation)
            SELECT team_id,fragment_id,ingest_id,owner_profile_id,'Historical quarantine',space_id,space_generation FROM evidence_fragments WHERE team_id=? AND fragment_id=?`, team, quarantined).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE memory_spaces SET lifecycle_state='sealed',sealed_at=clock_timestamp(),generation=generation+1 WHERE id=?", sealed.MemorySpaceID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE memory_spaces SET lifecycle_state='retired',retired_at=clock_timestamp(),generation=generation+1 WHERE id=?", retired.MemorySpaceID).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE actor_identities SET active=false WHERE id=?", sealed.ActorIdentityID).Error
	}))
	invalidCase := uuid.New()
	require.ErrorContains(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("SET CONSTRAINTS ALL DEFERRED").Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO evidence_conflict_cases(team_id,conflict_id,space_id,space_generation,case_key,preferred_position_id) VALUES(?,?,?,?,'invalid-import-preference',?)", team, invalidCase, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, uuid.New()).Error; err != nil {
			return err
		}
		for index, source := range []struct {
			id    string
			quote string
		}{{shared, "Same"}, {quarantined, "A statement"}} {
			if err := tx.Exec(`INSERT INTO evidence_conflict_positions(team_id,conflict_id,space_id,space_generation,position_id,position_key,canonical_evidence_id,canonical_owner_profile_id,occurrence_id,occurrence_owner_profile_id,quote,span_start,span_end,authority,submitted)
                SELECT team_id,?,space_id,space_generation,?,?,canonical_fragment_id,canonical_owner_profile_id,occurrence_id,owner_profile_id,?,0,?,'primary',? FROM evidence_occurrences WHERE team_id=? AND canonical_fragment_id=? LIMIT 1`, invalidCase, uuid.New(), fmt.Sprint(index), source.quote, len(source.quote), index == 0, team, source.id).Error; err != nil {
				return err
			}
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	}), "preferred position")
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM evidence_conflict_cases WHERE team_id=? AND conflict_id=?", team, invalidCase).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
	topicID := seedTransferTopic(t, a, team)
	topicOwner := topics.NewStore(a.App, a.RLS)
	changed := topic.Record{ID: topicID, Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-orchard", Label: "Updated orchard"}}
	updated, err := topicOwner.PublishAutomatic(ctx, team.String(), topic.Publication{OperationKey: "history-topic-edit", ExpectedRevision: 1, Reason: "Retain an update", Changes: []topic.Change{{ExpectedVersion: 1, Record: changed}}})
	require.NoError(t, err)
	handle := topic.SourceHandle{Kind: topic.EvidenceSource, ID: duplicate, Version: 1}
	sources, err := topicOwner.ReadSources(ctx, team.String(), []topic.SourceHandle{handle})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := topic.SourceFingerprint(sources[0])
	require.NoError(t, err)
	_, err = topicOwner.PublishAutomatic(ctx, team.String(), topic.Publication{OperationKey: "history-membership", ExpectedRevision: 2, Reason: "Retain a direct membership", Changes: []topic.Change{{Record: topic.Record{ID: uuid.NewString(), Kind: topic.AssignmentKind, Assignment: &topic.Assignment{Source: handle, DefinitionID: topicID}, Sources: []topic.SourceDependency{{SourceHandle: handle, Fingerprint: fingerprint}}}}}})
	require.NoError(t, err)
	changed.Definition.Label = "Transfer orchard"
	_, err = topicOwner.PublishManager(transferHistoryContext(ctx, first), team.String(), topic.Publication{OperationKey: "history-topic-rollback", ExpectedRevision: 3, RollbackOf: updated.ID, Reason: "Restore the original definition", Changes: []topic.Change{{ExpectedVersion: 2, Record: changed}}})
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO topic_assignment_outcomes(team_id,shared_space_id,space_generation,evidence_id,input_hash,method,status,topic_ids,source_fingerprint) VALUES(?,?,?,?,?,'history-test','assigned',?::uuid[],?)", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, duplicate, "history-assignment", pq.Array([]string{topicID}), fingerprint).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO topic_maintenance_work(team_id,shared_space_id,space_generation,stage,topic_id,topic_version,state,reason) VALUES(?,?,?,'community',?,3,'failed','local_only')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, topicID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE topics SET placement='standalone',version=version+1 WHERE team_id=? AND topic_id=?", team, topicID).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status) VALUES(?,?,?,?,3,'history-placement','history-test','standalone')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, topicID).Error
	}))
	obsolete := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "historical-only", Label: "Historical Topic"}}
	_, err = topicOwner.PublishAutomatic(ctx, team.String(), topic.Publication{OperationKey: "history-old-topic", ExpectedRevision: 4, Reason: "Historical placement target", Changes: []topic.Change{{Record: obsolete}}})
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status) VALUES(?,?,?,?,1,'retired-history','history-test','standalone')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, obsolete.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO topic_assignment_outcomes(team_id,shared_space_id,space_generation,evidence_id,input_hash,method,status,topic_ids) VALUES(?,?,?,?,?,'history-test','assigned',?::uuid[])", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, duplicate, "retired-assignment", pq.Array([]string{obsolete.ID})).Error; err != nil {
			return err
		}
		return nil
	}))
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.Admin, func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL app.tx_mode='migration'").Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO historical_topic_marker_dispositions(team_id,shared_space_id,space_generation,anchor_id,reason,original_marker) VALUES(?,?,?,'historical-anchor','retired_vocabulary','{}')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration).Error
	}))
	view, err := topicOwner.GetRecord(ctx, team.String(), obsolete.ID, 0)
	require.NoError(t, err)
	view.Record.Retired = true
	_, err = topicOwner.PublishAutomatic(ctx, team.String(), topic.Publication{OperationKey: "history-retire-topic", ExpectedRevision: 5, Reason: "Retain outcomes after retirement", Changes: []topic.Change{{ExpectedVersion: 1, Record: view.Record}}})
	require.NoError(t, err)
	child := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-apple", Label: "Transfer apple"}}
	priorParent := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-garden", Label: "Transfer garden"}}
	heldChild := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-seed", Label: "Transfer seed"}}
	failedChild := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-tree", Label: "Transfer tree"}}
	candidate := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-candidate", Label: "Transfer grove"}}
	_, err = topicOwner.PublishManager(transferHistoryContext(ctx, first), team.String(), topic.Publication{OperationKey: "history-child", ExpectedRevision: 6, Reason: "Preserve current placement", Changes: []topic.Change{{Record: child}, {Record: priorParent}, {Record: failedChild}, {Record: heldChild}, {Record: candidate}}})
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE topics SET placement='placed',parent_topic_id=?,version=version+1 WHERE team_id=? AND topic_id=?", priorParent.ID, team, failedChild.ID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status,parent_topic_id,parent_topic_version)
 VALUES(?,?,?,?,1,'prior-placement','history-test','placed',?,1),(?,?,?,?,1,'prior-failure','history-test','failed',NULL,NULL)`,
			team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, failedChild.ID, priorParent.ID, team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, failedChild.ID).Error
	}))
	priorParent.Definition.Description = "Parent changed after the failed placement"
	beforeTransfer, err := topicOwner.PublishManager(transferHistoryContext(ctx, first), team.String(), topic.Publication{OperationKey: "history-change-prior-parent", ExpectedRevision: 7, Reason: "Invalidate the earlier failure", Changes: []topic.Change{{ExpectedVersion: 1, Record: priorParent}}})
	require.NoError(t, err)
	configuration, err := a.Config(ctx)
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE topics SET placement='placed',parent_topic_id=?,version=version+1 WHERE team_id=? AND topic_id=?", priorParent.ID, team, heldChild.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status) VALUES(?,?,?,?,1,'after-edit','history-test','failed')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, heldChild.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE topics SET placement='placed',parent_topic_id=?,version=version+1 WHERE team_id=? AND topic_id=?", topicID, team, child.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status,parent_topic_id,parent_topic_version) VALUES(?,?,?,?,1,'history-child','history-test','placed',?,3)", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, child.ID, topicID).Error; err != nil {
			return err
		}
		documents, err := topicOwner.TransferSearchPlanTx(ctx, tx, team.String(), configuration.ActiveContract)
		if err != nil {
			return err
		}
		for _, document := range documents {
			if err := topicOwner.PublishTransferSearchTx(ctx, tx, configuration.ActiveContract, document, []float32{0, 1, 0}); err != nil {
				return err
			}
		}
		return nil
	}))
	tables := []string{"evidence_sources", "evidence_source_revisions", "evidence_fragments", "evidence_occurrences", "remember_submitted_items", "remember_item_partitions", "remember_attempts", "evidence_conflict_cases", "evidence_conflict_positions", "evidence_lifecycle_operations", "evidence_lifecycle_events", "evidence_security_events", "evidence_quarantines", "topic_publications", "topic_record_revisions", "topic_record_heads", "topic_membership_revision_payloads", "topic_memberships", "topic_assignment_outcomes", "community_placement_outcomes", "historical_topic_marker_dispositions"}
	tables = append(tables, "recall_feedback_events", "recall_outcomes", "recall_rerank_outcomes")
	tables = append(tables, "session_submissions", "session_events", "session_extraction_checkpoints", "session_submission_receipts")
	snapshots := map[string]string{}
	for _, name := range tables {
		snapshots[name] = transferRelationSnapshot(t, a, team, name)
	}
	job := confirmTransfer(t, a, b, team)
	startTransferWorker(t, b.Service)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingSource)
	_, err = a.Service.Pause(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	startTransferWorker(t, a.Service)
	// Verify the full history download before waiting for staging and handoff.
	downloaded := waitTransferPhase(t, b, job.ID, transfer.Validating)
	require.NotNil(t, downloaded.Manifest)
	require.NotEmpty(t, downloaded.Manifest.Parts)
	require.Equal(t, len(downloaded.Manifest.Parts), downloaded.VerifiedParts)
	require.Equal(t, downloaded.Manifest.Bytes, downloaded.VerifiedBytes)
	require.False(t, downloaded.Activated)
	prepared := waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
	require.False(t, prepared.Activated)
	_, err = a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	require.True(t, waitTransferPhase(t, b, job.ID, transfer.Completed).Activated)
	// Imported marker history must not invalidate the destination's v2 snapshot.
	require.NoError(t, storage.RunUp(ctx, b.App))
	for _, name := range tables {
		require.JSONEq(t, snapshots[name], transferRelationSnapshot(t, b, team, name), name)
	}
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		var holds int
		if err := tx.Raw("SELECT count(*) FROM topic_maintenance_work WHERE team_id=?", team).Row().Scan(&holds); err != nil {
			return err
		}
		require.Equal(t, 1, holds)
		var held bool
		if err := tx.Raw(`SELECT historical AND next_at IS NULL AND run_id IS NULL AND attempts IS NULL AND parent_identity=concat_ws(':',?::uuid,2,false)
 FROM topic_maintenance_work WHERE team_id=? AND topic_id=? AND stage='community'`, priorParent.ID, team, heldChild.ID).Row().Scan(&held); err != nil {
			return err
		}
		require.True(t, held, "a failure after the parent edit must stay held without a source run")
		var due bool
		if err := tx.Raw("SELECT ready_at<=statement_timestamp() AND parent_topic_id=? AND parent_topic_version=2 FROM topic_maintenance_community_work WHERE team_id=? AND topic_id=?", priorParent.ID, team, failedChild.ID).Row().Scan(&due); err != nil {
			return err
		}
		require.True(t, due, "an older failure cannot suppress a material parent edit")
		var settled bool
		if err := tx.Raw("SELECT ready_at IS NULL FROM topic_maintenance_community_work WHERE team_id=? AND topic_id=?", team, topicID).Row().Scan(&settled); err != nil {
			return err
		}
		require.True(t, settled, "a transferred standalone placement must not be scheduled again")
		if err := tx.Raw("SELECT ready_at IS NULL AND parent_topic_id=? AND parent_topic_version=3 FROM topic_maintenance_community_work WHERE team_id=? AND topic_id=?", topicID, team, child.ID).Row().Scan(&settled); err != nil {
			return err
		}
		require.True(t, settled, "a transferred placement must retain the current parent")
		var duplicates, denied int
		if err := tx.Raw("SELECT count(DISTINCT owner_profile_id) FROM evidence_occurrences WHERE team_id=? AND canonical_fragment_id IN (?::uuid,?::uuid)", team, shared, duplicate).Row().Scan(&duplicates); err != nil {
			return err
		}
		require.Equal(t, 2, duplicates)
		if err := tx.Raw("SELECT count(*) FROM team_memberships m JOIN actor_identities a ON a.id=m.actor_identity_id WHERE m.team_id=? AND m.status='active' AND NOT a.active", team).Row().Scan(&denied); err != nil {
			return err
		}
		require.Equal(t, 2, denied)
		for _, key := range []*domain.Credential{sealed, retired} {
			var state string
			var generation int64
			if err := tx.Raw("SELECT lifecycle_state,generation FROM memory_spaces WHERE id=?", key.MemorySpaceID).Row().Scan(&state, &generation); err != nil {
				return err
			}
			require.NotEqual(t, "active", state)
			require.Equal(t, key.MemorySpaceGeneration+1, generation)
		}
		return nil
	}))
	require.ErrorContains(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO remember_attempts(team_id,owner_profile_id,space_id,space_generation,idempotency_key,request_hash,contract_version,outcome) VALUES(?,?,?,?,?,'hash','dense-mem.v2.8.0','failed')", team, sealed.OwnerID, sealed.MemorySpaceID, sealed.MemorySpaceGeneration, "ordinary-sealed-write").Error
	}), "memory space is not active")
	for _, name := range []string{"remember_submitted_items", "remember_item_partitions", "session_submissions", "session_events", "session_extraction_checkpoints", "session_submission_receipts"} {
		require.ErrorContains(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO "+pq.QuoteIdentifier(name)+" SELECT * FROM "+pq.QuoteIdentifier(name)+" WHERE team_id=? AND space_id=? LIMIT 1", team, sealed.MemorySpaceID).Error
		}), "row-level security", name)
	}
	require.ErrorContains(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,topic_id,topic_version,input_hash,method,status) VALUES(?,?,?,?,1,'ordinary-retired-write','history-test','standalone')", team, first.TeamSharedSpaceID, first.TeamSharedSpaceGeneration, obsolete.ID).Error
	}), "outcome requires distinct Topics in its active scope")
	destination := topics.NewStore(b.App, b.RLS)
	changed.Definition.Description = "Changed parent after transfer"
	edit := topic.Publication{OperationKey: "history-edit-parent", ExpectedRevision: beforeTransfer.Revision, Reason: "Invalidate the imported parent", Changes: []topic.Change{{ExpectedVersion: 3, Record: changed}}}
	manager := transferHistoryContext(ctx, first)
	published, err := destination.PublishManager(manager, team.String(), edit)
	require.NoError(t, err)
	require.Greater(t, published.Revision, edit.ExpectedRevision)
	replay, err := destination.PublishManager(manager, team.String(), edit)
	require.NoError(t, err)
	require.True(t, replay.Existing)
	require.Equal(t, published.ID, replay.ID)
	require.Equal(t, published.Revision, replay.Revision)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		var due bool
		if err := tx.Raw("SELECT ready_at<=statement_timestamp() FROM topic_maintenance_community_work WHERE team_id=? AND topic_id=?", team, child.ID).Row().Scan(&due); err != nil {
			return err
		}
		require.True(t, due)
		return nil
	}))
	changed.Definition.Description = "Second edit after transfer"
	next, err := destination.PublishManager(manager, team.String(), topic.Publication{OperationKey: "history-edit-parent-again", ExpectedRevision: published.Revision, Reason: "Advance the imported catalog", Changes: []topic.Change{{ExpectedVersion: 4, Record: changed}}})
	require.NoError(t, err)
	require.Greater(t, next.Revision, published.Revision)

	// The unrelated parent edit above requeued its own child. The failed
	// outcome for heldChild names neither the rejected candidate nor a run.
	checkPlacement := func(held bool) {
		t.Helper()
		failed, err := destination.ListTopicWork(ctx, "community", "", "failed", 0, 20)
		require.NoError(t, err)
		want := []string{priorParent.ID, failedChild.ID, candidate.ID, topicID, child.ID}
		if held {
			require.Len(t, failed.Items, 1)
			item := failed.Items[0]
			require.Equal(t, heldChild.ID, item.ID)
			require.Empty(t, item.RunID)
			require.Empty(t, item.ConflictParent)
			require.Empty(t, item.RetryScope)
			require.Nil(t, item.NextAt)
		} else {
			require.Empty(t, failed.Items)
			want = append(want, heldChild.ID)
		}
		pending, err := destination.ListTopicWork(ctx, "community", "", "pending", 0, 20)
		require.NoError(t, err)
		var ids []string
		for _, item := range pending.Items {
			ids = append(ids, item.ID)
			require.Empty(t, item.RunID)
		}
		require.ElementsMatch(t, want, ids)
		var runs, attempts int
		require.NoError(t, b.Admin.Raw("SELECT (SELECT count(*) FROM topic_maintenance_runs),count(*) FROM topic_maintenance_attempts").Row().Scan(&runs, &attempts))
		require.Zero(t, runs)
		require.Zero(t, attempts)
	}
	checkPlacement(true)
	candidate.Definition.Description = "Only established fruit trees"
	fixed, err := destination.PublishManager(manager, team.String(), topic.Publication{OperationKey: "history-edit-candidate", ExpectedRevision: next.Revision, Reason: "Correct the candidate", Changes: []topic.Change{{ExpectedVersion: 1, Record: candidate}}})
	require.NoError(t, err)
	checkPlacement(true)
	priorParent.Definition.Description = "Includes seeds and seedlings"
	_, err = destination.PublishManager(manager, team.String(), topic.Publication{OperationKey: "history-edit-installed", ExpectedRevision: fixed.Revision, Reason: "Correct the installed parent", Changes: []topic.Change{{ExpectedVersion: 2, Record: priorParent}}})
	require.NoError(t, err)
	checkPlacement(false)

	_, err = b.Settings.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceEnabled: "true", domain.AppConfigTopicMaintenanceModel: "fixture-model", domain.AppConfigTopicMaintenanceContextWindow: "300000"}, "control", "", "")
	require.NoError(t, err)
	policy, err := b.Settings.TopicMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	window, err := destination.EnsureMaintenanceWindow(ctx, policy, time.Now())
	require.NoError(t, err)
	require.NotNil(t, window)
	turn, err := destination.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	// Either team can win the first discovery turn on a fresh host.
	if turn.TeamID == other.String() {
		require.NoError(t, destination.ReleaseMaintenanceTurn(ctx, *turn))
		turn, err = destination.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
	}
	require.Equal(t, team.String(), turn.TeamID)
	_, batch, err := destination.ClaimCommunities(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Contains(t, batch.Revisions, heldChild.ID)
	require.Empty(t, batch.RetryRunID)
	batch.Participants = []string{heldChild.ID}
	require.NoError(t, destination.AdmitMaintenanceAttempt(ctx, *batch, uuid.NewString(), 1, 10, 10, time.Now()))
}

func TestTeamTransferCancelBeforePauseAllowsNewMove(t *testing.T) {
	for _, recovery := range []string{"worker", "privacy", "destination"} {
		t.Run(recovery, func(t *testing.T) {
			a, b := newTransferDatabase(t), newTransferDatabase(t)
			team, _ := a.team(t, "early-cancel")
			job := confirmTransfer(t, a, b, team)
			if recovery == "destination" {
				declined, err := b.Service.Cancel(t.Context(), b.Actor, job.ID)
				require.NoError(t, err)
				require.Equal(t, transfer.Attention, declined.Phase)
				require.Equal(t, "destination_declined", declined.LastReason)
			}
			pairing, err := a.Store.GetPairing(t.Context(), job.PairingID)
			require.NoError(t, err)
			_, err = a.Store.ReceiveConfirmation(t.Context(), *pairing, transfer.PeerJob(*job))
			require.NoError(t, err)
			aborted, err := a.Service.Cancel(t.Context(), a.Actor, job.ID)
			require.NoError(t, err)
			require.NotEmpty(t, aborted.Decision)
			if recovery == "worker" {
				stop := startTransferWorker(t, b.Service)
				waitTransferPhase(t, b, job.ID, transfer.Aborted)
				stop()
			} else {
				require.NoError(t, b.Store.RecoverPrivacyAbort(t.Context(), *job, aborted.Decision))
				require.NoError(t, b.Store.RecoverPrivacyAbort(t.Context(), *job, aborted.Decision))
			}
			require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
				var state string
				if err := tx.Raw("SELECT state FROM team_transfer_fences WHERE job_id=?", job.ID).Row().Scan(&state); err != nil {
					return err
				}
				require.Equal(t, "aborted", state)
				return nil
			}))
			confirmation := transfer.Confirmation{ReviewID: job.Review.ID, Version: job.Review.Version, CompatibilityAccepted: true, ScopeAccepted: true, Warnings: []string{}}
			for _, finding := range job.Review.Findings {
				if finding.Level == "warning" {
					confirmation.Warnings = append(confirmation.Warnings, finding.Code)
				}
			}
			require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
				return tx.Raw("SELECT operation_id FROM team_transfer_start_receipts WHERE job_id=?", job.ID).Row().Scan(&confirmation.OperationID)
			}))
			replayed, err := b.Service.Confirm(t.Context(), b.Actor, confirmation)
			require.NoError(t, err)
			require.Equal(t, job.ID, replayed.ID)
			require.Equal(t, transfer.Aborted, replayed.Phase)
			confirmation.OperationID = uuid.New()
			_, err = b.Service.Confirm(t.Context(), b.Actor, confirmation)
			require.ErrorIs(t, err, transfer.ErrStale)
			require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
				var jobs, receipts int
				if err := tx.Raw("SELECT count(*) FROM team_transfer_jobs WHERE team_id=?", team).Row().Scan(&jobs); err != nil {
					return err
				}
				if err := tx.Raw("SELECT count(*) FROM team_transfer_start_receipts WHERE review_id=?", job.Review.ID).Row().Scan(&receipts); err != nil {
					return err
				}
				require.Equal(t, 1, jobs)
				require.Equal(t, 1, receipts)
				return nil
			}))
			next := confirmTransfer(t, a, b, team)
			require.NotEqual(t, job.ID, next.ID)
			require.Equal(t, transfer.AwaitingSource, next.Phase)
		})
	}
}

func TestTeamTransferQueuedErasureBlocksPreview(t *testing.T) {
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "pending-erasure")
	a.remember(t, key, domain.MemorySpacePrivate, "Queued erasure must prevent a move.")
	operation, created, err := a.owner.RequestControlErasure(t.Context(), key.MemorySpaceID, privacycontract.Hash("scope", "pending"), privacycontract.Hash("request", "pending"), "transfer_test")
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryErasureQueued, operation.Status)
	choice, pairing := pairedTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "blocked-erasure"})
	require.NoError(t, err)
	require.Equal(t, "blocked", review.Status)
	found := false
	for _, finding := range review.Findings {
		if finding.Code == "privacy_pending" {
			found = true
		}
	}
	require.True(t, found)
	_, err = b.Service.Confirm(t.Context(), b.Actor, transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true})
	require.ErrorIs(t, err, transfer.ErrBlocked)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var jobs int
		if err := tx.Raw("SELECT count(*) FROM team_transfer_jobs").Row().Scan(&jobs); err != nil {
			return err
		}
		require.Zero(t, jobs)
		return nil
	}))
}

func TestTeamTransferSiblingReservationsWithinPairing(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	ctx := t.Context()
	teams := []uuid.UUID{}
	for index := range 3 {
		team, _ := a.team(t, fmt.Sprintf("paired-reservation-%d", index))
		teams = append(teams, team)
	}
	_, pairing := pairedTransfer(t, a, b, teams[0], teams[1:]...)
	sourcePairing, err := a.Store.GetPairing(ctx, pairing.Request.ID)
	require.NoError(t, err)
	require.Len(t, sourcePairing.Choices, 3)
	preview := func(index int) *transfer.Review {
		review, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, transfer.Selection{
			Choice: sourcePairing.Choices[index].Reference, DestinationName: fmt.Sprintf("paired-import-%d", index)})
		require.NoError(t, err)
		return review
	}
	confirmation := func(review *transfer.Review) transfer.Confirmation {
		warnings := []string{}
		for _, finding := range review.Findings {
			if finding.Level == "warning" {
				warnings = append(warnings, finding.Code)
			}
		}
		return transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(),
			CompatibilityAccepted: true, ScopeAccepted: true, Warnings: warnings}
	}
	jobs := []*transfer.Job{}
	for index := range 2 {
		review := preview(index)
		require.NotEqual(t, "blocked", review.Status)
		job, err := b.Service.Confirm(ctx, b.Actor, confirmation(review))
		require.NoError(t, err)
		jobs = append(jobs, job)
	}
	third := preview(2)
	require.NotEqual(t, "blocked", third.Status)
	incoming, err := transfer.EstimatedStagingBytes(third.Inventory, third.DestinationSearch.Contract, third.DestinationSearch.RequiresRebuild)
	require.NoError(t, err)
	first, second := jobs[0], jobs[1]
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		first.StagingReservation = transfer.MaxStagingBytes - second.StagingReservation - incoming
		return saveJobTx(tx, *first)
	}))
	atLimit := preview(2)
	require.NotEqual(t, "blocked", atLimit.Status)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		first.StagingReservation++
		return saveJobTx(tx, *first)
	}))
	_, err = b.Service.Confirm(ctx, b.Actor, confirmation(atLimit))
	require.ErrorIs(t, err, transfer.ErrStale)
	overLimit := preview(2)
	require.Equal(t, "blocked", overLimit.Status)
	require.Contains(t, overLimit.Findings, transfer.Finding{Code: "staging_capacity", Level: "blocked",
		Message: "The conservative encrypted staging and rebuild estimate exceeds available transfer capacity.",
		Remedy:  "Complete tracked disposal of another transfer or reduce the selected team's size before repeating review."})
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		first.Phase = transfer.ReviewRequired
		return saveJobTx(tx, *first)
	}))
	refreshed := preview(0)
	require.NotEqual(t, "blocked", refreshed.Status)
	first, err = b.Service.Confirm(ctx, b.Actor, confirmation(refreshed))
	require.NoError(t, err)
	require.Equal(t, jobs[0].ID, first.ID)
	for _, job := range []*transfer.Job{first, second} {
		_, err := a.Store.ReceiveConfirmation(ctx, *sourcePairing, transfer.PeerJob(*job))
		require.NoError(t, err)
	}
	sourceFirst, err := a.Store.GetJob(ctx, first.ID)
	require.NoError(t, err)
	sourceSecond, err := a.Store.GetJob(ctx, second.ID)
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		sourceFirst.StagingReservation = transfer.MaxStagingBytes - sourceSecond.StagingReservation + 1
		return saveJobTx(tx, *sourceFirst)
	}))
	_, err = a.Service.Pause(ctx, a.Actor, first.ID, first.Review.Version)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		var status string
		if err := tx.Raw("SELECT status FROM teams WHERE id=?", teams[0]).Row().Scan(&status); err != nil {
			return err
		}
		require.Equal(t, "active", status)
		sourceFirst.StagingReservation--
		return saveJobTx(tx, *sourceFirst)
	}))
	paused, err := a.Service.Pause(ctx, a.Actor, first.ID, first.Review.Version)
	require.NoError(t, err)
	require.Equal(t, transfer.Snapshotting, paused.Phase)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		used, err := reservedStagingTx(tx, uuid.Nil)
		require.Equal(t, first.StagingReservation+second.StagingReservation, used)
		return err
	}))
}

func TestTeamTransferConcurrentReservationsAndCapacity(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	ctx := t.Context()
	teams := []uuid.UUID{}
	for index := range 4 {
		team, _ := a.team(t, fmt.Sprintf("reservation-%d", index))
		teams = append(teams, team)
	}
	first := confirmTransfer(t, a, b, teams[0])
	second := confirmTransfer(t, a, b, teams[1])
	var reserved int64
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error { var err error; reserved, err = reservedStagingTx(tx, uuid.Nil); return err }))
	require.Equal(t, first.StagingReservation+second.StagingReservation, reserved)
	choice, pairing := pairedTransfer(t, a, b, teams[2])
	source, err := a.Store.InspectSource(ctx, teams[2], "")
	require.NoError(t, err)
	config, err := b.Config(ctx)
	require.NoError(t, err)
	incoming, err := transfer.EstimatedStagingBytes(*source, config.Contract, false)
	require.NoError(t, err)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		first.StagingReservation = transfer.MaxStagingBytes - incoming - second.StagingReservation
		return saveJobTx(tx, *first)
	}))
	atLimit, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "capacity-boundary"})
	require.NoError(t, err)
	require.NotEqual(t, "blocked", atLimit.Status)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error { first.StagingReservation++; return saveJobTx(tx, *first) }))
	overLimit, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "capacity-boundary"})
	require.NoError(t, err)
	require.Equal(t, "blocked", overLimit.Status)
	found := false
	for _, finding := range overLimit.Findings {
		if finding.Code == "staging_capacity" {
			found = true
		}
	}
	require.True(t, found)
	fourthChoice, fourthPairing := pairedTransfer(t, a, b, teams[3])
	fourthSource, err := a.Store.InspectSource(ctx, teams[3], "")
	require.NoError(t, err)
	fourthReservation, err := transfer.EstimatedStagingBytes(*fourthSource, config.Contract, false)
	require.NoError(t, err)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		first.StagingReservation = transfer.MaxStagingBytes - second.StagingReservation - max(incoming, fourthReservation)
		return saveJobTx(tx, *first)
	}))
	reviews := []*transfer.Review{}
	for _, selection := range []struct {
		pairing uuid.UUID
		choice  string
	}{
		{pairing.Request.ID, choice.Reference}, {fourthPairing.Request.ID, fourthChoice.Reference},
	} {
		review, err := b.Service.Preview(ctx, b.Actor, selection.pairing, transfer.Selection{Choice: selection.choice, DestinationName: "concurrent-capacity-" + uuid.NewString()})
		require.NoError(t, err)
		require.NotEqual(t, "blocked", review.Status)
		reviews = append(reviews, review)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, review := range reviews {
		warnings := []string{}
		for _, finding := range review.Findings {
			if finding.Level == "warning" {
				warnings = append(warnings, finding.Code)
			}
		}
		confirmation := transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true, Warnings: warnings}
		go func(confirmation transfer.Confirmation) {
			ready.Done()
			<-start
			_, err := b.Service.Confirm(ctx, b.Actor, confirmation)
			results <- err
		}(confirmation)
	}
	ready.Wait()
	close(start)
	success, blocked := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if errors.Is(err, transfer.ErrBlocked) || errors.Is(err, transfer.ErrStale) {
			blocked++
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, 1, success)
	require.Equal(t, 1, blocked)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		used, err := reservedStagingTx(tx, uuid.Nil)
		require.LessOrEqual(t, used, transfer.MaxStagingBytes)
		return err
	}))
}
