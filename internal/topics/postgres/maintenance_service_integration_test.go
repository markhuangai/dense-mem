//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpostgres "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/settings"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type assignmentTestRequest struct {
	RequestID string             `json:"request_id"`
	Evidence  string             `json:"evidence"`
	Topics    []assignment.Topic `json:"topics"`
}

type assignmentTestAnswer struct {
	RequestID string              `json:"request_id"`
	Status    string              `json:"status"`
	Matches   []map[string]string `json:"matches"`
	Proposals []map[string]string `json:"proposals"`
}

func assignedTestAnswer(request assignmentTestRequest) assignmentTestAnswer {
	answer := assignmentTestAnswer{RequestID: request.RequestID, Status: "assigned", Matches: []map[string]string{}, Proposals: []map[string]string{}}
	if len(request.Topics) > 0 {
		answer.Matches = append(answer.Matches, map[string]string{"id": request.Topics[0].ID, "quote": request.Evidence})
	} else {
		answer.Proposals = append(answer.Proposals, map[string]string{"label": "Topic " + request.RequestID, "description": "Fixture Topic", "quote": request.Evidence})
	}
	return answer
}

func assignmentTestTransport(t *testing.T, edit func(assignmentTestRequest, *assignmentTestAnswer), usage map[string]int) (modelprovider.StructuredTransport, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var envelope struct {
			Messages []modelprovider.Message `json:"messages"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&envelope))
		require.GreaterOrEqual(t, len(envelope.Messages), 2)
		var input assignmentTestRequest
		require.NoError(t, json.Unmarshal([]byte(envelope.Messages[1].Content), &input))
		require.NotEmpty(t, input.Evidence)
		answer := assignedTestAnswer(input)
		if edit != nil {
			edit(input, &answer)
		}
		body, err := json.Marshal(answer)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		result := map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(body)}}}}
		if usage != nil {
			result["usage"] = usage
		}
		if err := json.NewEncoder(w).Encode(result); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: "synthetic-provider-key", AIVerifierModel: "fixture-model", AIVerifierMaxConcurrency: 64}
	return structured.NewOpenAI(cfg, server.Client()), calls
}

func maintenanceServiceFixture(t *testing.T, f *ontologyFixture, config *settings.AppConfigServiceImpl, edit func(assignmentTestRequest, *assignmentTestAnswer), audits ...organization.MaintenanceAuditPreparer) (*organization.MaintenanceService, func() int32) {
	t.Helper()
	var audit organization.MaintenanceAuditPreparer
	if len(audits) > 0 {
		audit = audits[0]
	}
	const fixtureModel = "fixture-model"
	transport, calls := assignmentTestTransport(t, edit, nil)
	limits := maintenanceFixtureLimits()
	assigner := organization.NewAssignmentService(f.store, config, transport, nil, limits, fixtureModel, nil)
	communityTransport, _ := cohortTopicTransport(t, fixtureModel)
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Config: config, Audit: audit, DefaultModel: fixtureModel, ProviderTimeout: time.Minute,
		Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *organization.Service {
			return organization.NewService(f.store, assessment.NewProvider(nil, model, limits, int(contextWindowTokens)))
		},
	}).WithTopicProcessing(assigner, assignmentOnlyStore{f.store}, f.store, organization.CommunityAssessor{Transport: communityTransport, Limits: limits}, nil)
	return service, calls.Load
}

type cancelledClaimRepository struct {
	topic.MaintenanceRepository
	cancel context.CancelFunc
	turn   *topic.MaintenanceTurn
}

func (r *cancelledClaimRepository) ClaimMaintenanceTurn(ctx context.Context, window string, now time.Time, lease time.Duration) (*topic.MaintenanceTurn, error) {
	turn, err := r.MaintenanceRepository.ClaimMaintenanceTurn(ctx, window, now, lease)
	if err != nil || turn == nil {
		return turn, err
	}
	r.turn = turn
	r.cancel()
	return turn, ctx.Err()
}

func TestOntologyMaintenanceClaimErrorReleasesReturnedTurn(t *testing.T) {
	for _, kind := range []string{"scheduled", "run"} {
		t.Run(kind, func(t *testing.T) {
			f := newOrganizationFixture(t)
			f.organizationEvidence(t, 0, "Claim acknowledgement cancellation.", nil)
			before := f.canonicalSnapshot(t)
			config := schedulerConfig(t, f, 1, 1)
			window := maintenanceWindow(t, f, config)
			if kind == "run" {
				_, err := f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{Action: "run", OperationKey: uuid.NewString(), MaxBatches: 1}, time.Now().UTC(), nil)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// A committed claim can lose its acknowledgement when its caller is cancelled.
			repository := &cancelledClaimRepository{MaintenanceRepository: f.store, cancel: cancel}
			service, calls := schedulerFixtureService(t, f, config, nil, repository)
			_, err := service.RunTurn(ctx)
			require.ErrorIs(t, err, context.Canceled)
			require.NotNil(t, repository.turn)
			var active int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_teams WHERE team_id=?::uuid AND lease_token=?::uuid AND lease_until>clock_timestamp()`, f.team, repository.turn.LeaseToken).Row().Scan(&active))
			require.Zero(t, active, "a returned preparation handle must be released even when claim acknowledgement fails")
			var status, failure, claimedKind string
			require.NoError(t, f.admin.Raw(`SELECT status,failure_code,kind FROM topic_maintenance_runs WHERE run_id=?::uuid`, repository.turn.RunID).Row().Scan(&status, &failure, &claimedKind))
			require.Equal(t, kind, claimedKind)
			require.Equal(t, "pending", status)
			require.Empty(t, failure)
			next, err := f.store.ClaimMaintenanceTurn(context.Background(), window.ID, time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, repository.turn.RunID, next.RunID)
			require.NoError(t, f.store.ReleaseMaintenanceTurn(context.Background(), *next))
			require.Zero(t, calls())
			require.Equal(t, before, f.canonicalSnapshot(t))
		})
	}
}

