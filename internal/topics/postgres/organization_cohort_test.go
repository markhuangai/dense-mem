//go:build integration

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"

	"github.com/google/uuid"
	evalharness "github.com/markhuangai/dense-mem/internal/testfixture/evaluation"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func testOntologyOrganizationCohort(t *testing.T) { testOntologyCohort(t, false) }

func testOntologyCohort(t *testing.T, maintenance bool, supplements ...[]evalharness.OrganizationFollowupCase) {
	testOntologyCohortWithMatching(t, maintenance, nil, supplements...)
}

func testOntologyCohortWithMatching(t *testing.T, maintenance bool, matching []evalharness.OrganizationMatchingCase, supplements ...[]evalharness.OrganizationFollowupCase) {
	f := newOrganizationFixture(t)
	cohort := evalharness.OntologyOrganizationCohort()
	lockPath := "../../testfixture/evaluation/testdata/organization_cohort.json"
	followups := map[string]evalharness.OrganizationFollowupCase{}
	var judgments any = cohort
	matchingCases := map[string]evalharness.OrganizationMatchingCase{}
	if len(matching) > 0 {
		cohort, judgments = nil, matching
		lockPath = "../../testfixture/evaluation/testdata/topic_matching_v1.json"
		for _, item := range matching {
			cohort = append(cohort, item.Case)
			matchingCases[item.Case.ID] = item
		}
	}
	if len(supplements) > 0 {
		cohort = nil
		judgments = supplements[0]
		lockPath = "../../testfixture/evaluation/testdata/topic_followups_v1.json"
		for _, supplement := range supplements[0] {
			cohort = append(cohort, supplement.Case)
			followups[supplement.Case.ID] = supplement
		}
	}
	encoded, err := json.Marshal(judgments)
	require.NoError(t, err)
	digest := sha256.Sum256(encoded)
	var lock struct {
		CohortSHA256    string `json:"cohort_sha256"`
		GeneratorSHA256 string `json:"generator_sha256"`
	}
	baselineBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(baselineBytes, &lock))
	require.Equal(t, lock.CohortSHA256, "sha256:"+hex.EncodeToString(digest[:]))
	if len(followups) > 0 || len(matching) > 0 {
		generatorPath := "../../testfixture/evaluation/organization_followup_cohort.go"
		if len(matching) > 0 {
			generatorPath = "../../testfixture/evaluation/organization_matching_cohort.go"
		}
		generator, err := os.ReadFile(generatorPath)
		require.NoError(t, err)
		generatorDigest := sha256.Sum256(generator)
		require.Equal(t, lock.GeneratorSHA256, "sha256:"+hex.EncodeToString(generatorDigest[:]))
	}
	scores := map[string]evalharness.OrganizationScore{}
	reports := map[string]topic.OrganizationResult{}
	measurements := map[string]map[string]any{}
	model := "fixture-model"
	for _, testCase := range cohort {
		t.Run(testCase.ID, func(t *testing.T) {
			if testCase.Override != "" {
				preserved := testHistoricalCohortOverride(t, testCase)
				scores[testCase.ID] = preserved
				measurements[testCase.ID] = map[string]any{"policy": "historical_materialization"}
				return
			}
			if maintenance {
				f = newOrganizationFixture(t)
			}
			var maintenanceLog bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&maintenanceLog, nil))
			originals := map[string]evalharness.OrganizationSource{}
			byText := map[string]string{}
			handles := []topic.SourceHandle{}
			for i, source := range testCase.Sources {
				owner := i % len(f.owners)
				var handle topic.SourceHandle
				if supplement, ok := followups[testCase.ID]; ok {
					handle = f.organizationEvidenceAt(t, owner, source.Text, supplement.CreatedAt[i], supplement.Timezone)
				} else {
					handle = f.organizationEvidence(t, owner, source.Text, map[string]any{"actor": source.Actor, "polarity": source.Polarity, "time": source.Time, "qualification": source.Qualification})
				}
				handles = append(handles, handle)
				originals[handle.ID] = source
				byText[source.Text] = source.EquivalenceKey
			}
			var vocabularyID string
			if matchingCase, ok := matchingCases[testCase.ID]; ok {
				measurements[testCase.ID] = seedMatchingCohortVocabulary(t, f, matchingCase, handles)
			}
			if followups[testCase.ID].StaleVocabulary {
				definitions := seedStaleVocabulary(t, f, 20, 1)
				vocabularyID = definitions[0].ID
				contextData, err := f.store.ReadOrganization(context.Background(), f.team, handles)
				require.NoError(t, err)
				require.Len(t, contextData.Candidates, 1)
				require.Equal(t, vocabularyID, contextData.Candidates[0].ID)
			}
			if maintenance {
				seedOrganizationVectors(t, f, handles)
			}
			before := f.canonicalSnapshot(t)
			var maintained *organization.MaintenanceService
			ctx := context.Background()
			service, calls := organizationFixtureService(t, f, func(a, b assessment.Item) bool { return byText[a.Text] == byText[b.Text] }, nil)
			callCount := calls.Load
			if maintenance {
				var counters []*atomic.Int32
				transport, topicCalls := cohortTopicTransport(t, model)
				settings := maintenanceSettings(t, f)
				limits := assessor.DefaultSemanticAssessmentLimits()
				assigner := organization.NewAssignmentService(f.store, settings, transport, nil, limits, model, logger)
				maintained = organization.NewMaintenanceService(organization.MaintenanceDependencies{Repository: f.store, Config: settings, DefaultModel: model, Logger: logger, ProviderTimeout: time.Minute, Organizer: func(model string, contextWindowTokens int64, accounting assessment.AttemptAccounting) *organization.Service {
					service, count := organizationFixtureServiceWithAccounting(t, f, func(a, b assessment.Item) bool { return byText[a.Text] == byText[b.Text] }, nil, model, assessor.DefaultSemanticAssessmentLimits(), accounting, int(contextWindowTokens))
					counters = append(counters, count)
					return service
				}}).WithTopicProcessing(assigner, f.store, f.store, organization.CommunityAssessor{Transport: transport, Limits: limits, Logger: logger}, nil)
				_, vectors, counts := maintenanceHTTPProviders(t, false, nil)
				maintained.WithTopicEmbeddings(f.store, vectors, time.Minute)
				callCount = func() int32 {
					total := topicCalls.Load() + counts.vectors.Load()
					for _, count := range counters {
						total += count.Load()
					}
					return total
				}
			}
			input := topic.OrganizationInput{OperationKey: "cohort-" + testCase.ID, Sources: handles}
			var result topic.OrganizationResult
			started := time.Now()
			if maintenance {
				for range 100 {
					progress, err := maintained.RunTurn(ctx)
					require.NoError(t, err)
					if !progress {
						break
					}
				}
				status, err := maintained.Status(ctx)
				require.NoError(t, err)
				require.True(t, status.CoverageComplete)
				require.Zero(t, status.Work.MissingVectors)
				require.Zero(t, status.Work.PendingSeeds)
				require.Zero(t, status.ActiveWork)
				require.Zero(t, status.Counts.Pending)
				require.Zero(t, status.Counts.Failed)
				rows, err := f.admin.Raw(`SELECT body FROM evidence_equivalence_outcomes WHERE team_id=?::uuid ORDER BY created_at`, f.team).Rows()
				require.NoError(t, err)
				for rows.Next() {
					var body []byte
					require.NoError(t, rows.Scan(&body))
					var receipt topic.OrganizationReceipt
					require.NoError(t, json.Unmarshal(body, &receipt))
					result.Attempts = append(result.Attempts, receipt.Result.Attempts...)
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
			} else {
				result, err = service.Organize(ctx, f.team, input)
			}
			reports[testCase.ID] = result
			measurement := measurements[testCase.ID]
			if measurement == nil {
				measurement = map[string]any{}
			}
			measurement["processing_ms"] = time.Since(started).Milliseconds()
			measurement["provider_calls"] = callCount()
			if maintenance {
				var discovery []map[string]any
				for _, line := range bytes.Split(bytes.TrimSpace(maintenanceLog.Bytes()), []byte("\n")) {
					var event map[string]any
					require.NoError(t, json.Unmarshal(line, &event))
					if event["msg"] == "topic maintenance discovery" {
						discovery = append(discovery, event)
					}
				}
				require.NotEmpty(t, discovery)
				measurement["discovery"] = discovery
			}
			measurements[testCase.ID] = measurement
			require.NoError(t, err)
			require.Empty(t, result.FailureCode)
			groups, err := f.store.ListRecords(context.Background(), f.team, topic.EvidenceGroup, "", topic.MaxPageSize)
			require.NoError(t, err)
			items := []evalharness.OrganizationItem{}
			grouped := map[string]bool{}
			for _, view := range groups.Records {
				if !view.Current {
					continue
				}
				item := evalharness.OrganizationItem{ID: view.ID}
				for _, member := range view.Group.Members {
					source, ok := originals[member.ID]
					if ok {
						item.SourceIDs = append(item.SourceIDs, source.ID)
						grouped[member.ID] = true
					}
				}
				if len(item.SourceIDs) > 0 {
					require.Len(t, item.SourceIDs, len(view.Group.Members), "group crossed its audited cohort")
					items = append(items, item)
				}
			}
			for id, source := range originals {
				if !grouped[id] {
					items = append(items, evalharness.OrganizationItem{ID: id, SourceIDs: []string{source.ID}})
				}
			}
			score, err := evalharness.ScoreOrganization(testCase, items)
			require.NoError(t, err)
			scores[testCase.ID] = score
			require.Zero(t, score.FalseConsolidations)
			require.Equal(t, 1.0, score.DistinctFactCoverage)
			require.Equal(t, 1.0, score.SourcePreservation)
			require.Zero(t, score.RepeatedSlots)
			if vocabularyID != "" {
				assignments, err := f.store.ListRecords(context.Background(), f.team, topic.AssignmentKind, "", topic.MaxPageSize)
				require.NoError(t, err)
				for _, assignment := range assignments.Records {
					if _, ok := originals[assignment.Assignment.Source.ID]; ok {
						require.True(t, assignment.Current)
						require.Equal(t, vocabularyID, assignment.Assignment.DefinitionID)
					}
				}
			}
			require.Equal(t, before, f.canonicalSnapshot(t))
			priorCalls := callCount()
			input.OperationKey += "-replay"
			if maintenance {
				for range 8 {
					_, err := maintained.RunTurn(ctx)
					require.NoError(t, err)
				}
			} else {
				replay, err := service.Organize(ctx, f.team, input)
				require.NoError(t, err)
				require.True(t, replay.Existing)
				require.Equal(t, result.AssessmentID, replay.AssessmentID)
			}
			require.Equal(t, priorCalls, callCount())
		})
	}
}

