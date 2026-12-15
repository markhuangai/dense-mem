//go:build integration

package postgres

import (
	"context"
	"fmt"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEvidenceConflictRecallBoundsCaseHydration(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "evidence-conflict-recall-bound", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "evidence-conflict-recall-bound-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "evidence-conflict-recall-bound-owner")
	spaceID, generation := duplicateTeamSharedSpace(t, adminDB, rls, teamID)
	repo := newRecallKnowledgeConflictFixtureStore(appDB, rls)

	sharedContent := "The bounded recall citation is shared across cases."
	var sharedEvidenceID string
	for index := 0; index < EvidenceConflictMaxResults+1; index++ {
		input := citedEvidenceRememberInput(
			teamID,
			ownerID,
			fmt.Sprintf("evidence-conflict-recall-bound-%d", index),
			sharedContent,
			fmt.Sprintf("The opposing citation is case %d.", index),
			spaceID,
			generation,
		)
		commitCitedEvidenceFixture(t, ctx, repo, input)
		if index == 0 {
			sharedEvidenceID = input.Evidence[0].FragmentID
		}
	}

	var expectedIDs []string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT conflict_id::text
			FROM evidence_conflict_cases
			WHERE team_id = ?::uuid
			ORDER BY updated_at DESC, conflict_id DESC
			LIMIT ?
		`, teamID, EvidenceConflictMaxResults).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var conflictID string
			if err := rows.Scan(&conflictID); err != nil {
				return err
			}
			expectedIDs = append(expectedIDs, conflictID)
		}
		return rows.Err()
	}))

	var records []EvidenceConflictCaseRecord
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		loaded, err := loadRecallEvidenceConflictRecords(ctx, tx, RecallEvidenceInput{
			TeamID: teamID, SpaceID: spaceID, SpaceKind: "team_shared",
		}, []RecallEvidenceHit{{EvidenceID: sharedEvidenceID}})
		if err != nil {
			return err
		}
		records = loaded
		return nil
	}))
	require.Len(t, records, EvidenceConflictMaxResults)
	actualIDs := make([]string, 0, len(records))
	for _, record := range records {
		actualIDs = append(actualIDs, record.ConflictID)
	}
	require.Equal(t, expectedIDs, actualIDs)
}

func TestEvidenceConflictRecallHistoricalOrderPrecedesCandidateLimit(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "evidence-conflict-recall-historical-order", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "evidence-conflict-recall-historical-order-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "evidence-conflict-recall-historical-order-owner")
	spaceID, generation := duplicateTeamSharedSpace(t, adminDB, rls, teamID)
	repo := newRecallKnowledgeConflictFixtureStore(appDB, rls)

	const totalCases = evidenceConflictRecallCandidateLimit + 1
	const postKnownAtUpdates = evidenceConflictRecallCandidateLimit - EvidenceConflictMaxResults + 1
	sharedContent := "Historical candidate ordering must remain stable."
	var sharedEvidenceID string
	for index := 0; index < totalCases; index++ {
		input := citedEvidenceRememberInput(
			teamID,
			ownerID,
			fmt.Sprintf("evidence-conflict-recall-historical-order-%d", index),
			sharedContent,
			fmt.Sprintf("Historical opposing citation %d.", index),
			spaceID,
			generation,
		)
		commitCitedEvidenceFixture(t, ctx, repo, input)
		if index == 0 {
			sharedEvidenceID = input.Evidence[0].FragmentID
		}
	}
	knownAt := time.Now().UTC()

	var caseIDs []string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT conflict_id::text
			FROM evidence_conflict_cases
			WHERE team_id = ?::uuid
			ORDER BY created_at, conflict_id
		`, teamID).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var conflictID string
			if err := rows.Scan(&conflictID); err != nil {
				return err
			}
			caseIDs = append(caseIDs, conflictID)
		}
		return rows.Err()
	}))
	require.Len(t, caseIDs, totalCases)
	expectedIDs := append([]string(nil), caseIDs[totalCases-EvidenceConflictMaxResults:]...)
	for left, right := 0, len(expectedIDs)-1; left < right; left, right = left+1, right-1 {
		expectedIDs[left], expectedIDs[right] = expectedIDs[right], expectedIDs[left]
	}

	for index := 0; index < postKnownAtUpdates; index++ {
		_, err := repo.ResolveEvidenceConflict(ctx, EvidenceConflictResolutionInput{
			TeamID: teamID, ConflictID: caseIDs[index], ExpectedVersion: 1,
			Decision: "resolve", Reason: "historical ordering regression", ActorKind: "control", ActorID: "integration-test",
		})
		require.NoError(t, err)
	}

	var records []EvidenceConflictCaseRecord
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		loaded, err := loadRecallEvidenceConflictRecords(ctx, tx, RecallEvidenceInput{
			TeamID: teamID, SpaceID: spaceID, SpaceKind: "team_shared", KnownAt: &knownAt,
		}, []RecallEvidenceHit{{EvidenceID: sharedEvidenceID}})
		if err != nil {
			return err
		}
		records = loaded
		return nil
	}))
	require.Len(t, records, EvidenceConflictMaxResults)
	actualIDs := make([]string, 0, len(records))
	for _, record := range records {
		actualIDs = append(actualIDs, record.ConflictID)
	}
	require.Equal(t, expectedIDs, actualIDs)
}