func TestOntologyMaintenanceOperatorHTTPAndScheduler(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	before := f.canonicalSnapshot(t)
	appConfig := maintenanceSettings(t, f)
	service, calls := maintenanceServiceFixture(t, f, appConfig, nil, auditapp.New(auditpostgres.NewStore(f.app, f.rls)))
	const token = "synthetic-maintenance-control"
	portal, err := densehttp.NewControlPortalServerWithServices(&config.Config{ControlPortalToken: token}, nil, nil, nil,
		densehttp.ControlPortalServices{TopicMaintenance: service, Config: appConfig}, densehttp.HealthConfig{}, nil)
	require.NoError(t, err)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/control/api"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		portal.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder, value any) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var envelope struct{ Data json.RawMessage }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.NoError(t, json.Unmarshal(envelope.Data, value))
	}
	var configured domain.TopicMaintenanceSettings
	decode(request(http.MethodGet, "/config/topic-maintenance", ""), &configured)
	require.True(t, configured.Effective.Enabled)
	decode(request(http.MethodPatch, "/config/topic-maintenance", `{"items":[{"key":"TOPIC_MAINTENANCE_CADENCE_HOURS","value":"24"}]}`), &configured)
	require.Equal(t, 24, configured.Effective.CadenceHours)
	for _, item := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/topic-maintenance/runs", `{"operation_key":"invalid-bound","max_batches":101}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/topic-maintenance/runs", `{"operation_key":"unknown-field","team_id":"untrusted"}`, http.StatusUnprocessableEntity},
		{http.MethodGet, "/topic-maintenance/runs?limit=invalid", "", http.StatusUnprocessableEntity},
		{http.MethodGet, "/topic-maintenance/runs?unexpected=1", "", http.StatusUnprocessableEntity},
		{http.MethodPost, "/topic-maintenance/runs/invalid/retry", `{"operation_key":"invalid-run"}`, http.StatusBadRequest},
		{http.MethodPatch, "/config/topic-maintenance", `{"items":[{"key":"TOPIC_MAINTENANCE_MODEL","value":"a"},{"key":"TOPIC_MAINTENANCE_MODEL","value":"b"}]}`, http.StatusUnprocessableEntity},
	} {
		rec := request(item.method, item.path, item.body)
		require.Equal(t, item.status, rec.Code, "%s %s: %s", item.method, item.path, rec.Body.String())
	}
	var command topic.MaintenanceRun
	decode(request(http.MethodPost, "/topic-maintenance/pause", `{"operation_key":"http-pause"}`), &command)
	var status topic.MaintenanceStatus
	decode(request(http.MethodGet, "/topic-maintenance/status", ""), &status)
	require.True(t, status.Paused)
	require.Equal(t, http.StatusConflict, request(http.MethodPost, "/topic-maintenance/runs", `{"operation_key":"paused-run"}`).Code)
	require.Zero(t, calls())
	decode(request(http.MethodPost, "/topic-maintenance/resume", `{"operation_key":"http-resume"}`), &command)
	decode(request(http.MethodPost, "/topic-maintenance/runs", `{"operation_key":"http-run","max_batches":1}`), &command)
	var replay topic.MaintenanceRun
	decode(request(http.MethodPost, "/topic-maintenance/runs", `{"operation_key":"http-run","max_batches":1}`), &replay)
	require.Equal(t, command, replay)
	decode(request(http.MethodGet, "/topic-maintenance/status", ""), &status)
	require.Equal(t, http.StatusNotFound, request(http.MethodPost, "/topic-maintenance/allowances", `{"operation_key":"retired"}`).Code)
	require.Equal(t, http.StatusUnprocessableEntity, request(http.MethodPatch, "/config/topic-maintenance", `{"items":[{"key":"TOPIC_MAINTENANCE_INPUT_TOKENS","value":"1"}]}`).Code)

	var runs topic.MaintenanceRunPage
	decode(request(http.MethodGet, "/topic-maintenance/runs?limit=1", ""), &runs)
	require.Len(t, runs.Runs, 1)
	require.NotEmpty(t, runs.NextCursor)
	decode(request(http.MethodGet, "/topic-maintenance/runs?cursor="+runs.NextCursor, ""), &runs)
	require.NotEmpty(t, runs.Runs)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		organization.NewMaintenanceScheduler(service, nil).Start(ctx)
	}()
	defer func() { cancel(); <-finished }()
	require.Eventually(t, func() bool {
		current, err := service.Status(context.Background())
		return err == nil && current.DiscoveryComplete && current.Counts.Organized == 1
	}, 10*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance scheduler failed to release its workers after cancellation")
	}
	require.Positive(t, calls())
	decode(request(http.MethodGet, "/topic-maintenance/status", ""), &status)
	require.Greater(t, status.Usage.UnavailableUsageAttempts, int64(0))
	require.Equal(t, before, f.canonicalSnapshot(t))
	var auditCount int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM audit_log WHERE operation='TOPIC_MAINTENANCE_COMMAND'`).Row().Scan(&auditCount))
	require.GreaterOrEqual(t, auditCount, 4)
	var diagnostic strings.Builder
	organization.NewMaintenanceScheduler(service, slog.New(slog.NewTextHandler(&diagnostic, nil))).Start(ctx)
	require.Contains(t, diagnostic.String(), "configuration_unavailable")
	failed := httptest.NewRequest(http.MethodGet, "/control/api/topic-maintenance/status", nil).WithContext(ctx)
	failed.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	portal.ServeHTTP(rec, failed)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestOntologyMaintenanceCommandAuditIsAtomic(t *testing.T) {
	f := newOrganizationFixture(t)
	config := maintenanceSettings(t, f)
	service, _ := maintenanceServiceFixture(t, f, config, nil, auditapp.New(auditpostgres.NewStore(f.app, f.rls)))
	ctx := context.Background()
	assertRolledBack := func(t *testing.T, operationKey string, paused bool) {
		t.Helper()
		var storedPaused bool
		require.NoError(t, f.admin.Raw(`SELECT paused FROM topic_maintenance_state WHERE singleton`).Row().Scan(&storedPaused))
		require.Equal(t, paused, storedPaused)
		var commands int
		require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_runs WHERE operation_key=?`, operationKey).Row().Scan(&commands))
		require.Zero(t, commands, "failed audit must not leave a durable operator command")
	}
	t.Run("database_failure", func(t *testing.T) {
		require.NoError(t, f.admin.Exec(`CREATE FUNCTION reject_maintenance_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.operation='TOPIC_MAINTENANCE_COMMAND' THEN RAISE EXCEPTION 'maintenance audit fixture failure'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER reject_maintenance_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION reject_maintenance_audit()`).Error)
		defer func() {
			require.NoError(t, f.admin.Exec(`DROP TRIGGER reject_maintenance_audit ON audit_log; DROP FUNCTION reject_maintenance_audit()`).Error)
		}()
		maintenanceWindow(t, f, config)
		for _, action := range []string{"pause", "resume", "run"} {
			paused := action == "resume"
			require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_state SET paused=? WHERE singleton`, paused).Error)
			key := "audit-failure-" + action
			command := domain.TopicMaintenanceCommand{Action: action, OperationKey: key}
			_, err := service.Command(ctx, command, "192.0.2.20", "atomic-audit")
			require.Error(t, err)
			var auditFailure *organization.OrganizationError
			require.ErrorAs(t, err, &auditFailure)
			require.Equal(t, "audit_unavailable", auditFailure.Code)
			assertRolledBack(t, key, paused)
			status, err := service.Status(ctx)
			require.NoError(t, err)
			require.Zero(t, status.Usage.Attempts)
		}
	})
	t.Run("cancellation_during_audit", func(t *testing.T) {
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_state SET paused=false WHERE singleton`).Error)
		require.NoError(t, f.admin.Exec(`CREATE FUNCTION block_maintenance_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.operation='TOPIC_MAINTENANCE_COMMAND' THEN PERFORM pg_advisory_xact_lock(243541); END IF; RETURN NEW; END $$;
		CREATE TRIGGER block_maintenance_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION block_maintenance_audit()`).Error)
		defer func() {
			require.NoError(t, f.admin.Exec(`DROP TRIGGER block_maintenance_audit ON audit_log; DROP FUNCTION block_maintenance_audit()`).Error)
		}()
		db, err := f.admin.DB()
		require.NoError(t, err)
		blocker, err := db.Conn(ctx)
		require.NoError(t, err)
		defer blocker.Close()
		_, err = blocker.ExecContext(ctx, `SELECT pg_advisory_lock(243541)`)
		require.NoError(t, err)
		defer func() {
			_, err := blocker.ExecContext(ctx, `SELECT pg_advisory_unlock(243541)`)
			require.NoError(t, err)
		}()
		commandCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		finished := make(chan error, 1)
		go func() {
			_, err := service.Command(commandCtx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: "cancel-audit"}, "192.0.2.20", "atomic-audit")
			finished <- err
		}()
		require.Eventually(t, func() bool {
			var blocked bool
			err := f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event='advisory' AND query LIKE '%INSERT INTO audit_log%')`).Row().Scan(&blocked)
			return err == nil && blocked
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		select {
		case err := <-finished:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("command did not cancel while its audit insert was blocked")
		}
		assertRolledBack(t, "cancel-audit", false)
	})
	require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_state SET paused=false WHERE singleton`).Error)
	command := domain.TopicMaintenanceCommand{Action: "pause", OperationKey: "successful-atomic-audit"}
	first, err := service.Command(ctx, command, "192.0.2.20", "atomic-audit")
	require.NoError(t, err)
	replay, err := service.Command(ctx, command, "192.0.2.20", "atomic-audit")
	require.NoError(t, err)
	require.Equal(t, first, replay)
	var audits int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM audit_log WHERE operation='TOPIC_MAINTENANCE_COMMAND' AND entity_id=? AND metadata->>'operation_key'=? AND actor_role='control' AND client_ip='192.0.2.20' AND correlation_id='atomic-audit'`, first.ID, command.OperationKey).Row().Scan(&audits))
	require.Equal(t, 2, audits, "both accepted requests retain their audit entry and one idempotent command result")
}

func maintenanceFixtureLimits() assessor.SemanticAssessmentLimits {
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.MaxOutputTokens = 4096
	return limits
}

func TestOntologyMaintenanceProviderFailureReleasesCapacity(t *testing.T) {
	for _, mode := range []string{"throttled", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			f := newOrganizationFixture(t)
			f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
			configured := maintenanceSettings(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var failed atomic.Bool
			failed.Store(true)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if failed.Load() {
					if mode == "cancelled" {
						// HTTP/1 observes client disconnects after the request body has been consumed.
						_, err := io.Copy(io.Discard, r.Body)
						require.NoError(t, err)
						cancel()
						<-r.Context().Done()
						return
					}
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				var envelope struct {
					Messages []struct{ Role, Content string }
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&envelope))
				var input assignmentTestRequest
				require.NoError(t, json.Unmarshal([]byte(envelope.Messages[1].Content), &input))
				body, err := json.Marshal(assignedTestAnswer(input))
				require.NoError(t, err)
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(body)}}}}))
			}))
			t.Cleanup(server.Close)
			limits := maintenanceFixtureLimits()
			cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: "synthetic-provider-key", AIVerifierModel: "fixture-model"}
			transport := structured.NewOpenAI(cfg, server.Client())
			assigner := organization.NewAssignmentService(f.store, configured, transport, nil, limits, cfg.AIVerifierModel, nil)
			service := organization.NewMaintenanceService(organization.MaintenanceDependencies{Repository: f.store, Config: configured, ProviderTimeout: time.Minute,
				Organizer: func(model string, capacity int64, accounting assessment.AttemptAccounting) *organization.Service {
					return organization.NewService(f.store, assessment.NewProviderWithAccounting(transport, model, limits, accounting, int(capacity)))
				}}).WithTopicProcessing(assigner, assignmentOnlyStore{f.store}, nil, organization.CommunityAssessor{}, nil)
			before := f.canonicalSnapshot(t)
			var failure error
			for range 10 {
				_, failure = service.RunTurn(ctx)
				if failure != nil {
					break
				}
			}
			require.Error(t, failure)
			if mode == "cancelled" {
				require.ErrorIs(t, failure, context.Canceled)
			} else {
				require.Equal(t, modelprovider.ProviderFailureClassRateLimited, modelprovider.ProviderFailureDetails(failure).Class)
			}
			require.EqualValues(t, 1, calls.Load())
			status, err := service.Status(context.Background())
			require.NoError(t, err)
			require.Zero(t, status.ActiveWork)
			require.Zero(t, status.Usage.UnreconciledAttempts)
			require.EqualValues(t, 1, status.Usage.UnavailableUsageAttempts)
			require.EqualValues(t, 1, status.Counts.Failed)
			require.Equal(t, before, f.canonicalSnapshot(t))
			failed.Store(false)
			other := maintenanceOtherTeam(t, f)
			other.organizationEvidence(t, 0, "Beacon uses SQLite.", nil)
			otherBefore := other.canonicalSnapshot(t)
			drainMaintenance(t, service)
			status, err = service.Status(context.Background())
			require.NoError(t, err)
			require.EqualValues(t, 1, status.Counts.Failed)
			require.Positive(t, status.Counts.Organized)
			require.Greater(t, calls.Load(), int32(1))
			require.Equal(t, before, f.canonicalSnapshot(t))
			require.Equal(t, otherBefore, other.canonicalSnapshot(t))
		})
	}
}

func TestOntologyMaintenanceDirectOrganizationRejectsMissingContext(t *testing.T) {
	f := newOrganizationFixture(t)
	source := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	before := f.canonicalSnapshot(t)
	for _, capacity := range []int{0, 1} {
		service := organization.NewService(f.store, assessment.NewProvider(nil, "fixture-model", maintenanceFixtureLimits(), capacity))
		_, err := service.Organize(context.Background(), f.team, topic.OrganizationInput{OperationKey: uuid.NewString(), Sources: []topic.SourceHandle{source}})
		require.ErrorIs(t, err, topic.ErrConfiguration)
		require.Zero(t, receiptCount(t, f))
		require.Equal(t, before, f.canonicalSnapshot(t))
	}
	t.Run("missing_assigner_finalizes_the_assignment", func(t *testing.T) {
		settings := maintenanceSettings(t, f)
		service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
			Repository: f.store, Config: settings, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
			Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *organization.Service {
				return organization.NewService(f.store, assessment.NewProvider(nil, model, maintenanceFixtureLimits(), int(capacity)))
			},
		})
		progress, err := service.RunTurn(t.Context())
		require.True(t, progress)
		require.ErrorIs(t, err, topic.ErrConfiguration)
		runStatus, err := service.Status(t.Context())
		require.NoError(t, err)
		require.EqualValues(t, 1, runStatus.Counts.Pending)
		require.Zero(t, runStatus.Counts.Failed)
		require.Zero(t, runStatus.ActiveWork)
		require.Zero(t, runStatus.Usage.Attempts)
		require.Zero(t, receiptCount(t, f))
		var status, code string
		require.NoError(t, f.admin.Raw(`SELECT status,failure_code FROM topic_maintenance_batches WHERE team_id=?::uuid`, f.team).Row().Scan(&status, &code))
		require.Equal(t, "completed", status)
		require.Equal(t, "configuration_invalid", code)
		require.Equal(t, before, f.canonicalSnapshot(t))
	})
}

func drainMaintenance(t *testing.T, service *organization.MaintenanceService) {
	t.Helper()
	for range 30 {
		progress, err := service.RunTurn(context.Background())
		require.NoError(t, err)
		if !progress {
			return
		}
	}
	t.Fatal("maintenance failed to quiesce within bounded turns")
}

func TestOntologyMaintenanceRegenerationFailureRetry(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	broken := true
	service, calls := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, response *assignmentTestAnswer) {
		if broken {
			response.Matches = nil
		}
	})
	ctx := context.Background()
	var failed bool
	for range 10 {
		_, err := service.RunTurn(ctx)
		if err != nil {
			failed = true
			break
		}
	}
	require.True(t, failed)
	require.EqualValues(t, 3, calls())
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Counts.Failed)
	require.True(t, status.LatestRun.Retryable)
	var count int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_attempts`).Row().Scan(&count))
	require.Equal(t, 3, count)
	require.Greater(t, status.Usage.UnavailableUsageAttempts, int64(0))
	for range 8 {
		_, err := service.RunTurn(ctx)
		require.NoError(t, err)
	}
	require.EqualValues(t, 3, calls(), "unchanged failed sources require explicit retry")
	broken = false
	var previousRun string
	require.NoError(t, f.admin.Raw(`SELECT last_run_id::text FROM topic_maintenance_sources WHERE team_id=?::uuid AND status='failed'`, f.team).Row().Scan(&previousRun))
	command := domain.TopicMaintenanceCommand{Action: "retry", OperationKey: "retry-failed", RetryRunID: previousRun, MaxBatches: 1}
	run, err := f.store.MaintenanceCommand(ctx, command, time.Now().UTC(), nil)
	require.NoError(t, err)
	replayed, err := f.store.MaintenanceCommand(ctx, command, time.Now().UTC(), nil)
	require.NoError(t, err)
	require.Equal(t, run.ID, replayed.ID)
	drainMaintenance(t, service)
	status, err = service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Counts.Organized)
	require.Zero(t, status.Counts.Failed)
	require.Equal(t, run.WindowID, status.Window.ID)
	require.EqualValues(t, 4, status.Usage.UnavailableUsageAttempts)
}

