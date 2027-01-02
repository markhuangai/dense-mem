package equivalence

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

type equivalenceUnitRepo struct {
	neighborhoods []contract.EquivalenceNeighborhood
}

func (r *equivalenceUnitRepo) ReadEquivalenceNeighborhoods(context.Context, contract.MaintenanceClaim) ([]contract.EquivalenceNeighborhood, error) {
	return r.neighborhoods, nil
}
func (r *equivalenceUnitRepo) ReadEquivalence(_ context.Context, teamID string, sources []contract.SourceHandle) (contract.OrganizationContext, error) {
	snaps := make([]contract.SourceSnapshot, 0, len(sources))
	for _, src := range sources {
		snaps = append(snaps, contract.SourceSnapshot{
			SourceHandle: src, TeamID: teamID, SpaceID: uuid.NewString(), Generation: 1,
			OwnerID: uuid.NewString(), Eligible: true, State: map[string]string{"content": "Fact " + src.ID},
		})
	}
	return contract.OrganizationContext{Revision: 1, Sources: snaps}, nil
}
func (r *equivalenceUnitRepo) FindOrganization(context.Context, string, contract.OrganizationInput, string) (contract.OrganizationResult, bool, error) {
	return contract.OrganizationResult{}, false, nil
}
func (r *equivalenceUnitRepo) CommitOrganization(_ context.Context, _ string, receipt contract.OrganizationReceipt, _ contract.Publication) (contract.OrganizationResult, error) {
	result := receipt.Result
	result.Current = true
	return result, nil
}

type equivalenceMaintenanceRepo struct {
	contract.MaintenanceRepository
	completedResult contract.OrganizationResult
	completedCode   string
	recordedCode    string
}

func (r *equivalenceMaintenanceRepo) AdmitMaintenanceAttempt(context.Context, contract.MaintenanceClaim, string, int, int, int, time.Time) error {
	return nil
}
func (r *equivalenceMaintenanceRepo) ReconcileMaintenanceAttempt(context.Context, contract.MaintenanceClaim, string, contract.AssessmentAttempt) error {
	return nil
}
func (r *equivalenceMaintenanceRepo) CompleteMaintenanceBatch(_ context.Context, claim contract.MaintenanceClaim, result contract.OrganizationResult, failure string, _ time.Time) error {
	r.completedResult = result
	r.completedCode = failure
	return nil
}
func (r *equivalenceMaintenanceRepo) RecordMaintenanceFailure(_ context.Context, _ string, code string, _ time.Time) error {
	r.recordedCode = code
	return nil
}

type concurrentEquivalenceTransport struct {
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	fail        error
}

