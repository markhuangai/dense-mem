package serverapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	postgresdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	searchapp "github.com/markhuangai/dense-mem/internal/search"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type telemetryPricingStub struct {
	err    error
	config domain.TelemetryPricingRuntimeConfig
}

type authorityCoverageStub struct {
	marker *domain.CompatibilityMarker
}

func (s authorityCoverageStub) GetLatestMarker(context.Context) (*domain.CompatibilityMarker, error) {
	return s.marker, nil
}

func (s telemetryPricingStub) TelemetryPricingRuntimeConfig(context.Context) (domain.TelemetryPricingRuntimeConfig, error) {
	return s.config, s.err
}

func (s telemetryPricingStub) CachedTelemetryPricingRuntimeConfig() (domain.TelemetryPricingRuntimeConfig, bool) {
	return s.config, true
}

type searchReconciliationCoverageStub struct {
	result searchapp.SearchReconciliationResult
	err    error
	called chan struct{}
}

func (s *searchReconciliationCoverageStub) Run(context.Context) (searchapp.SearchReconciliationResult, error) {
	if s.called != nil {
		select {
		case s.called <- struct{}{}:
		default:
		}
	}
	return s.result, s.err
}

func TestBootstrapWrappersAndEarlyServerGuards(t *testing.T) {
	bootstrap, err := ClassifyAuthority(context.Background(), authorityCoverageStub{marker: &domain.CompatibilityMarker{
		MarkerKind: domain.MigrationMarkerKindCutover,
		Version:    cutoverMarkerVersion,
		Status:     domain.MigrationMarkerCompatible,
	}})
	if err != nil || bootstrap.Mode != authorityActive {
		t.Fatalf("compatible authority = %+v, %v", bootstrap, err)
	}
	if _, err := ClassifyAuthority(context.Background(), nil); err == nil {
		t.Fatal("nil authority store was accepted")
	}
	if err := checkActiveAuthority(authorityBootstrap{}); err == nil {
		t.Fatal("inactive authority was accepted")
	}
	if err := RunActiveServer(context.Background(), context.Background(), config.Config{}, nil, nil, 0, authorityBootstrap{}, RuntimeOptions{}); err == nil {
		t.Fatal("nil postgres database was accepted")
	}
	t.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	t.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
	if err := RunFromEnvironment(context.Background(), RuntimeOptions{ValidateStartup: func(*config.Config) error { return errors.New("startup validation") }}); err == nil || !strings.Contains(err.Error(), "startup validation") {
		t.Fatalf("RunFromEnvironment validation error = %v", err)
	}
}