func TestEvidenceConflictHistoricalEventHydrationIsBounded(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "evidence-conflict-historical-events", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "evidence-conflict-historical-events-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "evidence-conflict-historical-events-owner")
	spaceID, generation := duplicateTeamSharedSpace(t, adminDB, rls, teamID)
	repo := newRecallKnowledgeConflictFixtureStore(appDB, rls)

	input := citedEvidenceRememberInput(teamID, ownerID, "evidence-conflict-historical-events", "Historical event one.", "Historical event two.", spaceID, generation)
	commitCitedEvidenceFixture(t, ctx, repo, input)
	conflictID := conflictIDForTest(t, adminDB, rls, teamID)
	resolved, err := repo.ResolveEvidenceConflict(ctx, EvidenceConflictResolutionInput{
		TeamID: teamID, ConflictID: conflictID, ExpectedVersion: 1,
		Decision: "resolve", Reason: "historical event hydration regression", ActorKind: "control", ActorID: "integration-test",
	})
	require.NoError(t, err)
	require.Equal(t, "resolved", resolved.Status)
	const extraEvents = 1000
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO evidence_conflict_events (
				team_id, conflict_event_id, conflict_id, space_id, space_generation, ordinal,
				action, status_after, case_version, actor_kind, actor_id, citation_snapshot, created_at
			)
			SELECT conflict.team_id, gen_random_uuid(), conflict.conflict_id, conflict.space_id, conflict.space_generation,
			       series.ordinal, 'recited', conflict.status, conflict.version, 'profile', ?, '[]'::jsonb, clock_timestamp()
			FROM evidence_conflict_cases AS conflict
			CROSS JOIN generate_series(3, ?::bigint) AS series(ordinal)
			WHERE conflict.team_id = ?::uuid AND conflict.conflict_id = ?::uuid
		`, ownerID, extraEvents+2, teamID, conflictID).Error
	}))
	knownAt := time.Now().UTC().Add(time.Minute)
	var events []EvidenceConflictEventRecord
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		loaded, err := loadEvidenceConflictEventsAt(ctx, tx, teamID, conflictID, &knownAt)
		if err != nil {
			return err
		}
		events = loaded
		return nil
	}))
	require.Len(t, events, 2, "historical hydration should retain only bounded state events")
	require.EqualValues(t, 2, events[0].Ordinal)
	require.EqualValues(t, extraEvents+2, events[1].Ordinal)
	var historical *EvidenceConflictCaseRecord
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		loaded, err := loadRecallEvidenceConflictCase(ctx, tx, teamID, conflictID, &knownAt)
		if err != nil {
			return err
		}
		historical = loaded
		return nil
	}))
	require.Equal(t, "resolved", historical.Status)
	require.Equal(t, 2, historical.Version)
	require.Equal(t, "historical event hydration regression", historical.ResolutionReason)
}

func TestEvidenceConflictRecallFiltersHistoricalIneligibleBeforeCandidateLimit(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "evidence-conflict-recall-historical-filter", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "evidence-conflict-recall-historical-filter-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "evidence-conflict-recall-historical-filter-owner")
	spaceID, generation := duplicateTeamSharedSpace(t, adminDB, rls, teamID)
	repo := newRecallKnowledgeConflictFixtureStore(appDB, rls)

	input := citedEvidenceRememberInput(teamID, ownerID, "evidence-conflict-recall-historical-filter", "Historical filter evidence one.", "Historical filter evidence two.", spaceID, generation)
	commitCitedEvidenceFixture(t, ctx, repo, input)
	conflictID := conflictIDForTest(t, adminDB, rls, teamID)
	detail, err := repo.GetEvidenceConflict(ctx, EvidenceConflictGetInput{TeamID: teamID, ConflictID: conflictID, EventLimit: 10})
	require.NoError(t, err)
	require.Len(t, detail.Conflict.Positions, 2)
	base := time.Now().UTC().Add(time.Minute)
	createdAt := base.Add(-time.Hour)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for index := 0; index < evidenceConflictRecallCandidateLimit; index++ {
			candidateID := uuid.NewString()
			if err := tx.Exec(`
				INSERT INTO evidence_conflict_cases (
					team_id, conflict_id, space_id, space_generation, case_key, status, version, resolved_at, resolution_reason, created_at, updated_at
				) VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, 'dismissed', 2, ?, 'historical filter fixture', ?, ?)
			`, teamID, candidateID, spaceID, generation, fmt.Sprintf("historical-filter-%d", index), base, createdAt, base).Error; err != nil {
				return err
			}
			for positionIndex, position := range detail.Conflict.Positions {
				if err := tx.Exec(`
					INSERT INTO evidence_conflict_positions (
						team_id, conflict_id, space_id, space_generation, position_id, position_key,
						canonical_evidence_id, canonical_owner_profile_id, occurrence_id, occurrence_owner_profile_id,
						quote, span_start, span_end, authority, submitted, created_at
					) VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?::uuid, ?, ?::uuid, ?::uuid, ?::uuid, ?::uuid, ?, ?, ?, ?, ?, ?)
				`, teamID, candidateID, spaceID, generation, uuid.NewString(), fmt.Sprintf("historical-filter-position-%d", positionIndex),
					position.CanonicalEvidenceID, position.CanonicalOwnerProfileID, position.OccurrenceID, position.OccurrenceOwnerProfileID,
					position.Quote, position.SpanStart, position.SpanEnd, position.Authority, position.Submitted, createdAt).Error; err != nil {
					return err
				}
			}
			for ordinal, event := range []struct {
				action, status string
				version        int
				createdAt      time.Time
			}{
				{action: "opened", status: "open", version: 1, createdAt: createdAt},
				{action: "dismissed", status: "dismissed", version: 2, createdAt: base},
			} {
				if err := tx.Exec(`
					INSERT INTO evidence_conflict_events (
						team_id, conflict_event_id, conflict_id, space_id, space_generation, ordinal,
						action, status_after, case_version, actor_kind, actor_id, reason, citation_snapshot, created_at
					) VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, ?, ?, ?, ?, ?, 'profile', ?, 'historical filter fixture', '[]'::jsonb, ?)
				`, teamID, uuid.NewString(), candidateID, spaceID, generation, ordinal+1, event.action, event.status, event.version, ownerID, event.createdAt).Error; err != nil {
					return err
				}
			}
		}
		return nil
	}))
	knownAt := base.Add(time.Minute)
	var records []EvidenceConflictCaseRecord
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		loaded, err := loadRecallEvidenceConflictRecords(ctx, tx, RecallEvidenceInput{
			TeamID: teamID, SpaceID: spaceID, SpaceKind: "team_shared", KnownAt: &knownAt,
		}, []RecallEvidenceHit{{EvidenceID: input.Evidence[0].FragmentID}})
		if err != nil {
			return err
		}
		records = loaded
		return nil
	}))
	require.Len(t, records, 1)
	require.Equal(t, conflictID, records[0].ConflictID)
	require.Equal(t, "open", records[0].Status)
}

func TestEvidenceConflictRecallRequiresEveryPositionToRemainEligible(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "evidence-conflict-recall-eligibility", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "evidence-conflict-recall-eligibility-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "evidence-conflict-recall-eligibility-owner")
	spaceID, generation := duplicateTeamSharedSpace(t, adminDB, rls, teamID)
	ledger := knowledgepostgres.NewStore(appDB, rls)

	input := citedEvidenceRememberInput(teamID, ownerID, "evidence-conflict-recall-eligibility", "Alice approved the change.", "Alice rejected the change.", spaceID, generation)
	commitCitedEvidenceFixture(t, ctx, ledger, input)
	validAt := serverBoundary(t, adminDB)
	before, err := newSearchFixtureStore(appDB, rls).RecallEvidence(ctx, RecallEvidenceInput{TeamID: teamID, Query: "approved", Limit: 10})
	require.NoError(t, err)
	require.Len(t, before.EvidenceConflicts, 1)

	_, err = ledger.RetractEvidence(ctx, RetractEvidenceInput{
		TeamID: teamID, OwnerProfileID: ownerID, EvidenceIDs: []string{input.Evidence[1].FragmentID},
		Reason: "opposing citation is no longer eligible", IdempotencyKey: "evidence-conflict-recall-eligibility-retract",
		RequestHash: sha256Hex("evidence-conflict-recall-eligibility-retract"),
	})
	require.NoError(t, err)
	after, err := newSearchFixtureStore(appDB, rls).RecallEvidence(ctx, RecallEvidenceInput{TeamID: teamID, Query: "approved", Limit: 10})
	require.NoError(t, err)
	require.Empty(t, after.EvidenceConflicts)
	historical, err := newSearchFixtureStore(appDB, rls).RecallEvidence(ctx, RecallEvidenceInput{TeamID: teamID, Query: "approved", ValidAt: &validAt, Limit: 10})
	require.NoError(t, err)
	require.Len(t, historical.EvidenceConflicts, 1, "valid_at before the retraction should retain the cited conflict")
}

func measureConflictTimes(t *testing.T, f *recallOntologyFixture, submitted knowledgepostgres.SynchronousRememberCommitInput, original EvidenceConflictCaseRecord) {
	approved, rejected := submitted.Evidence[0].FragmentID, submitted.Evidence[1].FragmentID
	owner, reader := f.actor(0, "member"), f.actor(2, "member")
	outside, foreign, space := historyReader(t, f)
	before := serverBoundary(t, f.admin)
	probe := func(query string, valid, known *time.Time) RecallEvidenceInput {
		return RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: query, MetadataFilter: map[string]string{"decision": query}, Limit: 10, KnownAt: known, ValidAt: valid}
	}
	for _, query := range []string{"approved", "rejected"} {
		current, err := f.search.RecallEvidence(reader, probe(query, nil, nil))
		require.NoError(t, err)
		require.Len(t, current.Results, 1)
		require.Len(t, current.EvidenceConflicts, 1)
		foreignInput := probe(query, nil, nil)
		foreignInput.TeamID = foreign
		foreignInput.SpaceID = space
		denied, err := f.search.RecallEvidence(outside, foreignInput)
		require.NoError(t, err)
		require.Empty(t, denied.Results)
		require.Empty(t, denied.EvidenceConflicts)
	}
	_, err := f.knowledge.RetractEvidence(owner, RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{rejected}, Reason: "time matrix withdrawal", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("time matrix")})
	require.NoError(t, err)
	var transition time.Time
	require.NoError(t, f.admin.Raw("SELECT created_at FROM evidence_lifecycle_events WHERE team_id=?::uuid AND target_fragment_id=?::uuid AND action='retract'", f.team, rejected).Row().Scan(&transition))
	after := serverBoundary(t, f.admin)
	require.True(t, before.Before(transition))
	require.False(t, after.Before(transition))
	for _, tc := range []struct {
		name         string
		valid, known *time.Time
	}{
		{"current", nil, nil}, {"valid-before", &before, nil}, {"valid-after", &after, nil}, {"known-before", nil, &before}, {"known-at", nil, &transition}, {"known-after", nil, &after}, {"both-before", &before, &before}, {"both-after", &after, &after}, {"valid-earlier", &before, &after}, {"known-earlier", &after, &before},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var direct, opposing bool
			for _, query := range []string{"approved", "rejected"} {
				input := probe(query, tc.valid, tc.known)
				result, err := f.search.RecallEvidence(reader, input)
				require.NoError(t, err)
				require.LessOrEqual(t, len(result.Results), 1)
				require.LessOrEqual(t, len(result.EvidenceConflicts), 1)
				if query == "approved" {
					require.Len(t, result.Results, 1)
					require.Equal(t, approved, result.Results[0].EvidenceID)
					opposing = len(result.EvidenceConflicts) > 0
				} else {
					direct = len(result.Results) > 0
					if direct {
						require.Equal(t, rejected, result.Results[0].EvidenceID)
					}
				}
				for _, c := range result.EvidenceConflicts {
					require.Equal(t, original.ConflictID, c.ConflictID)
					require.Equal(t, f.team, c.TeamID)
					require.Equal(t, f.space, c.SpaceID)
					require.Equal(t, f.generation, c.SpaceGeneration)
					require.Equal(t, original.Status, c.Status)
					require.Equal(t, original.Version, c.Version)
					var ids []string
					for _, p := range c.Positions {
						ids = append(ids, p.CanonicalEvidenceID)
						if tc.known != nil {
							require.False(t, p.CreatedAt.After(*tc.known))
						}
					}
					require.ElementsMatch(t, []string{approved, rejected}, ids)
				}
				t.Logf("query=%s direct=%d conflict=%d projection=%s", query, len(result.Results), len(result.EvidenceConflicts), result.SearchState)
			}
			if tc.known != nil || tc.valid == nil {
				eligible := tc.known != nil && tc.known.Before(transition)
				require.Equal(t, eligible, direct)
				require.Equal(t, eligible, opposing)
			} else if tc.valid.Before(transition) {
				require.True(t, opposing)
			}
			t.Logf("retracted_direct=%t opposing=%t divergent=%t valid_only=%t", direct, opposing, direct != opposing, tc.known == nil && tc.valid != nil)
		})
	}
	_, err = f.knowledge.AppendSecurityEvent(owner, knowledgepostgres.SecurityEventInput{TeamID: f.team, OwnerProfileID: f.owners[0], FragmentID: approved, IngestID: submitted.IngestID, SecurityEventDraft: knowledgepostgres.SecurityEventDraft{EventKind: "deterministic_scan", Decision: "quarantine", Reason: "historical visibility control"}})
	require.NoError(t, err)
	for _, query := range []string{"approved", "rejected"} {
		result, err := f.search.RecallEvidence(reader, probe(query, nil, &before))
		require.NoError(t, err)
		require.Empty(t, result.EvidenceConflicts)
		if query == "approved" {
			require.Empty(t, result.Results)
		}
	}
}