func TestOntologyMaintenanceProviderPauseDrain(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	service, calls := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, _ *assignmentTestAnswer) {
		_, err := f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{Action: "pause", OperationKey: "pause-during-provider"}, time.Now().UTC(), nil)
		require.NoError(t, err)
	})
	for range 10 {
		progress, err := service.RunTurn(context.Background())
		require.NoError(t, err)
		if calls() > 0 {
			require.True(t, progress)
			break
		}
	}
	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.True(t, status.Paused)
	require.EqualValues(t, 1, status.Counts.Organized)
	_, err = service.RunTurn(context.Background())
	require.ErrorIs(t, err, topic.ErrMaintenancePaused)
	require.EqualValues(t, 1, calls())
	page, err := f.store.ListRecords(context.Background(), f.team, topic.AssignmentKind, "", 20)
	require.NoError(t, err)
	require.Len(t, page.Records, 1)
	require.True(t, page.Records[0].Current)
}

func TestOntologyMaintenanceProviderDisableDrain(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	service, calls := maintenanceServiceFixture(t, f, config, func(_ assignmentTestRequest, _ *assignmentTestAnswer) {
		_, err := config.UpdateTopicMaintenanceSettings(context.Background(), map[string]string{domain.AppConfigTopicMaintenanceEnabled: "false"}, "control", "", "")
		require.NoError(t, err)
	})
	for range 10 {
		progress, err := service.RunTurn(context.Background())
		require.NoError(t, err)
		if calls() > 0 {
			require.True(t, progress)
			break
		}
	}
	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.False(t, status.PendingPolicy.Enabled)
	require.EqualValues(t, 1, status.Counts.Organized)
	progress, err := service.RunTurn(context.Background())
	require.NoError(t, err)
	require.False(t, progress)
	require.EqualValues(t, 1, calls())
	page, err := f.store.ListRecords(context.Background(), f.team, topic.AssignmentKind, "", 20)
	require.NoError(t, err)
	require.Len(t, page.Records, 1)
	require.True(t, page.Records[0].Current)
}