func (t *concurrentEquivalenceTransport) Complete(ctx context.Context, _ modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	cur := t.inFlight.Add(1)
	for {
		prev := t.maxInFlight.Load()
		if cur <= prev || t.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer t.inFlight.Add(-1)
	time.Sleep(40 * time.Millisecond)
	if recorder := modelprovider.ExchangeRecorderFromContext(ctx); recorder != nil {
		recorder.RecordProviderExchange(ctx, modelprovider.ProviderExchange{
			Component: "equivalence", Model: "fixture-model", StatusCode: 503, Outcome: "provider_error",
			RequestBody: []byte(`{"schema":"evidence_equivalence_v1"}`), ResponseBody: []byte(`{"error":"upstream timeout"}`),
		})
	}
	return modelprovider.StructuredResult{}, t.fail
}

type captureLogSink struct {
	mu      sync.Mutex
	records []observability.LogRecord
}

func (s *captureLogSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
	return nil
}

func TestExecuteEquivalenceParallelizesLogsCleanlyAndCapturesFailureDiagnostics(t *testing.T) {
	const secret = "equiv-op-secret"
	const neighborhoodCount = 8
	teamID, runID, batchID, spaceID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	sources := make([]contract.SourceHandle, neighborhoodCount)
	neighborhoods := make([]contract.EquivalenceNeighborhood, neighborhoodCount)
	for i := range sources {
		seed := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
		peer := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
		sources[i] = seed
		neighborhoods[i] = contract.EquivalenceNeighborhood{Seed: seed, Sources: []contract.SourceHandle{seed, peer}}
	}

	var console bytes.Buffer
	sink := &captureLogSink{}
	protector := observability.NewCredentialProtector(secret)
	root := observability.NewConsoleWithProtector(slog.LevelInfo, protector, &console)
	require.NoError(t, root.AttachSink(sink))

	orgRepo := &equivalenceUnitRepo{neighborhoods: neighborhoods}
	maintRepo := &equivalenceMaintenanceRepo{}
	transport := &concurrentEquivalenceTransport{
		fail: &modelprovider.ProviderError{Provider: "openai", StatusCode: 503, FailureClass: modelprovider.ProviderFailureClassTimeout, Message: "timeout " + secret},
	}

	metrics := observability.NewPrometheusMetrics()
	svc := NewMaintenanceService(MaintenanceDependencies{
		Metrics:         metrics,
		Repository:      maintRepo,
		DefaultModel:    "fixture-model",
		ProviderTimeout: 5 * time.Second,
		Logger:          root.ContextSlog(),
		Diagnostics:     MaintenanceDiagnostics(sink, protector, root.ContextSlog()),
		Organizer: func(model string, contextWindowTokens int64, accounting assessment.AttemptAccounting) *Service {
			provider := assessment.NewProviderWithAccounting(transport, model, assessor.DefaultSemanticAssessmentLimits(), accounting, int(contextWindowTokens))
			return NewService(orgRepo, provider)
		},
	})

	claim := contract.MaintenanceClaim{
		ID: batchID, Kind: "equivalence", RunID: runID, WindowID: uuid.NewString(),
		TeamID: teamID, SpaceID: spaceID, Generation: 1, LeaseUntil: time.Now().UTC().Add(time.Minute),
		Sources: sources,
	}
	err := svc.executeBatch(context.Background(), maintenanceWork{
		claim:  claim,
		policy: domain.EquivalenceMaintenanceConfig{Model: "fixture-model", ContextWindowTokens: 300000},
	})
	require.Error(t, err)
	require.Equal(t, 1.0, equivalenceBatchCount(t, metrics, "equivalence", "failed"))
	require.Equal(t, int32(4), transport.maxInFlight.Load(), "equivalence fallback must use four concurrent assessment slots")
	require.NotContains(t, console.String(), secret)
	require.NotContains(t, console.String(), "diagnostic_unavailable_reason")

	var sawBatchCompleted, sawFailureCapture bool
	for _, record := range sink.records {
		require.NotContains(t, record.Attrs, "diagnostic_unavailable_reason", "record %s must not hit CredentialProtectionUnsupported", record.Message)
		encoded, marshalErr := json.Marshal(record.Attrs)
		require.NoError(t, marshalErr)
		require.NotContains(t, string(encoded), secret)
		switch record.Message {
		case "equivalence.batch_completed":
			sawBatchCompleted = true
			outcomes, ok := record.Attrs["outcomes"].([]any)
			require.True(t, ok, "outcomes must be structured JSON array, got %T", record.Attrs["outcomes"])
			require.Len(t, outcomes, neighborhoodCount)
		case "equivalence_failure_capture":
			sawFailureCapture = true
			require.Equal(t, "equivalence", record.Attrs["stage"])
			require.Equal(t, runID, record.Attrs["reference_id"])
			require.GreaterOrEqual(t, record.Attrs["exchange_count"].(float64), float64(neighborhoodCount))
			require.NotEmpty(t, record.Attrs["error"])
		}
	}
	require.True(t, sawBatchCompleted)
	require.True(t, sawFailureCapture)
}

type directCacheRepository struct {
	equivalenceUnitRepo
	receipts     []contract.OrganizationReceipt
	space, owner string
}

func (r *directCacheRepository) ReadEquivalence(ctx context.Context, team string, sources []contract.SourceHandle) (contract.OrganizationContext, error) {
	snapshot, err := r.equivalenceUnitRepo.ReadEquivalence(ctx, team, sources)
	for i := range snapshot.Sources {
		snapshot.Sources[i].SpaceID = r.space
		snapshot.Sources[i].OwnerID = r.owner
	}
	return snapshot, err
}

func (r *directCacheRepository) CommitOrganization(ctx context.Context, team string, receipt contract.OrganizationReceipt, pub contract.Publication) (contract.OrganizationResult, error) {
	r.receipts = append(r.receipts, receipt)
	return r.equivalenceUnitRepo.CommitOrganization(ctx, team, receipt, pub)
}

type directCacheTransport struct {
	policies []modelprovider.PromptCache
	explicit []bool
}

func (*directCacheTransport) SupportsPromptCache(string) bool { return true }
func (p *directCacheTransport) Complete(ctx context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	p.policies = append(p.policies, modelprovider.CachePolicy(ctx))
	p.explicit = append(p.explicit, req.ExplicitCache)
	// Force complete regeneration through the real assessment validator.
	return modelprovider.StructuredResult{Content: "{}"}, nil
}

func TestPromptCacheDirectOrganization(t *testing.T) {
	repo := &directCacheRepository{space: uuid.NewString(), owner: uuid.NewString()}
	transport := &directCacheTransport{}
	source := &batchCacheSource{}
	provider := assessment.NewProvider(transport, "gpt-5.6", assessor.DefaultSemanticAssessmentLimits(), 300000)
	service := NewService(repo, provider).WithCacheSettings(source)
	team := uuid.NewString()
	input := contract.OrganizationInput{OperationKey: "direct", EquivalenceOnly: true}
	for range 2 {
		input.Sources = append(input.Sources, contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1})
	}
	for i, enabled := range []bool{true, false} {
		start := len(transport.policies)
		_, err := service.Organize(t.Context(), team, input)
		require.Error(t, err)
		require.Equal(t, i+1, source.reads)
		require.Greater(t, len(transport.policies)-start, 1)
		for j := start; j < len(transport.policies); j++ {
			require.True(t, transport.policies[j].Verified)
			require.Equal(t, enabled, transport.policies[j].Enabled)
			require.Equal(t, !enabled, transport.explicit[j])
		}
	}
	require.Len(t, repo.receipts, 2)
	require.NotEmpty(t, repo.receipts[0].InputHash)
	require.Equal(t, repo.receipts[0].ProviderIdentity, repo.receipts[1].ProviderIdentity)
	require.Equal(t, repo.receipts[0].InputHash, repo.receipts[1].InputHash)
}