func TestCompositionHelpersCoverTelemetryAndMaintenanceBranches(t *testing.T) {
	logger := observability.New(0)
	disabled, err := buildTelemetryApplication(context.Background(), config.Config{}, telemetryPricingStub{}, nil, logger, nil)
	if err != nil || disabled.PricingRefreshEnabled || disabled.Reader != nil || disabled.Metrics == nil {
		t.Fatalf("disabled telemetry composition = %+v, %v", disabled, err)
	}
	unavailable, err := buildTelemetryApplication(context.Background(), config.Config{
		TelemetryEnabled: true,
		AIVerifierModel:  "configured-verifier",
	}, telemetryPricingStub{err: errors.New("pricing unavailable")}, nil, logger, observability.NewCredentialProtector())
	if err != nil || !unavailable.PricingRefreshEnabled || unavailable.Reader == nil || unavailable.ScrapeHandler == nil || unavailable.Prometheus == nil {
		t.Fatalf("telemetry composition with unavailable pricing = %+v, %v", unavailable, err)
	}
	rate := 2.0
	enabled, err := buildTelemetryApplication(context.Background(), config.Config{
		TelemetryEnabled: true,
		AIVerifierModel:  "configured-verifier",
	}, telemetryPricingStub{config: domain.TelemetryPricingRuntimeConfig{VerifierInputUSDPerMillionTokens: &rate}}, nil, logger, observability.NewCredentialProtector())
	if err != nil || !enabled.PricingRefreshEnabled || enabled.Reader == nil || enabled.ScrapeHandler == nil || enabled.Prometheus == nil {
		t.Fatalf("enabled telemetry composition = %+v, %v", enabled, err)
	}
	for _, model := range []string{"configured-verifier", "remember-override"} {
		observability.RecordAIOperationUsage(
			observability.WithAIOperation(context.Background(), observability.AIOperationSemanticAssessment, 1),
			enabled.Metrics,
			observability.AIOperationUsage{Component: observability.AIComponentVerifier, Model: model, InputTokens: 1_000_000, Source: observability.AITokenSourceProvider},
		)
	}
	recorder := httptest.NewRecorder()
	enabled.ScrapeHandler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recorder.Body.String()
	var configuredModelPriced, overrideModelUnpriced bool
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if strings.HasPrefix(fields[0], "densemem_ai_operation_cost_usd_total{") {
			if strings.Contains(line, "model=\"remember-override\"") {
				t.Fatalf("override model unexpectedly received the verifier rate: %s", line)
			}
			if strings.Contains(line, "model=\"configured-verifier\"") {
				if fields[1] != "2" {
					t.Fatalf("configured verifier cost = %s; want 2: %s", fields[1], line)
				}
				configuredModelPriced = true
			}
		}
		if strings.HasPrefix(fields[0], "densemem_ai_operation_unpriced_total{") &&
			strings.Contains(line, "model=\"remember-override\"") &&
			strings.Contains(line, "reason=\"missing_price\"") {
			overrideModelUnpriced = true
		}
	}
	if !configuredModelPriced || !overrideModelUnpriced {
		t.Fatalf("telemetry pricing did not separate configured and override models: %s", body)
	}
	if buildTraceStore(nil, nil) == nil || buildContextApplication(nil, logger) == nil || buildRememberAttemptDiagnostics(nil) == nil {
		t.Fatal("maintenance composition returned nil service")
	}
	if _, _, err := buildSearchRepositoryApplication(context.Background(), config.Config{}, &postgres.DB{}, nil, nil); err == nil {
		t.Fatal("missing knowledge owner was accepted")
	}
	knowledge := knowledgepostgres.NewStore(nil, nil)
	searchStore, _, err := buildSearchRepositoryApplication(context.Background(), config.Config{AIEmbeddingModel: "model", AIEmbeddingDimensions: 2}, &postgres.DB{}, nil, knowledge)
	if err == nil || searchStore != nil || !strings.Contains(err.Error(), "database") {
		t.Fatalf("invalid search database result = %v, store=%v", err, searchStore)
	}
	if got := closeOptionalListener(nil); got != nil {
		t.Fatalf("nil control listener close = %v", got)
	}
	if !isExpectedServerClose(nil) || !isExpectedServerClose(http.ErrServerClosed) || isExpectedServerClose(errors.New("unexpected")) {
		t.Fatal("server close classification was incorrect")
	}
}