func TestOntologyMaintenanceAccountingFailurePreventsPublication(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	require.NoError(t, f.admin.Exec(`CREATE FUNCTION maintenance_test_reconcile_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture accounting failure'; END $$;
	 CREATE TRIGGER maintenance_test_reconcile_failure BEFORE UPDATE ON topic_maintenance_attempts FOR EACH ROW EXECUTE FUNCTION maintenance_test_reconcile_failure()`).Error)
	service, calls := maintenanceServiceFixture(t, f, config, nil)
	var failure error
	for range 10 {
		_, err := service.RunTurn(context.Background())
		if err != nil {
			failure = err
			break
		}
	}
	require.ErrorContains(t, failure, "fixture accounting failure")
	require.EqualValues(t, 1, calls())
	page, err := f.store.ListRecords(context.Background(), f.team, topic.AssignmentKind, "", 20)
	require.NoError(t, err)
	require.Empty(t, page.Records)
	status, err := service.Status(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Counts.Failed)
	require.Greater(t, status.Usage.UnreconciledAttempts, int64(0))
	require.False(t, status.CoverageComplete)
}

func TestOntologyMaintenanceContextConfigurationAndManualReuse(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	ctx := context.Background()
	_, err := config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceContextWindow: ""}, "control", "", "")
	require.NoError(t, err)
	service, calls := maintenanceServiceFixture(t, f, config, nil, auditapp.New(auditpostgres.NewStore(f.app, f.rls)))
	for _, value := range []string{"", "1"} {
		_, err := config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceContextWindow: value}, "control", "", "")
		require.NoError(t, err)
		progress, err := service.RunTurn(ctx)
		require.ErrorIs(t, err, topic.ErrConfiguration)
		require.False(t, progress)
		_, err = service.Command(ctx, domain.TopicMaintenanceCommand{OperationKey: uuid.NewString(), Action: "run"}, "", "")
		require.ErrorIs(t, err, topic.ErrConfiguration)
		status, err := service.Status(ctx)
		require.NoError(t, err)
		require.Equal(t, "configuration_invalid", status.ConfigurationError)
		require.Nil(t, status.Window)
		require.Zero(t, status.Counts.Failed)
		require.Zero(t, status.Usage.Attempts)
		require.Zero(t, calls())
	}
	_, err = config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceContextWindow: "300000"}, "control", "", "")
	require.NoError(t, err)
	manual, err := service.Command(ctx, domain.TopicMaintenanceCommand{OperationKey: uuid.NewString(), Action: "run"}, "", "")
	require.NoError(t, err)
	drainMaintenance(t, service)
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.ConfigurationError)
	require.Equal(t, manual.WindowID, status.Window.ID)
	require.EqualValues(t, 1, status.Counts.Organized)
	require.Positive(t, calls())
	t.Run("assignment uses the active window", testActiveAssignmentWindowPolicy)
	t.Run("parallel assignment renews the batch lease", testSequentialAssignmentLease)
}

