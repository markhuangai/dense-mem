//go:build integration

package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var topicPlanCacheModes = []string{"force_custom_plan", "force_generic_plan"}

func TestTopicAssignmentVectorQueryPlans(t *testing.T) {
	for _, tier := range []struct {
		strategy   domain.VectorIndexStrategy
		dimensions int
	}{
		{domain.VectorIndexVectorHNSW, 3},
		{domain.VectorIndexHalfvecHNSW, 2001},
		{domain.VectorIndexBinaryHNSW, 4001},
	} {
		t.Run(string(tier.strategy), func(t *testing.T) {
			f := newOrganizationFixture(t)
			active := ensureTopicQueryContract(t, f, tier.dimensions, assignment.MaxTopics)
			require.Equal(t, string(tier.strategy), active.Strategy)
			queryVector := fixtureTopicVector(tier.dimensions, 1, 0)
			var cutoff []topic.Record
			for offset := range assignment.MaxTopics + 1 {
				record := testTopic(fmt.Sprintf("cutoff-%02d", offset))
				record.ID = fmt.Sprintf("10000000-0000-4000-8000-%012d", assignment.MaxTopics+1-offset)
				cutoff = append(cutoff, record)
			}
			publishTopicQueryRecords(t, f, cutoff)
			for offset, record := range cutoff {
				insertTopicQueryVectors(t, f, active, []string{record.ID}, fixtureTopicVector(tier.dimensions, 1, 1+float64(offset)/65536))
			}
			other := maintenanceOtherTeam(t, f)
			foreign := testTopic("cutoff-foreign")
			publishTopicQueryRecords(t, other, []topic.Record{foreign})
			insertTopicQueryVectors(t, other, active, []string{foreign.ID}, queryVector)
			sourceScope := topicAssignmentScope(f)
			require.NoError(t, f.store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
				views, stats, err := f.store.assignmentCandidatesWithVector(tx, fence, assignment.Slice{}, nil, active.ID, queryVector)
				require.NoError(t, err)
				require.Zero(t, stats.FullTextCount)
				require.Equal(t, assignment.MaxTopics, stats.VectorCount)
				var ids []string
				for _, view := range views {
					require.True(t, view.Current)
					ids = append(ids, view.ID)
				}
				require.Len(t, ids, assignment.MaxTopics)
				require.Len(t, slices.Compact(slices.Sorted(slices.Values(ids))), assignment.MaxTopics)
				require.Subset(t, topicRecordIDs(cutoff), ids)
				ordered := rerankTopicFixtureIDs(t, tx, fence, active.ID, queryVector, ids)
				require.Equal(t, ordered, ids)
				baseline := baselineTopicCutoff(t, tx, fence, active, queryVector)
				overlap := 0
				for _, id := range ids {
					if slices.Contains(baseline, id) {
						overlap++
					}
				}
				t.Logf("eligible cutoff overlap with pre-change %s shortlist: %d/%d", tier.strategy, overlap, assignment.MaxTopics)
				return nil
			}))

			if tier.strategy == domain.VectorIndexVectorHNSW {
				tie := cutoff[assignment.MaxTopics-1:]
				vector := fixtureTopicVector(tier.dimensions, 1, 2)
				require.NoError(t, f.admin.Exec(`UPDATE topic_embeddings SET embedding=?::vector
					WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
					AND topic_id=ANY(?::uuid[]) AND embedding_contract_id=?::uuid`,
					vector, f.team, f.space, f.generation, pq.Array(topicRecordIDs(tie)), active.ID).Error)
				require.NoError(t, f.store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
					exact := active
					exact.Strategy = string(domain.VectorIndexExact)
					ids, err := f.store.assignmentVectorCandidates(tx, fence, exact, queryVector)
					require.NoError(t, err)
					require.Equal(t, baselineTopicCutoff(t, tx, fence, exact, queryVector), ids)
					require.Len(t, ids, assignment.MaxTopics)
					require.Equal(t, tie[1].ID, ids[assignment.MaxTopics-1])
					require.NotContains(t, ids, tie[0].ID)
					return nil
				}))
			}

			bulk := make([]topic.Record, 200)
			for offset := range bulk {
				bulk[offset] = testTopic(fmt.Sprintf("vector-bulk-%04d", offset))
			}
			publishTopicQueryRecords(t, f, bulk)
			insertTopicQueryVectors(t, f, active, topicRecordIDs(bulk), fixtureTopicVector(tier.dimensions, 0, 1))
			require.NoError(t, f.admin.Exec(`VACUUM ANALYZE topics,topic_embeddings`).Error)

			recorder := &topicSQLRecorder{Interface: logger.Discard}
			store := NewStore(f.app.Session(&gorm.Session{Logger: recorder}), f.rls)
			for _, mode := range topicPlanCacheModes {
				t.Run(mode, func(t *testing.T) {
					require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
						setTopicPlanCacheMode(t, tx, mode)
						recorder.statements = nil
						ids, err := store.assignmentVectorCandidates(tx, fence, active, queryVector)
						require.NoError(t, err)
						require.Len(t, ids, assignment.MaxTopics)
						statement := recorder.one(t, "WITH nearest AS MATERIALIZED")
						nearest, _, found := strings.Cut(statement.query, ") SELECT topic_id::text FROM nearest")
						require.True(t, found)
						require.Contains(t, nearest, fmt.Sprintf("e.embedding_contract_id=%s::uuid AND e.embedding_dimensions=%d", pq.QuoteLiteral(active.ID), active.Dimensions))
						_, order, found := strings.Cut(nearest, "ORDER BY ")
						require.True(t, found)
						require.NotContains(t, order, ",")
						plan := explainTopicStatement(t, tx, statement)
						require.True(t, plan.any(func(node topicExplainNode) bool {
							return node.Subplan == "CTE nearest" && node.Type == "Limit" && node.Actual == assignment.MaxTopics
						}), "nearest plan: %+v", plan)

						recorder.statements = nil
						wider := active
						wider.CandidateLimit = 1000
						ids, err = store.assignmentVectorCandidates(tx, fence, wider, queryVector)
						require.NoError(t, err)
						require.Len(t, ids, assignment.MaxTopics)
						require.Contains(t, recorder.one(t, "WITH nearest AS MATERIALIZED").query, "LIMIT 200")
						hydrated := recorder.one(t, "WITH matched AS MATERIALIZED")
						require.Len(t, *(hydrated.args[3].(*pq.StringArray)), assignment.MaxTopics)
						return nil
					}))
				})
			}

			require.NoError(t, f.admin.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error)
			input := assignment.Slice{Embedding: make([]float32, tier.dimensions), EmbeddingContractID: active.ID, SearchIndexGenerationID: active.GenerationID}
			input.Embedding[0] = 1
			_, err := store.ReadAssignmentCandidates(t.Context(), sourceScope, input)
			require.ErrorIs(t, err, assignment.ErrStale)
			sourceScope.Generation++
			result, err := store.ReadAssignmentCandidates(t.Context(), sourceScope, input)
			require.NoError(t, err)
			require.Empty(t, result.Topics)
			require.Zero(t, result.VectorCount)
		})
	}
}