func TestSearchReconciliationRunnerHandlesSuccessFailureAndCancellation(t *testing.T) {
	for name, stub := range map[string]*searchReconciliationCoverageStub{
		"success": {result: searchapp.SearchReconciliationResult{Skipped: true}, called: make(chan struct{}, 1)},
		"failure": {result: searchapp.SearchReconciliationResult{ErrorCode: "failed"}, err: errors.New("repair failed"), called: make(chan struct{}, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go startSearchReconciliation(ctx, stub, observability.New(0))
			select {
			case <-stub.called:
				cancel()
			case <-time.After(time.Second):
				t.Fatal("reconciliation runner was not called")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	startSearchReconciliation(ctx, nil, nil)
}

func TestRedisBackendFailureIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := buildRedisBackend(ctx, config.Config{RedisAddr: "127.0.0.1:1"}); err == nil {
		t.Fatal("unreachable Redis backend was accepted")
	}
}

func TestRunFromEnvironmentStopsAtLogLevelAndDatabaseBoundaries(t *testing.T) {
	t.Setenv("POSTGRES_DSN", "postgres://user:pass@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
	t.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
	t.Setenv("LOG_LEVEL", "not-a-level")
	if err := RunFromEnvironment(context.Background(), RuntimeOptions{ValidateStartup: func(*config.Config) error { return nil }}); err == nil || !strings.Contains(err.Error(), "parse log level") {
		t.Fatalf("invalid log level error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	t.Setenv("LOG_LEVEL", "info")
	if err := RunFromEnvironment(ctx, RuntimeOptions{ValidateStartup: func(*config.Config) error { return nil }}); err == nil || !strings.Contains(err.Error(), "connect to postgres") {
		t.Fatalf("database connection error = %v", err)
	}
}

func TestRunMigrationControlRetirementStopsAtLogLevelAndDatabaseBoundaries(t *testing.T) {
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	t.Setenv("POSTGRES_DSN", "postgres://user:pass@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
	t.Setenv("LOG_LEVEL", "not-a-level")
	if err := RunMigrationControlRetirement(context.Background()); err == nil || !strings.Contains(err.Error(), "parse log level") {
		t.Fatalf("invalid log level error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	t.Setenv("LOG_LEVEL", "info")
	if err := RunMigrationControlRetirement(ctx); err == nil || !strings.Contains(err.Error(), "connect to postgres") {
		t.Fatalf("database connection error = %v", err)
	}
	if slog.Default() != previousLogger {
		t.Fatal("migration retirement changed the process-global standard logger")
	}
}

func TestLogMigrationFailureUsesRootErrorEvent(t *testing.T) {
	var output bytes.Buffer
	logger := observability.NewWithHandler(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logMigrationFailure(context.Background(), logger, "up", errors.New("migration failed"))

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("migration failure log is not JSON: %v", err)
	}
	if record["msg"] != "postgres migrations failed" {
		t.Fatalf("migration failure message = %v", record["msg"])
	}
	if record["level"] != "ERROR" {
		t.Fatalf("migration failure level = %v, want ERROR", record["level"])
	}
	if record["direction"] != "up" || record["error"] != "migration failed" {
		t.Fatalf("migration failure fields = %#v", record)
	}
}

func TestPublicBaseURLCutoverFailureIsDiagnosableFromProtectedLog(t *testing.T) {
	const secret = "cutover-test-presented-authentication"
	var output bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(secret), &output)
	ctx := observability.WithAuthenticationSecrets(context.Background(), secret)
	failure := &postgres.PublicBaseURLCutoverError{
		ReasonCode: "public_base_url_conflict", Setting: domain.AppConfigSSOPublicBaseURL,
		Repair: "Set SSO_PUBLIC_BASE_URL to the existing MCP_PUBLIC_BASE_URL on the old release before retrying.",
	}
	logMigrationFailure(ctx, logger, "up", fmt.Errorf("%s: %w", secret, failure))
	var record map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &record))
	require.Equal(t, "ERROR", record["level"])
	require.Equal(t, "public_base_url_cutover", record["stage"])
	require.Equal(t, "public_base_url_conflict", record["reason_code"])
	require.Equal(t, domain.AppConfigSSOPublicBaseURL, record["setting"])
	require.Equal(t, failure.Repair, record["repair"])
	require.EqualValues(t, postgres.PublicBaseURLCutoverVersion, record["migration_version"])
	require.NotContains(t, output.String(), secret)
}

func TestMigrationRootLoggerProtectsConfiguredSecrets(t *testing.T) {
	postgresDSN := "postgres://user:postgres-secret@db.example/memory"
	logger, err := newRootLogger(config.Config{
		PostgresDSN:          postgresDSN,
		RedisPassword:        "redis-secret",
		AIAPIKey:             "embedding-secret",
		AIVerifierAPIKey:     "verifier-secret",
		ControlPortalToken:   "control-secret",
		TelemetryScrapeToken: "telemetry-secret",
	}, slog.LevelDebug)
	if err != nil {
		t.Fatal(err)
	}
	sink := &migrationRootLogSink{}
	if err := logger.AttachSink(sink); err != nil {
		t.Fatalf("attach migration root sink: %v", err)
	}
	logger.Error("migration failure", errors.New(postgresDSN),
		observability.String("postgres_password", "postgres-secret"),
		observability.String("redis_password", "redis-secret"),
		observability.String("api_key", "embedding-secret"),
	)
	if len(sink.records) != 1 {
		t.Fatalf("migration root records = %d, want 1", len(sink.records))
	}
	encoded, err := json.Marshal(sink.records[0])
	if err != nil {
		t.Fatalf("marshal migration root record: %v", err)
	}
	for _, secret := range []string{postgresDSN, "postgres-secret", "redis-secret", "embedding-secret", "verifier-secret", "control-secret", "telemetry-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("migration root record exposed %q: %s", secret, encoded)
		}
	}
}

func TestRootProtectorProtectsPostgresPasswords(t *testing.T) {
	for _, test := range []struct {
		name, dsn, password string
	}{
		{"URL", "postgres://user:database-secret@localhost/memory?sslmode=disable", "database-secret"},
		{"escaped URL", "postgres://user:database%20p%40ss%3A%2F%25@localhost/memory?sslmode=disable", "database p@ss:/%"},
		{"keyword", `host=localhost user=user password='database p\'ass\\word' dbname=memory sslmode=disable`, `database p'ass\word`},
	} {
		t.Run(test.name, func(t *testing.T) {
			protector, err := newRootProtector(config.Config{PostgresDSN: test.dsn})
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]string{"details": test.password, "evidence": "ordinary admitted text"})
			if err != nil {
				t.Fatal(err)
			}
			protected, reason := protector.ProtectDiagnosticBytes(body, 1024)
			if reason != observability.CredentialProtectionAvailable {
				t.Fatalf("capture unavailable: %v", reason)
			}
			var capture map[string]string
			if err := json.Unmarshal(protected, &capture); err != nil {
				t.Fatal(err)
			}
			if capture["details"] != observability.CredentialProtectionRedacted || capture["evidence"] != "ordinary admitted text" {
				t.Fatalf("protected capture = %#v", capture)
			}
		})
	}
}

func TestRootLoggerRejectsInvalidPostgresDSNWithoutExposingIt(t *testing.T) {
	dsn := "postgres://user:private%zz@localhost/memory"
	logger, err := newRootLogger(config.Config{PostgresDSN: dsn}, slog.LevelDebug)
	var validationError *config.ValidationError
	if logger != nil || !errors.As(err, &validationError) || validationError.Field != "POSTGRES_DSN" {
		t.Fatalf("invalid DSN result = %v, %v", logger, err)
	}
	if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), dsn) {
		t.Fatalf("configuration error exposes connection credentials: %v", err)
	}
}

type migrationRootLogSink struct {
	records []observability.LogRecord
}

func (s *migrationRootLogSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}

func TestRunActiveServerBootGuardsWithRealGORMWrapper(t *testing.T) {
	pgDB, mock, cleanup := coveragePostgresDB(t)
	defer cleanup()
	cfg := config.Config{
		AIAPIURL:                "http://embedding.example",
		AIAPIKey:                "embedding-key",
		AIEmbeddingModel:        "embedding-model",
		AIEmbeddingDimensions:   2,
		AIVerifierAPIURL:        "http://verifier.example",
		AIVerifierAPIKey:        "verifier-key",
		AIVerifierModel:         "verifier-model",
		ControlPortalToken:      "control-token",
		SSEMaxConcurrentStreams: 1,
	}
	logger := observability.New(0)
	if err := RunActiveServer(context.Background(), context.Background(), cfg, pgDB, logger, 0, authorityBootstrap{}, RuntimeOptions{}); err == nil || !strings.Contains(err.Error(), "active boot blocked") {
		t.Fatalf("inactive authority boot error = %v", err)
	}
	authority := authorityBootstrap{Mode: authorityActive, ReadinessMessage: "ready", Marker: &domain.CompatibilityMarker{MarkerKind: domain.MigrationMarkerKindCutover, Version: cutoverMarkerVersion, Status: domain.MigrationMarkerCompatible}}
	if err := RunActiveServer(context.Background(), context.Background(), cfg, pgDB, logger, 0, authority, RuntimeOptions{ /* RLS is supplied through the composition boundary below. */ }); err == nil || !strings.Contains(err.Error(), "active search bootstrap blocked") {
		t.Fatalf("search bootstrap error = %v", err)
	}
	_ = mock
}

func coveragePostgresDB(t *testing.T) (*postgres.DB, sqlmock.Sqlmock, func()) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectPing().WillReturnError(nil)
	gdb, err := gorm.Open(postgresdriver.New(postgresdriver.Config{Conn: sqlDB, PreferSimpleProtocol: true}), &gorm.Config{})
	if err != nil {
		sqlDB.Close()
		t.Fatal(err)
	}
	wrapped := &postgres.DB{}
	setUnexported := func(name string, value any) {
		field := reflect.ValueOf(wrapped).Elem().FieldByName(name)
		reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
	}
	setUnexported("db", gdb)
	setUnexported("sqlDB", sqlDB)
	return wrapped, mock, func() { _ = sqlDB.Close() }
}