type observedAssignmentTransport struct {
	modelprovider.StructuredTransport
	mu          sync.Mutex
	assignments []modelprovider.StructuredRequest
	delay       time.Duration
}

type assignmentOnlyStore struct {
	organization.IncrementalAssignments
}

func (t *observedAssignmentTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	if request.SchemaName != "topic_assignment_v1" {
		return t.StructuredTransport.Complete(ctx, request)
	}
	t.mu.Lock()
	t.assignments = append(t.assignments, request)
	t.mu.Unlock()
	result, err := t.StructuredTransport.Complete(ctx, request)
	if err != nil || t.delay <= 0 {
		return result, err
	}
	timer := time.NewTimer(t.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return result, nil
	case <-ctx.Done():
		return result, ctx.Err()
	}
}

func testActiveAssignmentWindowPolicy(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	settings := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, settings)
	ctx := context.Background()
	_, err := settings.UpdateTopicMaintenanceSettings(ctx, map[string]string{
		domain.AppConfigTopicMaintenanceModel:         "next-model",
		domain.AppConfigTopicMaintenanceContextWindow: "200000",
	}, "control", "", "")
	require.NoError(t, err)
	limits := assessor.DefaultSemanticAssessmentLimits()
	upstream, _ := cohortTopicTransport(t, window.Policy.Model)
	transport := &observedAssignmentTransport{StructuredTransport: upstream}
	assigner := organization.NewAssignmentService(f.store, settings, transport, nil, limits, window.Policy.Model, nil)
	service, _ := maintenanceServiceFixture(t, f, settings, nil)
	service.WithTopicProcessing(assigner, assignmentOnlyStore{f.store}, f.store, organization.CommunityAssessor{Transport: transport, Limits: limits}, nil)
	drainMaintenance(t, service)
	require.NotEmpty(t, transport.assignments)
	for _, request := range transport.assignments {
		require.Equal(t, window.Policy.Model, request.Model)
		require.Equal(t, limits.MaxInputTokens, request.MaxInputTokens)
	}
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, window.ID, status.Window.ID)
	require.EqualValues(t, 1, status.Counts.Organized)
}