func TestTopicAssignmentHeadAndLockQueryPlans(t *testing.T) {
	f := newOrganizationFixture(t)
	support := f.organizationEvidence(t, 0, "Evidence supporting the planner fixture.", nil)
	dependency := f.source(t, support)
	leaves := make([]topic.Record, topic.MaxDependencyRecords+1)
	for offset := range leaves {
		leaf := testTopic(fmt.Sprintf("plannerleaf%04d", offset))
		leaf.Definition.Description = "lexicaloverbound"
		leaf.Sources = []topic.SourceDependency{dependency}
		leaves[offset] = leaf
	}
	selected := testTopic("planner-selected")
	selected.Definition.Aliases = []string{"planner-alias"}
	retired := testTopic("planner-retired")
	publishTopicQueryRecords(t, f, append(slices.Clone(leaves), selected, retired))
	retiredView, err := f.store.GetRecord(t.Context(), f.team, retired.ID, 0)
	require.NoError(t, err)
	retiredView.Retired = true
	revalidationPublish(t, f, topic.Change{ExpectedVersion: 1, Record: retiredView.Record})

	other := maintenanceOtherTeam(t, f)
	foreign := testTopic("planner-selected")
	foreign.Definition.Aliases = []string{"planner-alias"}
	publishTopicQueryRecords(t, other, []topic.Record{foreign})
	duplicate := testTopic("planner-alias")
	err = revalidationPublishChanges(f, topic.Change{Record: duplicate})
	require.ErrorContains(t, err, "definition name or alias collision")
	selected.Definition.Label = "Renamed Planner Topic"
	revalidationPublish(t, f, topic.Change{ExpectedVersion: 1, Record: selected})
	revision, err := f.store.GetRecord(t.Context(), f.team, selected.ID, 1)
	require.NoError(t, err)
	require.False(t, revision.Current)
	require.Equal(t, "historical_revision", revision.StaleReason)

	var roots []topic.Record
	for group, part := range [][]topic.Record{leaves[:len(leaves)/2], leaves[len(leaves)/2:]} {
		root := testTopic(fmt.Sprintf("planner-root-%d", group))
		var branches []topic.Record
		for batch := range slices.Chunk(part, topic.MaxMembers) {
			branch := testTopic(fmt.Sprintf("%s-branch-%d", root.Definition.Key, len(branches)))
			for _, leaf := range batch {
				branch.Dependencies = append(branch.Dependencies, topic.RevisionRef{ID: leaf.ID, Version: 1})
			}
			branches = append(branches, branch)
			root.Dependencies = append(root.Dependencies, topic.RevisionRef{ID: branch.ID, Version: 1})
		}
		for batch := range slices.Chunk(branches, topic.MaxPublicationDependencies/topic.MaxMembers) {
			publishTopicQueryRecords(t, f, batch)
		}
		publishTopicQueryRecords(t, f, []topic.Record{root})
		view, err := f.store.GetRecord(t.Context(), f.team, root.ID, 0)
		require.NoError(t, err)
		require.True(t, view.Current)
		roots = append(roots, view.Record)
	}
	require.NoError(t, f.admin.Exec(`VACUUM ANALYZE topic_record_heads,topic_record_revisions,topic_revision_payloads,topics`).Error)
	recorder := &topicSQLRecorder{Interface: logger.Discard}
	db := f.app.Session(&gorm.Session{Logger: recorder})
	store := NewStore(db, f.rls)
	for _, mode := range topicPlanCacheModes {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
				setTopicPlanCacheMode(t, tx, mode)
				recorder.statements = nil
				heads, err := loadHeads(tx, fence, nil, nil)
				require.NoError(t, err)
				require.Empty(t, heads)
				require.Empty(t, recorder.statements)
				for _, test := range []struct {
					ids, names []string
				}{
					{ids: []string{selected.ID}},
					{names: []string{"planner-alias"}},
					{ids: []string{selected.ID, foreign.ID}, names: []string{"planner-alias"}},
				} {
					recorder.statements = nil
					heads, err = loadHeads(tx, fence, test.ids, test.names)
					require.NoError(t, err)
					require.Len(t, heads, 1)
					require.EqualValues(t, 2, heads[selected.ID].Version)
					statement := recorder.one(t, "WITH matched AS MATERIALIZED")
					require.Contains(t, statement.query, "record.kind=matched.kind LIMIT 1")
					plan := explainTopicStatement(t, tx, statement)
					if len(test.names) == 0 {
						require.True(t, plan.usesIndex("topic_record_heads_pkey"), "head PK plan: %+v", plan)
					} else {
						require.Contains(t, statement.query, "head.kind='topic' AND NOT head.retired AND head.names &&")
					}
					require.True(t, plan.any(func(node topicExplainNode) bool {
						return node.Relation == "topic_revision_payloads" && node.Index != "" && node.ActualLoops > 0
					}), "head payload plan: %+v", plan)
					if len(test.ids) > 0 && len(test.names) > 0 {
						require.True(t, plan.deduplicates(), "head union plan: %+v", plan)
					}
				}
				return nil
			}))

			require.NoError(t, f.rls.WithTeamTx(t.Context(), db, f.team, func(tx *gorm.DB) error {
				setTopicPlanCacheMode(t, tx, mode)
				recorder.statements = nil
				items := []assignment.Publication{{Outcome: assignment.Outcome{Unchanged: true}}}
				require.NoError(t, store.PublishAssignmentsTx(t.Context(), tx, topicAssignmentScope(f), items))
				require.Empty(t, recorder.matching("FOR SHARE OF target"))
				return nil
			}))
			for _, proposals := range [][]assignment.Proposal{nil, {{Label: "planner-alias"}}} {
				require.NoError(t, f.rls.WithTeamTx(t.Context(), db, f.team, func(tx *gorm.DB) error {
					setTopicPlanCacheMode(t, tx, mode)
					recorder.statements = nil
					items := []assignment.Publication{{EvidenceID: uuid.NewString(), Outcome: assignment.Outcome{
						Reviewed: []assignment.Topic{{ID: retired.ID, Version: 2}, {ID: foreign.ID, Version: 1}}, Proposals: proposals,
					}}}
					err := store.PublishAssignmentsTx(t.Context(), tx, topicAssignmentScope(f), items)
					require.ErrorIs(t, err, assignment.ErrStale)
					probeTopicUpdateLock(t, f, "topics", "topic_id", retired.ID, true)
					probeTopicUpdateLock(t, f, "topics", "topic_id", selected.ID, len(proposals) > 0)
					probeTopicUpdateLock(t, f, "topic_record_heads", "record_id", selected.ID, false)
					probeTopicUpdateLock(t, other, "topics", "topic_id", foreign.ID, false)
					statement := recorder.one(t, "FOR SHARE OF target")
					plan := explainTopicStatement(t, tx, statement)
					require.True(t, plan.any(func(node topicExplainNode) bool { return node.Type == "LockRows" }))
					if len(proposals) > 0 {
						require.True(t, plan.deduplicates(), "publication union plan: %+v", plan)
					} else {
						require.True(t, plan.usesIndex("topics_pkey"), "publication lock plan: %+v", plan)
						require.NotContains(t, statement.query, "topic_record_heads")
					}
					return nil
				}))
			}
		})
	}

	require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
		ids := topicRecordIDs(leaves)
		known, err := loadHeads(tx, fence, ids[:topic.MaxDependencyRecords], []string{leaves[0].Definition.Key})
		require.NoError(t, err)
		require.Len(t, known, topic.MaxDependencyRecords)
		_, err = loadHeads(tx, fence, ids[:topic.MaxDependencyRecords], []string{leaves[len(leaves)-1].Definition.Key})
		require.ErrorIs(t, err, topic.ErrContextBound)
		for _, root := range roots {
			known[root.ID] = root
		}
		_, err = store.currentViewsWithHeads(tx, fence, roots, known)
		require.ErrorIs(t, err, topic.ErrContextBound)
		views, err := store.organizationViewsWithHeads(tx, fence, roots, known)
		require.NoError(t, err)
		require.Len(t, views, 2)
		for index, view := range views {
			require.True(t, view.Current)
			require.Equal(t, roots[index].ID, view.ID)
		}
		return nil
	}))
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{
		TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{support.ID}, Reason: "Retire planner fixture support",
		IdempotencyKey: "planner-stale-support", RequestHash: testHash("planner-stale-support"),
	})
	require.NoError(t, err)
	current := topicAssignmentScope(f)
	_, err = store.ReadAssignmentCandidates(t.Context(), current, assignment.Slice{Text: "lexicaloverbound"})
	require.ErrorIs(t, err, topic.ErrContextBound)

	require.NoError(t, f.admin.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error)
	require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
		heads, err := loadHeads(tx, fence, []string{selected.ID}, []string{"planner-alias"})
		require.NoError(t, err)
		require.Empty(t, heads)
		old := fence
		old.Generation--
		heads, err = loadHeads(tx, old, []string{selected.ID}, []string{"planner-alias"})
		require.NoError(t, err)
		require.Empty(t, heads, "RLS must fence the old generation even with an explicitly old fence")
		return nil
	}))
	require.NoError(t, f.rls.WithTeamTx(t.Context(), db, f.team, func(tx *gorm.DB) error {
		recorder.statements = nil
		items := []assignment.Publication{{Outcome: assignment.Outcome{Reviewed: []assignment.Topic{{ID: selected.ID}}}}}
		err := store.PublishAssignmentsTx(t.Context(), tx, current, items)
		require.ErrorIs(t, err, assignment.ErrStale)
		require.Empty(t, recorder.matching("FOR SHARE OF target"))
		return nil
	}))
}

