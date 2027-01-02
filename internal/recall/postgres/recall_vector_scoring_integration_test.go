//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRecallVectorScoringUsesQueryAndBoundedSources(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	ctx := f.actor(2, "member")
	weak := f.evidence(t, 0, "alpha beta", nil)
	strong := f.evidence(t, 1, "alpha beta alpha beta", nil)
	f.evidence(t, 0, "alpha beta alpha beta alpha beta alpha beta", nil)
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE search_documents SET embedding='[0,1,0]'::vector WHERE team_id=?::uuid AND source_id=?::uuid`, f.team, weak.ID).Error
	}))
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "alpha beta", QueryEmbedding: []float32{1, 0, 0}}
	require.NoError(t, f.rls.WithTeamReadOnlyRepeatableTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		score := func(ids []string) ([]SearchHit, error) {
			return searchRecallExactVectorSources(ctx, tx, input, contract, 1, ids)
		}
		ordinary, err := score([]string{weak.ID})
		require.NoError(t, err)
		require.Len(t, ordinary, 1)
		augmented, err := score([]string{weak.ID, strong.ID})
		require.NoError(t, err)
		require.Len(t, augmented, 1)
		require.Equal(t, strong.ID, augmented[0].SourceID)
		empty, err := score([]string{})
		require.NoError(t, err)
		require.Empty(t, empty, "an empty bounded pool must never become an unrestricted search")
		return nil
	}))
}

func TestRecallVectorScoringKeepsSourceLookupsBounded(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	ctx := f.actor(2, "member")
	ids := []string{}
	allIDs := []string{}
	for index := range 96 {
		handle := f.evidence(t, index%2, fmt.Sprintf("Bounded scoring source %d", index), nil)
		allIDs = append(allIDs, handle.ID)
		if index < 60 {
			ids = append(ids, handle.ID)
		}
	}
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE search_documents SET embedding='[0,0,0]'::vector WHERE team_id=?::uuid AND source_id IN (?::uuid,?::uuid)`, f.team, allIDs[0], allIDs[95]).Error
	}))
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	capture := &recallQueryCapture{}
	db := newReadPerformanceCountedDB(f.app, &readPerformanceBenchmarkCounters{capture: capture})
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "bounded scoring", QueryEmbedding: []float32{1, 0, 0}}
	ordinary, err := f.search.ReadEvidenceCandidates(ctx, input, contract, 60)
	require.NoError(t, err)
	input.OrganizationEnabled = true
	organized, err := f.search.ReadEvidenceCandidates(ctx, input, contract, 60)
	require.NoError(t, err)
	require.Equal(t, ordinary.TextHits, organized.TextHits, "grouping happens after lexical ranking")
	require.Equal(t, ordinary.VectorHits, organized.VectorHits, "grouping happens after vector ranking")
	require.NoError(t, f.rls.WithTeamReadOnlyRepeatableTx(ctx, db, f.team, func(tx *gorm.DB) error {
		hits, err := searchRecallExactVectorSources(ctx, tx, input, contract, 60, ids)
		require.NoError(t, err)
		require.Len(t, hits, len(ids))
		statement := capture.Statements[len(capture.Statements)-1]
		var encoded []byte
		require.NoError(t, tx.Statement.ConnPool.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+statement.rawSQL, statement.rawArgs...).Scan(&encoded))
		type node struct {
			Relation string  `json:"Relation Name"`
			Rows     float64 `json:"Actual Rows"`
			Loops    float64 `json:"Actual Loops"`
			Plans    []node  `json:"Plans"`
		}
		var reports []struct{ Plan node }
		require.NoError(t, json.Unmarshal(encoded, &reports))
		require.Len(t, reports, 1)
		var sourceRows float64
		var visit func(node)
		visit = func(current node) {
			if current.Relation == "evidence_fragments" {
				sourceRows += current.Rows * current.Loops
			}
			for _, child := range current.Plans {
				visit(child)
			}
		}
		visit(reports[0].Plan)
		require.Equal(t, float64(len(ids)), sourceRows, "bounded scoring must not scan the team's fragments once per candidate")
		return nil
	}))
}