func testSequentialAssignmentLease(t *testing.T) {
	f := newOrganizationFixture(t)
	for index := range topic.MaxOrganizationSources {
		f.organizationEvidence(t, 0, fmt.Sprintf("Archive entry %d has identifier %s.", index, uuid.NewString()), nil)
	}
	ctx := context.Background()
	settings := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, settings)
	limits := assessor.DefaultSemanticAssessmentLimits()
	upstream, _ := cohortTopicTransport(t, window.Policy.Model)
	transport := &observedAssignmentTransport{StructuredTransport: upstream, delay: time.Second}
	const providerTimeout = 2 * time.Second
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Config: settings, DefaultModel: window.Policy.Model, ProviderTimeout: providerTimeout,
		Organizer: func(model string, contextWindowTokens int64, accounting assessment.AttemptAccounting) *organization.Service {
			organizer, _ := organizationFixtureServiceWithAccounting(t, f, nil, nil, model, limits, accounting, int(contextWindowTokens))
			return organizer
		},
	})
	assigner := organization.NewAssignmentService(f.store, settings, transport, nil, limits, window.Policy.Model, nil)
	service.WithTopicProcessing(assigner, f.store, f.store, organization.CommunityAssessor{Transport: transport, Limits: limits}, nil)

	progress, err := service.RunTurn(ctx)
	require.NoError(t, err)
	require.True(t, progress)
	require.Len(t, transport.assignments, topic.MaxOrganizationSources)
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, topic.MaxOrganizationSources, status.Counts.Organized)
	require.Zero(t, status.Counts.Failed)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	var durationSeconds float64
	require.NoError(t, f.admin.Raw(`SELECT EXTRACT(EPOCH FROM lease_until-created_at)
		FROM topic_maintenance_batches WHERE team_id=?::uuid AND jsonb_array_length(sources)=?`,
		f.team, topic.MaxOrganizationSources).Row().Scan(&durationSeconds))
	require.Greater(t, durationSeconds, (3*providerTimeout + 15*time.Second).Seconds())
}