type groupDecisionFixture struct {
	t           *testing.T
	probability float64
	calls       int
}

func (d *groupDecisionFixture) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{
		Effective: domain.DecisionTasks{EvidenceEquivalence: true},
		Provider:  domain.DecisionProviderStatus{Configured: true, Model: "fixture", Provider: "fixture", MaxInputTokens: 32000},
		Revision:  "fixture-revision",
	}, nil
}

func (d *groupDecisionFixture) Decide(ctx context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	d.calls++
	require.NoError(d.t, modelprovider.ValidateDecisionRequest(r))
	require.Equal(d.t, "evidence_equivalence", r.Workload)
	require.Equal(d.t, "fixture-revision", r.SettingsVersion)
	require.Len(d.t, r.Groups, 1)
	group := r.Groups[0]
	require.Len(d.t, group.Questions, 1)
	question := group.Questions[0]
	require.Equal(d.t, modelprovider.DecisionPredicate, question.Type)
	receipt := modelprovider.DecisionReceipt{Attempt: 1, Batch: 1, References: group.Participants, EstimatedInputTokens: 100}
	accounting := modelprovider.DecisionAccountingFromContext(ctx)
	require.NotNil(d.t, accounting)
	ctx, err := accounting.BeforeDecisionExchange(ctx, receipt)
	require.NoError(d.t, err)
	require.NoError(d.t, modelprovider.NotifyAdmission(ctx))
	require.NoError(d.t, accounting.AfterDecisionExchange(ctx, receipt, true))
	return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{
		question.Name: {Type: question.Type, Probability: &d.probability},
	}}, nil
}