func testHistoricalCohortOverride(t *testing.T, testCase evalharness.OrganizationCase) evalharness.OrganizationScore {
	t.Helper()
	ctx := t.Context()
	f := newHistoricalOntologyFixture(t)
	migrator, err := storage.NewLegacyMigrator(f.admin)
	require.NoError(t, err)
	require.NoError(t, migrator.RunUpThroughEvidenceOnly(ctx))
	var handles []topic.SourceHandle
	var dependencies []topic.SourceDependency
	for _, source := range testCase.Sources {
		handle := f.organizationEvidence(t, 0, source.Text, nil)
		handles = append(handles, handle)
		dependencies = append(dependencies, f.source(t, handle))
	}
	override := topic.Record{ID: uuid.NewString(), Kind: topic.OverrideKind, Override: &topic.Override{Action: topic.OverrideAction(testCase.Override), Members: handles}, Sources: dependencies}
	records := []topic.Record{override}
	if testCase.Override == "group_together" {
		records = append(records, topic.Record{ID: uuid.NewString(), Kind: topic.EvidenceGroup, Group: &topic.Group{Members: handles}, Sources: dependencies})
	}
	original := seedHistoricalRecords(t, f, "historic-cohort-"+testCase.ID, records...)
	before := f.canonicalSnapshot(t)
	require.NoError(t, migrator.RunUp(ctx))
	retained, err := f.store.GetRecord(f.actor(0, "manager"), f.team, override.ID, 1)
	require.NoError(t, err)
	require.Equal(t, original[override.ID], retained.Record)
	groups, err := f.store.ListRecords(ctx, f.team, topic.EvidenceGroup, "", topic.MaxPageSize)
	require.NoError(t, err)
	items := evalharness.UnorganizedItems(testCase)
	if len(records) > 1 {
		require.Len(t, groups.Records, 1)
		require.True(t, groups.Records[0].Current)
		require.Equal(t, original[records[1].ID], groups.Records[0].Record)
		require.ElementsMatch(t, handles, groups.Records[0].Group.Members)
		item := evalharness.OrganizationItem{ID: groups.Records[0].ID}
		for _, source := range testCase.Sources {
			item.SourceIDs = append(item.SourceIDs, source.ID)
		}
		items = []evalharness.OrganizationItem{item}
	} else {
		require.Empty(t, groups.Records)
	}
	score, err := evalharness.ScoreOrganization(testCase, items)
	require.NoError(t, err)
	require.Zero(t, score.FalseConsolidations)
	require.Zero(t, score.RepeatedSlots)
	require.Equal(t, 1.0, score.DistinctFactCoverage)
	require.Equal(t, 1.0, score.SourcePreservation)
	require.Equal(t, before, f.canonicalSnapshot(t))
	return score
}

