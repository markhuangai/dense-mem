//go:build integration

package postgres

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/testfixture/pgplan"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTopicPG18AccessPaths(t *testing.T) {
	f := newOrganizationFixture(t)
	pgplan.Environment(t, f.admin)
	const dimensions = 1024
	active := ensureTopicQueryContract(t, f, dimensions, 100)
	require.Equal(t, string(domain.VectorIndexVectorHNSW), active.Strategy)
	vector := fixtureTopicVector(dimensions, 1, 0)

	old := testTopic("planner-lookup")
	old.Definition.Description = "rareplanner commonplanner"
	publishTopicQueryRecords(t, f, []topic.Record{old})
	insertTopicQueryVectors(t, f, active, []string{old.ID}, vector)
	require.NoError(t, f.admin.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid", f.team, f.space).Error)
	f.generation++
	for _, credential := range f.credentials {
		credential.TeamSharedSpaceGeneration = f.generation
	}

	other := maintenanceOtherTeam(t, f)
	stores := []*ontologyFixture{f, other}
	records := [][]topic.Record{
		seedTopicPlannerRecords(t, f, active, 256, 1),
		seedTopicPlannerRecords(t, other, active, 2048, 2),
	}
	require.NoError(t, f.admin.Exec("VACUUM ANALYZE topics,topic_embeddings,topic_record_heads,memory_spaces").Error)
	for _, relation := range []string{"topics", "topic_embeddings", "topic_record_heads"} {
		pgplan.LogRelationSize(t, f.admin, relation)
	}

	for index, fixture := range stores {
		seed := records[index]
		for _, role := range []struct {
			name   string
			db     *gorm.DB
			bypass bool
		}{{"app", f.app, false}, {"admin", f.admin, true}} {
			for _, mode := range pgplan.CacheModes {
				t.Run(fmt.Sprintf("%d/%s/%s", len(seed), role.name, mode), func(t *testing.T) {
					recorder := pgplan.NewRecorder()
					store := NewStore(role.db.Session(&gorm.Session{Logger: recorder}), f.rls)
					require.NoError(t, store.withScope(fixture.actor(0, "manager"), fixture.team, true, func(tx *gorm.DB, fence scope) error {
						pgplan.Configure(t, tx, role.bypass, mode)
						measureTopicPlannerScope(t, tx, store, fence, recorder, active, seed, vector)
						return nil
					}))
				})
			}
		}
	}
}

func seedTopicPlannerRecords(t *testing.T, f *ontologyFixture, active assignmentSearchContract, count, prefix int) []topic.Record {
	t.Helper()
	records := make([]topic.Record, count)
	for index := range records {
		key := fmt.Sprintf("planner-topic-%04d", index)
		if index == 0 {
			key = "planner-lookup"
		}
		record := testTopic(key)
		record.ID = fmt.Sprintf("10000000-0000-400%d-8000-%012d", prefix, index+1)
		switch {
		case index == 0:
			record.Definition.Description = "rareplanner commonplanner"
		case index%8 == 0:
			record.Definition.Description = "commonplanner"
		default:
			record.Definition.Description = "fillerplanner"
		}
		records[index] = record
	}
	publishTopicQueryRecords(t, f, records)
	// All distances to [1,0,...] are distinct within a team and increase with the fixture ordinal.
	inserted := f.admin.Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,
		embedding_contract_id,embedding_dimensions,embedding)
		SELECT t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.definition_version,?::uuid,?,
		  ('[1,' || (1 + source.ordinal/1000.0)::text || repeat(',0', ?::int - 2) || ']')::vector
		FROM unnest(?::uuid[]) WITH ORDINALITY AS source(id,ordinal)
		JOIN topics AS t ON t.topic_id=source.id
		WHERE t.team_id=?::uuid AND t.shared_space_id=?::uuid AND t.space_generation=?`,
		active.ID, active.Dimensions, active.Dimensions, pq.Array(topicRecordIDs(records)), f.team, f.space, f.generation)
	require.NoError(t, inserted.Error)
	require.EqualValues(t, count, inserted.RowsAffected)
	return records
}

func measureTopicPlannerScope(t *testing.T, tx *gorm.DB, store *Store, fence scope, recorder *pgplan.Recorder, active assignmentSearchContract, seed []topic.Record, vector string) {
	t.Helper()
	recorder.Statements = nil
	heads, err := loadHeads(tx, fence, nil, []string{seed[0].Definition.Key})
	require.NoError(t, err)
	require.Len(t, heads, 1)
	require.Contains(t, heads, seed[0].ID)
	names := recorder.One(t, "head.names &&")
	namePlans := pgplan.Explain(t, tx, names, 4)
	warm := []float64{namePlans[1].ExecutionTime, namePlans[2].ExecutionTime, namePlans[3].ExecutionTime}
	slices.Sort(warm)
	t.Logf("pg18_names live_rows=%d first_ms=%.4f warm_median_ms=%.4f", len(seed), namePlans[0].ExecutionTime, warm[1])
	for index, plan := range namePlans {
		pgplan.Log(t, fmt.Sprintf("head_names_sample_%d", index+1), plan)
	}

	for _, term := range []string{"rareplanner", "commonplanner"} {
		recorder.Statements = nil
		ids, _, err := store.assignmentLexicalCandidates(tx, fence, active.ID, term, make(map[string]topic.RecordView))
		require.NoError(t, err)
		expected := []string{seed[0].ID}
		if term == "commonplanner" {
			for index := 8; index < len(seed) && len(expected) < assignment.MaxTopics; index += 8 {
				expected = append(expected, seed[index].ID)
			}
		}
		require.Equal(t, expected, ids)
		stmt := recorder.One(t, "current.search_tsv @@")
		pgplan.Log(t, term, pgplan.Explain(t, tx, stmt, 1)[0])
	}

	recorder.Statements = nil
	ann, err := store.assignmentVectorCandidates(tx, fence, active, vector)
	require.NoError(t, err)
	require.NotEmpty(t, ann)
	require.Subset(t, topicRecordIDs(seed), ann)
	require.Equal(t, rerankTopicFixtureIDs(t, tx, fence, active.ID, vector, ann), ann)
	annStmt := recorder.One(t, "WITH nearest AS MATERIALIZED")
	pgplan.Log(t, "topic_ann_default", pgplan.Explain(t, tx, annStmt, 1)[0])
	exactContract := active
	exactContract.Strategy = string(domain.VectorIndexExact)
	recorder.Statements = nil
	exact, err := store.assignmentVectorCandidates(tx, fence, exactContract, vector)
	require.NoError(t, err)
	require.Equal(t, topicRecordIDs(seed[:assignment.MaxTopics]), exact)
	pgplan.Log(t, "topic_exact_default", pgplan.Explain(t, tx, recorder.One(t, "WITH nearest AS MATERIALIZED"), 1)[0])
	pgplan.CompareOrder(t, "topic", exact, ann)

	strict := annStmt
	strict.SQL = strings.Replace(strict.SQL, "e.embedding IS NOT NULL", fmt.Sprintf("vector_dims(e.embedding) = %d", active.Dimensions), 1)
	require.NotEqual(t, annStmt.SQL, strict.SQL)
	pgplan.Log(t, "topic_ann_strict_default_costs", pgplan.Explain(t, tx, strict, 1)[0])
	require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
	pgplan.Log(t, "topic_ann_sort_off", pgplan.Explain(t, tx, annStmt, 1)[0])
	pgplan.Log(t, "topic_ann_strict_sort_off", pgplan.Explain(t, tx, strict, 1)[0])
}
