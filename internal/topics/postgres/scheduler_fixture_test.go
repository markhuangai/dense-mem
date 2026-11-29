//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/settings"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

type schedulerMeasurement struct {
	mu                       sync.Mutex
	started                  time.Time
	Fixture                  string         `json:"fixture"`
	Configuration            map[string]int `json:"configuration"`
	FirstDispatchMS          float64        `json:"first_dispatch_ms"`
	CompletionMS             float64        `json:"completion_ms"`
	ProviderCalls            int            `json:"provider_calls"`
	MaxProviderOverlap       int            `json:"max_provider_overlap"`
	MaxAdmitted              int            `json:"max_admitted"`
	MaxTeamAdmitted          map[string]int `json:"max_team_admitted"`
	PreparationTurnsMS       []float64      `json:"preparation_lease_ms"`
	TerminalOutcomes         map[string]int `json:"terminal_outcomes"`
	ReportedInput            int64          `json:"reported_input"`
	ReportedOutput           int64          `json:"reported_output"`
	UnavailableUsageAttempts int64          `json:"unavailable_usage_attempts"`
	PartialUsageAttempts     int64          `json:"partial_usage_attempts"`
	CanonicalBefore          string         `json:"canonical_before"`
	CanonicalAfter           string         `json:"canonical_after"`
	Errors                   []string       `json:"errors,omitempty"`
	providers                int
}

type schedulerPreparationObserver struct {
	topiccontract.MaintenanceRepository
	mu      sync.Mutex
	started map[string]time.Time
	turns   []float64
}

func (s *schedulerPreparationObserver) ClaimMaintenanceTurn(ctx context.Context, window string, now time.Time, lease time.Duration) (*topiccontract.MaintenanceTurn, error) {
	started := time.Now()
	turn, err := s.MaintenanceRepository.ClaimMaintenanceTurn(ctx, window, now, lease)
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn != nil {
		s.started[turn.LeaseToken] = started
	} else {
		s.turns = append(s.turns, float64(time.Since(started).Microseconds())/1000)
	}
	return turn, err
}

func (s *schedulerPreparationObserver) ClaimMaintenanceBatch(ctx context.Context, turn topiccontract.MaintenanceTurn, window string, now time.Time) (*topiccontract.MaintenanceClaim, error) {
	claim, err := s.MaintenanceRepository.ClaimMaintenanceBatch(ctx, turn, window, now)
	s.finish(turn.LeaseToken)
	return claim, err
}

func (s *schedulerPreparationObserver) ReleaseMaintenanceTurn(ctx context.Context, turn topiccontract.MaintenanceTurn) error {
	err := s.MaintenanceRepository.ReleaseMaintenanceTurn(ctx, turn)
	s.finish(turn.LeaseToken)
	return err
}

func (s *schedulerPreparationObserver) finish(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if started, ok := s.started[token]; ok {
		s.turns = append(s.turns, float64(time.Since(started).Microseconds())/1000)
		delete(s.started, token)
	}
}