func probeTopicUpdateLock(t *testing.T, f *ontologyFixture, table, idColumn, id string, locked bool) {
	t.Helper()
	var found int
	err := f.admin.Raw(`SELECT 1 FROM `+table+` WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
		AND `+idColumn+`=?::uuid FOR UPDATE NOWAIT`, f.team, f.space, f.generation, id).Row().Scan(&found)
	if !locked {
		require.NoError(t, err)
		require.Equal(t, 1, found)
		return
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code)
}

func TestTopicAssignmentCandidateQueryPlansAndReuse(t *testing.T) {
	f := newOrganizationFixture(t)
	active := ensureTopicQueryContract(t, f, 3, 200)
	first, second, semantic, forced := testTopic("planner-alpha"), testTopic("planner-beta"), testTopic("planner-gamma"), testTopic("planner-forced")
	first.ID = "10000000-0000-4000-8000-000000000001"
	second.ID = "10000000-0000-4000-8000-000000000002"
	semantic.ID = "10000000-0000-4000-8000-000000000003"
	first.Definition.Description, second.Definition.Description = "needleword", "needleword"
	records := []topic.Record{first, second, semantic, forced}
	for offset := range 1024 {
		record := testTopic(fmt.Sprintf("lexicalbulk%04d", offset))
		record.Definition.Description = "manylexicalhits"
		records = append(records, record)
	}
	publishTopicQueryRecords(t, f, records)
	insertTopicQueryVectors(t, f, active, []string{semantic.ID}, "[1,0,0]")
	insertTopicQueryVectors(t, f, active, []string{second.ID}, "[0.8,0.2,0]")

	var publications []assignment.Publication
	var target topic.SourceHandle
	for offset := range 160 {
		text := fmt.Sprintf("other repair evidence %d", offset)
		if offset == 0 {
			text = "needleword"
		}
		source := f.organizationEvidence(t, offset%2, text, nil)
		if offset == 0 {
			target = source
		}
		publications = append(publications, assignment.Publication{EvidenceID: source.ID, Outcome: assignment.Outcome{
			Text: text, InputHash: testHash(text), Method: "decision", Matches: []assignment.Match{{ID: forced.ID, Version: 1}},
		}})
	}
	for batch := range slices.Chunk(publications, 100) {
		require.NoError(t, f.rls.WithSystemTx(t.Context(), f.app, func(tx *gorm.DB) error {
			return f.store.PublishAssignmentsTx(t.Context(), tx, topicAssignmentScope(f), batch)
		}))
	}
	forced.Definition.Label = "Materially changed repair topic"
	revalidationPublish(t, f, topic.Change{ExpectedVersion: 1, Record: forced})
	require.NoError(t, f.admin.Exec(`VACUUM ANALYZE topics,topic_memberships,topic_embeddings,topic_record_heads`).Error)
	input := assignment.Slice{
		EvidenceID: target.ID, Text: "needleword", SourceFingerprint: f.source(t, target).Fingerprint,
		EmbeddingContractID: active.ID, SearchIndexGenerationID: active.GenerationID, Embedding: []float32{1, 0, 0},
	}
	recorder := &topicSQLRecorder{Interface: logger.Discard}
	store := NewStore(f.app.Session(&gorm.Session{Logger: recorder}), f.rls)
	result, err := store.ReadAssignmentCandidates(f.actor(0, "manager"), topicAssignmentScope(f), input)
	require.NoError(t, err)
	require.True(t, result.NeedsRepair)
	require.False(t, result.VectorUnavailable)
	require.Equal(t, [4]int{2, 2, 1, 1}, [4]int{result.FullTextCount, result.VectorCount, result.UnembeddedTopicCount, result.ForcedRepairCount})
	var ordered []string
	for _, match := range result.Topics {
		ordered = append(ordered, match.ID)
	}
	require.Equal(t, []string{forced.ID, second.ID, first.ID, semantic.ID}, ordered)

	heads := recorder.matching("WITH matched AS MATERIALIZED")
	require.Len(t, heads, 3)
	require.Equal(t, []string{first.ID, second.ID}, []string(*(heads[0].args[3].(*pq.StringArray))))
	require.Equal(t, []string{semantic.ID}, []string(*(heads[1].args[3].(*pq.StringArray))))
	require.Equal(t, []string{forced.ID}, []string(*(heads[2].args[3].(*pq.StringArray))))
	require.Empty(t, recorder.matching("names &&"))
	require.Empty(t, recorder.matching("::real[])::vector::text"))

	t.Run("inline vector matches prior PostgreSQL conversion", func(t *testing.T) {
		require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
			supplied := input
			supplied.Embedding = []float32{1, float32(math.Copysign(0, -1)), 1e-32}
			recorder.statements = nil
			var oldLiteral string
			require.NoError(t, tx.Raw(`SELECT (?::real[])::vector::text`, pq.Array(supplied.Embedding)).Row().Scan(&oldLiteral))
			oldTopics, oldStats, err := store.assignmentCandidatesWithVector(tx, fence, supplied, []string{forced.ID}, active.ID, oldLiteral)
			require.NoError(t, err)
			oldCount := len(recorder.statements)
			recorder.one(t, "::real[])::vector::text")

			recorder.statements = nil
			newTopics, newStats, err := store.assignmentCandidates(tx, fence, supplied, []string{forced.ID})
			require.NoError(t, err)
			require.Equal(t, oldTopics, newTopics)
			require.Equal(t, oldStats, newStats)
			require.Len(t, recorder.statements, oldCount-1)
			newLiteral, err := assignmentEvidenceVector(tx, fence, supplied, active)
			require.NoError(t, err)
			var equal bool
			require.NoError(t, tx.Raw(`SELECT (?::vector) = (?::vector)`, oldLiteral, newLiteral).Row().Scan(&equal))
			require.True(t, equal, "the new literal must reconstruct the same pgvector values")

			supplied.Embedding = []float32{1, float32(math.Inf(1)), 0}
			_, err = assignmentEvidenceVector(tx, fence, supplied, active)
			require.ErrorContains(t, err, "non-finite value at index 1")
			supplied.Embedding = []float32{1, 0}
			_, err = assignmentEvidenceVector(tx, fence, supplied, active)
			require.ErrorContains(t, err, "has 2 dimensions, expected 3")
			return nil
		}))
	})

	for _, mode := range topicPlanCacheModes {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
				setTopicPlanCacheMode(t, tx, mode)
				recorder.statements = nil
				ids, missing, err := store.assignmentLexicalCandidates(tx, fence, active.ID, "", make(map[string]topic.RecordView))
				require.NoError(t, err)
				require.Empty(t, ids)
				require.Zero(t, missing)
				require.Empty(t, recorder.statements)

				ids, missing, err = store.assignmentLexicalCandidates(tx, fence, active.ID, "needleword", make(map[string]topic.RecordView))
				require.NoError(t, err)
				require.Equal(t, []string{first.ID, second.ID}, ids)
				require.Equal(t, 1, missing)
				lexical := recorder.one(t, "ranked AS MATERIALIZED")
				require.Equal(t, 1, strings.Count(lexical.query, "websearch_to_tsquery"))
				plan := explainTopicStatement(t, tx, lexical)
				require.True(t, plan.any(func(node topicExplainNode) bool {
					return node.Subplan == "CTE ranked" && node.Type == "Limit" && node.Actual == 2
				}), "unbounded lexical page: %+v", plan)

				recorder.statements = nil
				ids, missing, err = store.assignmentLexicalCandidates(tx, fence, active.ID, "manylexicalhits", make(map[string]topic.RecordView))
				require.NoError(t, err)
				require.Len(t, ids, assignment.MaxTopics)
				require.Equal(t, assignment.MaxTopics, missing)
				plan = explainTopicStatement(t, tx, recorder.one(t, "ranked AS MATERIALIZED"))
				require.True(t, plan.any(func(node topicExplainNode) bool {
					return node.Subplan == "CTE ranked" && node.Type == "Limit" && node.Actual == assignment.MaxTopics &&
						!node.any(func(child topicExplainNode) bool { return child.Relation == "topic_embeddings" })
				}), "embedding check must sit outside the limited lexical page: %+v", plan)
				require.True(t, plan.any(func(node topicExplainNode) bool { return node.Relation == "topic_embeddings" }))

				changed, retired, err := touchedAssignmentTopics(tx, fence, target.ID, input.SourceFingerprint)
				require.NoError(t, err)
				require.Empty(t, retired)
				require.Equal(t, []string{forced.ID}, changed)
				plan = explainTopicStatement(t, tx, recorder.one(t, "SELECT target.topic_id::text,target.retired"))
				require.True(t, plan.usesIndex("topic_memberships_active_idx"), "touched membership query plan: %+v", plan)
				return nil
			}))
		})
	}

	t.Run("stale supplied generation uses the scoped stored vector", func(t *testing.T) {
		seedOrganizationVectors(t, f, []topic.SourceHandle{target})
		stale := input
		stale.SearchIndexGenerationID = uuid.NewString()
		stale.Embedding = []float32{float32(math.Inf(1))}
		recorder.statements = nil
		fallback, err := store.ReadAssignmentCandidates(f.actor(0, "manager"), topicAssignmentScope(f), stale)
		require.NoError(t, err)
		require.False(t, fallback.VectorUnavailable)
		recorder.one(t, "SELECT document.embedding::text")
		require.Empty(t, recorder.matching("::real[])::vector::text"))
		stale.Text = "different source content"
		_, err = store.ReadAssignmentCandidates(f.actor(0, "manager"), topicAssignmentScope(f), stale)
		require.ErrorIs(t, err, assignment.ErrStale)
	})
}