func TestTelemetryCompositionUsesConfiguredQueryAdapter(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				query := r.FormValue("query")
				if !strings.Contains(query, `job="composition-job"`) {
					t.Errorf("configured job missing from %q", query)
				}
				if partial && strings.Contains(query, "status_class") {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.URL.Path == "/api/v1/query_range" {
					_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[1770000000,"7"]]}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"value":[1770000000,"7"]}]}}`))
			}))
			defer server.Close()
			composed, err := buildTelemetryApplication(context.Background(), config.Config{TelemetryEnabled: true, TelemetryPrometheusURL: " " + server.URL + "/ ", TelemetryPrometheusJob: "composition-job", TelemetryQueryTimeoutSeconds: 1}, telemetryPricingStub{}, nil, observability.New(0), observability.NewCredentialProtector())
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := composed.Reader.Snapshot(context.Background(), operations.TelemetryFilter{Window: "15m", Scope: "system"})
			if err != nil {
				t.Fatal(err)
			}
			if requests.Load() == 0 {
				t.Fatal("composed reader did not use HTTP adapter")
			}
			var found bool
			for _, card := range snapshot.WindowedCards {
				if card.ID == "http_requests" {
					found = card.Status == operations.TelemetryItemReady && card.Value == 7
				}
				if partial && card.ID == "http_errors" && card.ReasonCode != "query_failed" {
					t.Fatalf("partial failure lost: %+v", card)
				}
			}
			if !found {
				t.Fatalf("HTTP adapter result missing: %+v", snapshot)
			}
		})
	}
}