type partialAssignmentTransport struct {
	modelprovider.StructuredTransport
	failedText  string
	mutate      func(context.Context) error
	once        sync.Once
	mutationErr error
	fail        atomic.Bool
}

func (p *partialAssignmentTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	var input struct {
		Evidence string `json:"evidence"`
	}
	if request.SchemaName == "topic_assignment_v1" {
		if err := json.Unmarshal([]byte(request.Messages[1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
	}
	result, err := p.StructuredTransport.Complete(ctx, request)
	if err != nil {
		return result, err
	}
	if input.Evidence == p.failedText && p.fail.Load() {
		p.once.Do(func() { p.mutationErr = p.mutate(ctx) })
		if p.mutationErr != nil {
			return result, p.mutationErr
		}
		result.Content = `{}`
	}
	return result, nil
}

type partialAssignmentDecisions struct {
	failedText string
	fail       *atomic.Bool
	sizes      []int
}

func (p *partialAssignmentDecisions) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "partial-assignment", Effective: domain.DecisionTasks{TopicAssignment: true}}, nil
}

func (p *partialAssignmentDecisions) Decide(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	p.sizes = append(p.sizes, len(request.Groups))
	answers := make(map[string]modelprovider.DecisionAnswer)
	for _, group := range request.Groups {
		body, err := json.Marshal(group.Input)
		if err != nil {
			return modelprovider.DecisionResult{}, err
		}
		var input struct {
			Evidence string `json:"evidence"`
		}
		if err := json.Unmarshal(body, &input); err != nil {
			return modelprovider.DecisionResult{}, err
		}
		for _, question := range group.Questions {
			probability := 0.9
			if strings.HasSuffix(question.Name, "uncovered") && (input.Evidence != p.failedText || !p.fail.Load()) {
				probability = 0.1
			}
			answers[question.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionPredicate, Probability: &probability}
		}
	}
	return modelprovider.DecisionResult{Answers: answers}, nil
}

func TestTopicMaintenancePartialAssignmentCommitAndRetry(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	goodText := "Good PostgreSQL storage observation."
	staleText := "Stale PostgreSQL storage observation."
	failedText := "Failed PostgreSQL storage observation."
	good := f.organizationEvidence(t, 0, goodText, nil)
	stale := f.organizationEvidence(t, 0, staleText, nil)
	failed := f.organizationEvidence(t, 1, failedText, nil)
	definition := testTopic("postgresql")
	revalidationPublish(t, f, topic.Change{Record: definition})
	settings := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, settings)
	run, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "run", OperationKey: uuid.NewString(), MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	upstream, _ := cohortTopicTransport(t, window.Policy.Model)
	transport := &partialAssignmentTransport{StructuredTransport: upstream, failedText: failedText}
	transport.fail.Store(true)
	decisions := &partialAssignmentDecisions{failedText: failedText, fail: &transport.fail}
	transport.mutate = func(ctx context.Context) error {
		if err := f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error { return appendMaintenanceOccurrence(tx, f, stale) }); err != nil {
			return err
		}
		return f.store.withScope(ctx, f.team, false, func(tx *gorm.DB, fence scope) error { return refreshMaintenanceSource(tx, fence, stale, false) })
	}
	var logs bytes.Buffer
	limits := maintenanceFixtureLimits()
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Config: settings, DefaultModel: window.Policy.Model, Logger: logger,
		Organizer: func(model string, contextWindow int64, accounting assessment.AttemptAccounting) *organization.Service {
			organizer, _ := organizationFixtureServiceWithAccounting(t, f, nil, nil, model, limits, accounting, int(contextWindow))
			return organizer
		},
	})
	assigner := organization.NewAssignmentService(f.store, settings, transport, decisions, limits, window.Policy.Model, logger)
	service.WithTopicProcessing(assigner, f.store, nil, organization.CommunityAssessor{Transport: transport, Limits: limits}, decisions)
	progress, err := service.RunTurn(ctx)
	require.True(t, progress)
	require.Error(t, err)
	require.Equal(t, "organized", revalidationQueue(t, f, good).Status)
	require.Equal(t, "pending", revalidationQueue(t, f, stale).Status)
	require.Equal(t, "failed", revalidationQueue(t, f, failed).Status)
	var lastRun string
	require.NoError(t, f.admin.Raw(`SELECT last_run_id::text FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, failed.ID).Row().Scan(&lastRun))
	require.Equal(t, run.ID, lastRun)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.NotNil(t, status.LastSuccessfulProgress)
	retryable, err := f.store.MaintenanceRunRetryable(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, retryable)
	require.Contains(t, logs.String(), `"msg":"topic_maintenance.item_commit_rejected"`)
	require.Contains(t, logs.String(), `"msg":"topic_maintenance.batch_finalized"`)
	require.Contains(t, logs.String(), `"committed_count":1`)
	require.Contains(t, logs.String(), `"stale_count":1`)
	require.Contains(t, logs.String(), `"failed_count":1`)
	require.Contains(t, logs.String(), `"run_retryable":true`)
	require.Contains(t, logs.String(), `"preserved_decision_match_ids":["`+definition.ID+`"]`)
	transport.fail.Store(false)
	retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: run.ID, MaxBatches: 1}, time.Now(), nil)
	require.NoError(t, err)
	progress, err = service.RunTurn(ctx)
	require.True(t, progress)
	require.NoError(t, err)
	var selected []byte
	require.NoError(t, f.admin.Raw(`SELECT sources FROM topic_maintenance_batches WHERE run_id=?::uuid AND batch_kind='assignment'`, retry.ID).Row().Scan(&selected))
	var retried []topic.SourceHandle
	require.NoError(t, json.Unmarshal(selected, &retried))
	require.Equal(t, []topic.SourceHandle{failed}, retried)
	require.Equal(t, []int{3, 1}, decisions.sizes)
	require.Equal(t, "organized", revalidationQueue(t, f, good).Status)
	require.Equal(t, "organized", revalidationQueue(t, f, failed).Status)
	require.Equal(t, "pending", revalidationQueue(t, f, stale).Status)
}