func (m *schedulerMeasurement) sample(f *ontologyFixture) {
	var rows []struct {
		Team  string
		Count int
	}
	err := f.admin.Raw(`SELECT team_id::text AS team,sum(n)::int AS count FROM (
		SELECT team_id,count(*) AS n FROM topic_maintenance_teams WHERE lease_until>clock_timestamp() GROUP BY team_id
		UNION ALL SELECT team_id,count(*) FROM topic_maintenance_batches
		WHERE status='running' AND lease_until>clock_timestamp() GROUP BY team_id) AS work GROUP BY team_id`).Scan(&rows).Error
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.Errors = append(m.Errors, err.Error())
		return
	}
	total := 0
	for _, row := range rows {
		total += row.Count
		m.MaxTeamAdmitted[row.Team] = max(m.MaxTeamAdmitted[row.Team], row.Count)
	}
	m.MaxAdmitted = max(m.MaxAdmitted, total)
	var duplicate bool
	err = f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM topic_maintenance_batches AS batch,
		jsonb_array_elements(batch.sources) AS source WHERE batch.status='running' AND batch.lease_until>clock_timestamp()
		GROUP BY batch.team_id,source->>'kind',source->>'id' HAVING count(*)>1)`).Row().Scan(&duplicate)
	if err != nil {
		m.Errors = append(m.Errors, err.Error())
	} else if duplicate {
		m.Errors = append(m.Errors, "a stable source identity belongs to multiple live batches")
	}
}

func schedulerTopic(t *testing.T, f *ontologyFixture) topiccontract.Record {
	t.Helper()
	handle := f.organizationEvidence(t, len(f.owners)-1, "Scheduler project uses PostgreSQL.", nil)
	topic := testTopic("scheduler-topic")
	assignment := topiccontract.Record{ID: uuid.NewString(), Kind: topiccontract.AssignmentKind, Assignment: &topiccontract.Assignment{Source: handle, DefinitionID: topic.ID}, Sources: []topiccontract.SourceDependency{f.source(t, handle)}}
	_, err := f.store.PublishAutomatic(context.Background(), f.team, testPublication(uuid.NewString(), 0, topiccontract.Change{Record: topic}, topiccontract.Change{Record: assignment}))
	require.NoError(t, err)
	return topic
}

func schedulerConfig(t *testing.T, f *ontologyFixture, global, team int) *settings.AppConfigServiceImpl {
	t.Helper()
	return concurrencyConfig(t, f, global, team)
}

type schedulerAdmissionObserver struct {
	modelprovider.StructuredTransport
	observe func(context.Context)
}

func (observer schedulerAdmissionObserver) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	parent := ctx
	return observer.StructuredTransport.Complete(modelprovider.WithAdmissionCallback(ctx, func(admitted context.Context) error {
		if err := modelprovider.NotifyAdmission(parent); err != nil {
			return err
		}
		observer.observe(admitted)
		return admitted.Err()
	}), request)
}

func schedulerFixtureService(t *testing.T, f *ontologyFixture, config *settings.AppConfigServiceImpl, observe func(context.Context), repositories ...topiccontract.MaintenanceRepository) (*organization.MaintenanceService, func() int32) {
	t.Helper()
	var repository topiccontract.MaintenanceRepository = f.store
	if len(repositories) > 0 {
		repository = repositories[0]
	}
	limits := maintenanceFixtureLimits()
	transport, calls := assignmentTestTransport(t, nil, map[string]int{"prompt_tokens": 40, "completion_tokens": 20, "total_tokens": 60})
	if observe != nil {
		transport = schedulerAdmissionObserver{StructuredTransport: transport, observe: observe}
	}
	assigner := organization.NewAssignmentService(f.store, config, transport, nil, limits, "fixture-model", nil)
	communityTransport, _ := cohortTopicTransport(t, "fixture-model")
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{Repository: repository, Config: config, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
		Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *organization.Service {
			return organization.NewService(f.store, assessment.NewProvider(nil, model, limits, int(contextWindowTokens)))
		},
	}).WithTopicProcessing(assigner, assignmentOnlyStore{f.store}, f.store, organization.CommunityAssessor{Transport: communityTransport, Limits: limits}, nil)
	return service, calls.Load
}

func schedulerCanonical(t *testing.T, teams ...*ontologyFixture) string {
	t.Helper()
	var snapshots []map[string]string
	for _, team := range teams {
		snapshots = append(snapshots, team.canonicalSnapshot(t))
	}
	encoded, err := json.Marshal(snapshots)
	require.NoError(t, err)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func startScheduler(t *testing.T, service *organization.MaintenanceService, release func(), instances int) (context.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	for range instances {
		workers.Add(1)
		go func() {
			defer workers.Done()
			organization.NewMaintenanceScheduler(service, nil).Start(ctx)
		}()
	}
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	stop := func() {
		cancel()
		if release != nil {
			release()
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("mixed scheduler failed to join its workers")
		}
	}
	t.Cleanup(stop)
	return ctx, stop
}

func schedulerAssertDrained(t *testing.T, f *ontologyFixture) {
	t.Helper()
	var leases, batches int
	require.NoError(t, f.admin.Raw(`SELECT
		(SELECT count(*) FROM topic_maintenance_teams WHERE lease_until>clock_timestamp()),
		(SELECT count(*) FROM topic_maintenance_batches WHERE status='running')`).Row().Scan(&leases, &batches))
	require.Zero(t, leases)
	require.Zero(t, batches)
	status, err := f.store.MaintenanceStatus(context.Background(), time.Now())
	require.NoError(t, err)
	var pending int64
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_attempts WHERE reconciled_at IS NULL`).Row().Scan(&pending))
	require.Zero(t, pending)
	require.Equal(t, pending, status.Usage.UnreconciledAttempts)
	require.Zero(t, status.ActiveWork)
}

func schedulerProvider(m *schedulerMeasurement, f *ontologyFixture, entered chan<- struct{}, gate <-chan struct{}) func() {
	return func() {
		m.mu.Lock()
		if m.ProviderCalls == 0 {
			m.FirstDispatchMS = float64(time.Since(m.started).Microseconds()) / 1000
		}
		m.ProviderCalls++
		m.providers++
		m.MaxProviderOverlap = max(m.MaxProviderOverlap, m.providers)
		m.mu.Unlock()
		m.sample(f)
		select {
		case entered <- struct{}{}:
		default:
		}
		if gate != nil {
			<-gate
		} else {
			time.Sleep(200 * time.Millisecond)
		}
		m.mu.Lock()
		m.providers--
		m.mu.Unlock()
	}
}