func TestIndependentEquivalenceDecision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		probability float64
		grouped     bool
	}{{"accept at threshold", 0.95, true}, {"reject below threshold", 0.949, false}} {
		t.Run(tc.name, func(t *testing.T) {
			seed := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
			peer := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
			store := &directCacheRepository{space: uuid.NewString(), owner: uuid.NewString()}
			store.neighborhoods = []contract.EquivalenceNeighborhood{{Seed: seed, Sources: []contract.SourceHandle{seed, peer}}}
			maint := &equivalenceMaintenanceRepo{}
			provider := &groupDecisionFixture{t: t, probability: tc.probability}
			svc := NewMaintenanceService(MaintenanceDependencies{Decisions: provider, DecisionSettings: provider, Repository: maint,
				Organizer: func(string, int64, assessment.AttemptAccounting) *Service { return NewService(store, nil) },
			})
			err := svc.executeBatch(t.Context(), maintenanceWork{claim: contract.MaintenanceClaim{Kind: "equivalence", ID: uuid.NewString(), RunID: uuid.NewString(), TeamID: uuid.NewString(), SpaceID: store.space, Generation: 1, LeaseUntil: time.Now().Add(time.Minute), Sources: []contract.SourceHandle{seed}}})
			require.NoError(t, err)
			require.Equal(t, 1, provider.calls)
			require.Len(t, store.receipts, 1)
			require.Len(t, maint.completedResult.Outcomes, 1)
			require.Equal(t, "completed", maint.completedResult.Outcomes[0].Status)
			for _, outcome := range store.receipts[0].Result.Outcomes {
				require.Equal(t, tc.grouped, len(outcome.RecordIDs) == 1)
			}
		})
	}
}

type groupRefreshRepository struct {
	directCacheRepository
	records []contract.RecordView
}

func (r *groupRefreshRepository) ReadEquivalence(ctx context.Context, team string, sources []contract.SourceHandle) (contract.OrganizationContext, error) {
	current, err := r.directCacheRepository.ReadEquivalence(ctx, team, sources)
	current.Records = r.records
	return current, err
}

func TestRefreshPublishedGroupsFencesConcurrentChanges(t *testing.T) {
	repo := &groupRefreshRepository{}
	repo.space, repo.owner = uuid.NewString(), uuid.NewString()
	service := NewService(repo, nil)
	claim := contract.MaintenanceClaim{ID: uuid.NewString(), TeamID: uuid.NewString()}
	seed := contract.SourceHandle{Kind: contract.EvidenceSource, Version: 1, ID: uuid.NewString()}
	peer := contract.SourceHandle{Kind: contract.EvidenceSource, Version: 1, ID: uuid.NewString()}
	members := []contract.SourceHandle{seed, peer}
	settings, err := (&groupDecisionFixture{}).DecisionRuntimeConfig(t.Context())
	require.NoError(t, err)
	item, err := prepareDecisionEquivalence(t.Context(), service, claim, contract.EquivalenceNeighborhood{Seed: seed, Sources: members}, settings)
	require.NoError(t, err)
	original := item.receipt.ContextHash
	refresh := func(published map[string]int64) error {
		return refreshPublishedGroups(t.Context(), service, claim.TeamID, &item, published)
	}
	require.NoError(t, refresh(nil))
	id := uuid.NewString()
	repo.records = []contract.RecordView{{Record: contract.Record{ID: id, Kind: contract.EvidenceGroup, Version: 1, Group: &contract.Group{Members: members}}, Current: true}}
	item.response.Equivalence = []assessment.Equivalence{{Ref: "p0", Relation: "distinct"}}
	require.ErrorIs(t, refresh(nil), contract.ErrSourceStale)
	published := map[string]int64{id: 1}
	require.ErrorIs(t, refresh(published), contract.ErrSourceStale, "same batch still requires agreement")
	require.Equal(t, original, item.receipt.ContextHash)
	item.response.Equivalence[0].Relation = "equivalent"
	require.NoError(t, refresh(published))
	require.NotEqual(t, original, item.receipt.ContextHash)
	require.Equal(t, []contract.RevisionRef{{ID: id, Version: 1}}, item.receipt.Dependencies)
	repo.records = nil
	require.ErrorIs(t, refresh(nil), contract.ErrSourceStale, "unexplained group removal")
	repo.owner = uuid.NewString()
	require.ErrorIs(t, refresh(published), contract.ErrSourceStale, "changed source fingerprint")
}