func TestTopicReadSourcesBatchIsolation(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := f.actor(0, "manager")
	first := f.organizationEvidence(t, 0, "First shared snapshot.", nil)
	second := f.organizationEvidence(t, 1, "Second shared snapshot.", nil)
	other := maintenanceOtherTeam(t, f)
	foreign := other.organizationEvidence(t, 0, "Foreign shared snapshot.", nil)
	owner := f.credentials[1]
	privateCtx := requestctx.WithAllowedSpaces(t.Context(), []domain.MemorySpaceAccess{{
		ID: owner.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: owner.MemorySpaceGeneration,
	}})
	result, err := f.knowledge.CreateIngestForTest(privateCtx, knowledge.CreateIngestInput{
		TeamID: f.team, OwnerProfileID: f.owners[1], SpaceID: owner.MemorySpaceID.String(),
		SpaceGeneration: owner.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private snapshot."}},
	})
	require.NoError(t, err)
	private := topic.SourceHandle{Kind: topic.EvidenceSource, ID: result.Evidence[0].FragmentID, Version: 1}
	recorder := &topicSQLRecorder{Interface: logger.Discard}
	store := NewStore(f.app.Session(&gorm.Session{Logger: recorder}), f.rls)
	input := []topic.SourceHandle{second, first, second}
	var want []topic.SourceSnapshot
	require.NoError(t, f.store.withScope(ctx, f.team, true, func(tx *gorm.DB, fence scope) error {
		for _, handle := range input {
			source, err := readSource(tx, fence, handle)
			if err != nil {
				return err
			}
			want = append(want, source)
		}
		return nil
	}))
	actual, err := store.ReadSources(ctx, f.team, input)
	require.NoError(t, err)
	require.Equal(t, want, actual)
	recorder.one(t, "FROM evidence_fragments AS fragment")
	actual[0].State["content"] = "changed by caller"
	require.Equal(t, want[2].State, actual[2].State)

	invalid := first
	invalid.Version++
	for _, test := range []struct {
		input []topic.SourceHandle
		err   error
	}{
		{[]topic.SourceHandle{second, private, invalid}, topic.ErrSourceStale},
		{[]topic.SourceHandle{second, foreign}, topic.ErrSourceStale},
		{[]topic.SourceHandle{second, invalid, foreign}, topic.ErrInvalid},
	} {
		recorder.statements = nil
		actual, err := store.ReadSources(ctx, f.team, test.input)
		require.ErrorIs(t, err, test.err)
		require.Equal(t, want[:1], actual)
		recorder.one(t, "FROM evidence_fragments AS fragment")
	}
	_, err = store.ReadSources(other.actor(0, "manager"), f.team, input)
	require.ErrorIs(t, err, topic.ErrUnauthorized)
	require.NoError(t, f.admin.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error)
	fresh := f.organizationEvidence(t, 0, "Snapshot in the next generation.", nil)
	recorder.statements = nil
	actual, err = store.ReadSources(t.Context(), f.team, []topic.SourceHandle{fresh, first})
	require.ErrorIs(t, err, topic.ErrSourceStale)
	require.Len(t, actual, 1)
	require.Equal(t, fresh, actual[0].SourceHandle)
	require.Equal(t, f.generation+1, actual[0].Generation)
	recorder.one(t, "FROM evidence_fragments AS fragment")
}