func cohortTopicTransport(t *testing.T, model string) (modelprovider.StructuredTransport, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var envelope struct {
			Messages []struct{ Content string }
			Format   struct {
				Schema struct{ Name string } `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || len(envelope.Messages) < 2 {
			t.Error("missing structured Topic request", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body []byte
		switch envelope.Format.Schema.Name {
		case "topic_assignment_v1":
			var input struct {
				RequestID string             `json:"request_id"`
				Evidence  string             `json:"evidence"`
				Topics    []assignment.Topic `json:"topics"`
			}
			if err := json.Unmarshal([]byte(envelope.Messages[1].Content), &input); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			matches, proposals := []map[string]string{}, []map[string]string{}
			if len(input.Topics) == 0 {
				proposals = append(proposals, map[string]string{"label": "PostgreSQL", "description": "PostgreSQL relational storage", "quote": input.Evidence})
			} else {
				matches = append(matches, map[string]string{"id": input.Topics[0].ID, "quote": input.Evidence})
			}
			var err error
			body, err = json.Marshal(map[string]any{"request_id": input.RequestID, "status": "assigned", "matches": matches, "proposals": proposals})
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		case "topic_consolidation_v1":
			body = []byte(`{"equivalent":false}`)
		case "community_placement_v1":
			body = []byte(`{"parent_id":""}`)
		default:
			t.Errorf("unexpected Topic response schema %q", envelope.Format.Schema.Name)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(body)}}}}); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: "synthetic-provider-key", AIVerifierModel: model}
	return structured.NewOpenAI(cfg, server.Client()), calls
}