// A and C both matched B in separate neighborhoods. Only the missing A-C
// comparison should be sent in the verification pass.
type bridgeDecisions struct {
	questions []int
	verify    float64
}

func (d *bridgeDecisions) Decide(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	probability := 1.0
	if len(d.questions) > 0 {
		probability = d.verify
	}
	answers := map[string]modelprovider.DecisionAnswer{}
	for _, group := range request.Groups {
		for _, q := range group.Questions {
			answers[q.Name] = modelprovider.DecisionAnswer{Type: q.Type, Probability: &probability}
		}
	}
	d.questions = append(d.questions, len(answers))
	return modelprovider.DecisionResult{Answers: answers}, nil
}

func TestScreenEquivalenceVerifiesSplitNeighborhoods(t *testing.T) {
	settings, err := (&groupDecisionFixture{}).DecisionRuntimeConfig(t.Context())
	require.NoError(t, err)
	claim := contract.MaintenanceClaim{ID: uuid.NewString(), TeamID: uuid.NewString()}
	source := func() contract.SourceHandle {
		return contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
	}
	a, b, c := source(), source(), source()
	for _, tc := range []struct {
		name   string
		verify float64
		stale  bool
	}{
		{"complete triangle", 1, false}, {"contradiction", 0, false}, {"ownership changed", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &directCacheRepository{space: uuid.NewString(), owner: uuid.NewString()}
			organizer := NewService(repo, nil)
			var items []preparedEquivalence
			for _, seed := range []contract.SourceHandle{a, c} {
				item, err := prepareDecisionEquivalence(t.Context(), organizer, claim, contract.EquivalenceNeighborhood{Seed: seed, Sources: []contract.SourceHandle{seed, b}}, settings)
				require.NoError(t, err)
				items = append(items, item)
			}
			if tc.stale {
				repo.owner = uuid.NewString()
			}
			provider := &bridgeDecisions{verify: tc.verify}
			service := NewMaintenanceService(MaintenanceDependencies{Decisions: provider})
			failures := service.screenEquivalence(t.Context(), organizer, claim, items, settings, nil, true)
			if tc.stale {
				require.Equal(t, []int{2}, provider.questions)
			} else {
				require.Equal(t, []int{2, 1}, provider.questions)
			}
			for i, err := range failures {
				switch {
				case tc.stale:
					require.ErrorIs(t, err, contract.ErrSourceStale)
				case tc.verify == 0:
					require.Error(t, err)
				default:
					require.NoError(t, err)
					require.Len(t, items[i].response.Equivalence, 3)
					for _, answer := range items[i].response.Equivalence {
						require.Equal(t, "equivalent", answer.Relation)
					}
				}
			}
		})
	}
}