func ensureTopicQueryContract(t *testing.T, f *ontologyFixture, dimensions, limit int) assignmentSearchContract {
	t.Helper()
	result, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(t.Context(), searchmaintenance.EnsureActiveSearchContractInput{
		Model: "fixture-embedding", Dimensions: dimensions, CandidateLimit: limit,
	})
	require.NoError(t, err)
	active := result.Contract
	return assignmentSearchContract{
		ID: active.EmbeddingContractID, GenerationID: active.SearchIndexGenerationID, Strategy: active.IndexStrategy,
		Dimensions: active.EmbeddingDimensions, CandidateLimit: active.CandidateLimit, EFSearch: active.QueryEFSearch,
	}
}

func fixtureTopicVector(dimensions int, first, second float64) string {
	return fmt.Sprintf("[%g,%g%s]", first, second, strings.Repeat(",0", dimensions-2))
}

func topicAssignmentScope(f *ontologyFixture) assignment.Scope {
	return assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
}

func topicRecordIDs(records []topic.Record) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	return ids
}

func publishTopicQueryRecords(t *testing.T, f *ontologyFixture, records []topic.Record) {
	t.Helper()
	page, err := f.store.ListRecords(t.Context(), f.team, "", "", 1)
	require.NoError(t, err)
	revision := page.Revision
	for batch := range slices.Chunk(records, topic.MaxChanges) {
		changes := make([]topic.Change, 0, len(batch))
		for _, record := range batch {
			changes = append(changes, topic.Change{Record: record})
		}
		result, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication(uuid.NewString(), revision, changes...))
		require.NoError(t, err)
		revision = result.Revision
	}
}

func insertTopicQueryVectors(t *testing.T, f *ontologyFixture, active assignmentSearchContract, ids []string, vector string) {
	t.Helper()
	result := f.admin.Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,
		embedding_contract_id,embedding_dimensions,embedding)
		SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,?::uuid,?,?::vector
		FROM topics WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND topic_id=ANY(?::uuid[])`,
		active.ID, active.Dimensions, vector, f.team, f.space, f.generation, pq.Array(ids))
	require.NoError(t, result.Error)
	require.EqualValues(t, len(ids), result.RowsAffected)
}

func rerankTopicFixtureIDs(t *testing.T, tx *gorm.DB, fence scope, contractID, vector string, ids []string) []string {
	t.Helper()
	var ordered []string
	require.NoError(t, tx.Raw(`SELECT topic_id::text FROM topic_embeddings
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?
		AND embedding_contract_id=?::uuid AND topic_id=ANY(?::uuid[])
		ORDER BY embedding <=> ?::vector,topic_id`,
		fence.TeamID, fence.SpaceID, fence.Generation, contractID, pq.Array(ids), vector).Scan(&ordered).Error)
	return ordered
}

func baselineTopicCutoff(t *testing.T, tx *gorm.DB, fence scope, active assignmentSearchContract, vector string) []string {
	t.Helper()
	distance := "embedding <=> ?::vector"
	switch active.Strategy {
	case string(domain.VectorIndexHalfvecHNSW):
		distance = "embedding::halfvec(2001) <=> ?::halfvec(2001)"
	case string(domain.VectorIndexBinaryHNSW):
		distance = "binary_quantize(embedding)::bit(4001) <~> binary_quantize(?::vector)::bit(4001)"
	}
	var distinctDistances int
	require.NoError(t, tx.Raw(`SELECT count(DISTINCT `+distance+`) FROM topic_embeddings
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND embedding_contract_id=?::uuid`,
		vector, fence.TeamID, fence.SpaceID, fence.Generation, active.ID).Row().Scan(&distinctDistances))
	switch active.Strategy {
	case string(domain.VectorIndexHalfvecHNSW), string(domain.VectorIndexBinaryHNSW):
		require.Equal(t, 1, distinctDistances, "fixture must tie in the quantized shortlist")
	case string(domain.VectorIndexExact):
		require.Equal(t, assignment.MaxTopics, distinctDistances, "fixture must tie at the exact cutoff")
	default:
		require.Equal(t, assignment.MaxTopics+1, distinctDistances)
	}
	var ids []string
	require.NoError(t, tx.Raw(`WITH nearest AS MATERIALIZED (
		SELECT topic_id,embedding FROM topic_embeddings
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND embedding_contract_id=?::uuid
		ORDER BY `+distance+`,topic_id LIMIT ?
	) SELECT topic_id::text FROM nearest ORDER BY embedding <=> ?::vector,topic_id`,
		fence.TeamID, fence.SpaceID, fence.Generation, active.ID, vector, assignment.MaxTopics, vector).Scan(&ids).Error)
	return ids
}

type topicSQLStatement struct {
	query string
	args  []any
}

type topicSQLRecorder struct {
	logger.Interface
	statements []topicSQLStatement
}

func (r *topicSQLRecorder) ParamsFilter(_ context.Context, query string, args ...any) (string, []any) {
	r.statements = append(r.statements, topicSQLStatement{query, slices.Clone(args)})
	return query, nil
}

func (*topicSQLRecorder) Trace(_ context.Context, _ time.Time, statement func() (string, int64), _ error) {
	statement()
}

func (r *topicSQLRecorder) matching(fragment string) []topicSQLStatement {
	var matches []topicSQLStatement
	for _, statement := range r.statements {
		if strings.Contains(statement.query, fragment) {
			matches = append(matches, statement)
		}
	}
	return matches
}

func (r *topicSQLRecorder) one(t *testing.T, fragment string) topicSQLStatement {
	t.Helper()
	matches := r.matching(fragment)
	require.Len(t, matches, 1, "SQL statements matching %s", fragment)
	return matches[0]
}

type topicExplainNode struct {
	Type        string             `json:"Node Type"`
	Relation    string             `json:"Relation Name"`
	Index       string             `json:"Index Name"`
	Subplan     string             `json:"Subplan Name"`
	Strategy    string             `json:"Strategy"`
	Filter      string             `json:"Filter"`
	Actual      float64            `json:"Actual Rows"`
	ActualLoops float64            `json:"Actual Loops"`
	Plans       []topicExplainNode `json:"Plans"`
}

func (p topicExplainNode) any(match func(topicExplainNode) bool) bool {
	if match(p) {
		return true
	}
	for _, child := range p.Plans {
		if child.any(match) {
			return true
		}
	}
	return false
}

func (p topicExplainNode) usesIndex(index string) bool {
	return p.any(func(node topicExplainNode) bool { return node.Index == index && node.ActualLoops > 0 })
}

func (p topicExplainNode) deduplicates() bool {
	return p.any(func(node topicExplainNode) bool {
		return node.Type == "Unique" || (node.Type == "Aggregate" && node.Strategy == "Hashed")
	})
}

func setTopicPlanCacheMode(t *testing.T, tx *gorm.DB, mode string) {
	t.Helper()
	require.NoError(t, tx.Exec(`SELECT set_config('plan_cache_mode',?,true)`, mode).Error)
}

func explainTopicStatement(t *testing.T, tx *gorm.DB, statement topicSQLStatement) topicExplainNode {
	t.Helper()
	pool, ctx := tx.Statement.ConnPool, tx.Statement.Context
	const name = "dense_mem_topic_fixture"
	_, err := pool.ExecContext(ctx, "PREPARE "+name+" AS "+statement.query)
	require.NoError(t, err)
	defer func() { _, _ = pool.ExecContext(ctx, "DEALLOCATE "+name) }()
	var args []string
	for _, arg := range statement.args {
		if valuer, ok := arg.(driver.Valuer); ok {
			arg, err = valuer.Value()
			require.NoError(t, err)
		}
		switch value := arg.(type) {
		case string:
			args = append(args, pq.QuoteLiteral(value))
		case int:
			args = append(args, strconv.Itoa(value))
		case int64:
			args = append(args, strconv.FormatInt(value, 10))
		default:
			t.Fatalf("unexpected Topic fixture parameter %T", arg)
		}
	}
	var raw []byte
	query := "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE " + name
	if len(args) > 0 {
		query += "(" + strings.Join(args, ",") + ")"
	}
	require.NoError(t, pool.QueryRowContext(ctx, query).Scan(&raw))
	var plans []struct{ Plan topicExplainNode }
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	return plans[0].Plan
}

// TestTopicPolicyScopeEvaluatesOncePerStatement verifies, as the NOBYPASSRLS
// fixture role, that the rewritten Topic RLS policies resolve the caller's
// team-shared space once per statement instead of calling the plpgsql space
// helpers for every scanned row.
func TestTopicPolicyScopeEvaluatesOncePerStatement(t *testing.T) {
	f := newOrganizationFixture(t)
	records := make([]topic.Record, 520)
	for offset := range records {
		records[offset] = testTopic(fmt.Sprintf("policyscope%04d", offset))
	}
	publishTopicQueryRecords(t, f, records)
	require.NoError(t, f.admin.Exec(`VACUUM ANALYZE topic_record_heads,topics,memory_spaces`).Error)
	helpers := []string{"dense_mem_team_shared_space", "dense_mem_active_space_generation", "dense_mem_team_shared_generation"}
	for _, mode := range topicPlanCacheModes {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, f.store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, _ scope) error {
				setTopicPlanCacheMode(t, tx, mode)
				for _, query := range []string{
					`SELECT head.record_id FROM topic_record_heads AS head WHERE head.kind = 'topic'`,
					`SELECT current.topic_id FROM topics AS current`,
				} {
					plan := explainTopicStatement(t, tx, topicSQLStatement{query: query})
					require.True(t, plan.any(func(node topicExplainNode) bool {
						return (node.Relation == "topic_record_heads" || node.Relation == "topics") && node.Actual >= float64(len(records))
					}), "%s must scan every Topic row: %+v", query, plan)
					require.True(t, plan.any(func(node topicExplainNode) bool { return node.Relation == "memory_spaces" }),
						"%s must resolve the space through memory_spaces: %+v", query, plan)
					require.False(t, plan.any(func(node topicExplainNode) bool {
						return node.Relation == "memory_spaces" && node.ActualLoops > 1
					}), "%s must read memory_spaces once per statement: %+v", query, plan)
					require.False(t, plan.any(func(node topicExplainNode) bool {
						for _, helper := range helpers {
							if strings.Contains(node.Filter, helper) {
								return true
							}
						}
						return false
					}), "%s must not call space helpers per row: %+v", query, plan)
				}
				// Form P keys each row on its own space with one uncorrelated
				// memory_spaces subquery, which runs as a hashed subplan.
				query := `SELECT outcome.operation_id FROM topic_assignment_outcomes AS outcome`
				plan := explainTopicStatement(t, tx, topicSQLStatement{query: query})
				// PostgreSQL 18 marks the hashing where the filter references the subplan.
				require.True(t, plan.any(func(node topicExplainNode) bool {
					return node.Relation == "topic_assignment_outcomes" && strings.Contains(node.Filter, "hashed SubPlan")
				}), "%s must evaluate its Form P space check as a hashed subplan: %+v", query, plan)
				require.False(t, plan.any(func(node topicExplainNode) bool {
					return node.Relation == "memory_spaces" && node.ActualLoops > 1
				}), "%s must read memory_spaces once per statement: %+v", query, plan)
				require.False(t, plan.any(func(node topicExplainNode) bool {
					for _, helper := range helpers {
						if strings.Contains(node.Filter, helper) {
							return true
						}
					}
					return false
				}), "%s must not call space helpers per row: %+v", query, plan)
				return nil
			}))
		})
	}
}
