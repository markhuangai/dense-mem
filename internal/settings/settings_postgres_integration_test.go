//go:build integration

package settings_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"

	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpostgres "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/observability"
	settings "github.com/markhuangai/dense-mem/internal/settings"
	settingspostgres "github.com/markhuangai/dense-mem/internal/settings/postgres"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type settingsPostgresConfig struct{ dsn string }

func (c settingsPostgresConfig) GetPostgresDSN() string { return c.dsn }

func openSettingsPostgres(t *testing.T) (*gorm.DB, *storagepostgres.RLS, func()) {
	t.Helper()
	ctx := context.Background()
	dsn := storagepostgres.GetTestDSN()
	cleanupContainer := func() {}
	if strings.TrimSpace(dsn) == "" {
		if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
			if os.Getenv("DENSE_MEM_REQUIRE_POSTGRES_TESTS") == "1" {
				t.Fatal("Postgres is required for settings integration tests")
			}
			t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 to run settings PostgreSQL integration tests")
		}
		options := []testcontainers.ContainerCustomizer{
			tcpostgres.WithDatabase("testdb"),
			tcpostgres.WithUsername("testuser"),
			tcpostgres.WithPassword("testpass"),
			testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30 * time.Second)),
		}
		if networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")); networkName != "" {
			options = append(options, tcnetwork.WithNetworkName([]string{"postgres"}, networkName))
		}
		container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", options...)
		require.NoError(t, err)
		if networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")); networkName != "" {
			dsn = "postgres://testuser:testpass@postgres:5432/testdb?sslmode=disable"
		} else {
			dsn, err = container.ConnectionString(ctx, "sslmode=disable")
			require.NoError(t, err)
		}
		cleanupContainer = func() { _ = container.Terminate(context.Background()) }
	}
	db, err := storagepostgres.Open(ctx, settingsPostgresConfig{dsn: dsn})
	require.NoError(t, err)
	migrator, err := storagepostgres.NewMigrator(db)
	require.NoError(t, err)
	require.NoError(t, migrator.RunUp(ctx))
	rls := storagepostgres.NewRLS()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	return db, rls, func() {
		_ = sqlDB.Close()
		cleanupContainer()
	}
}

func newSettingsApplications(t *testing.T) (*gorm.DB, *settings.AppConfigServiceImpl, *settings.SecurityServiceImpl, func()) {
	t.Helper()
	db, rls, cleanup := openSettingsPostgres(t)
	appRepo := settingspostgres.NewAppConfigRepository(db, rls)
	securityRepo := settingspostgres.NewSecurityRepository(db, rls)
	audit := auditapp.New(auditpostgres.NewStore(db, rls))
	return db, settings.NewAppConfigService(appRepo, audit), settings.NewSecurityServiceWithDiagnostics(securityRepo, audit, settings.SecurityDiagnosticsOptions{Protector: observability.NewCredentialProtector("settings-token")}), cleanup
}

func controlRequest(e http.Handler, method, path, token, body string, remoteIPs ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	remoteIP := "192.0.2.44"
	if len(remoteIPs) > 0 && strings.TrimSpace(remoteIPs[0]) != "" {
		remoteIP = strings.TrimSpace(remoteIPs[0])
	}
	if strings.Contains(remoteIP, ":") {
		req.RemoteAddr = "[" + remoteIP + "]:1234"
	} else {
		req.RemoteAddr = remoteIP + ":1234"
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func uniqueSecurityTestIP() string {
	id := uuid.New()
	ip := fmt.Sprintf("2001:db8:%02x%02x:%02x%02x:%02x%02x:%02x%02x:%02x%02x:%02x%02x",
		id[0], id[1], id[2], id[3], id[4], id[5], id[6], id[7], id[8], id[9], id[10], id[11],
	)
	return net.ParseIP(ip).String()
}

func TestSettingsControlPortalPositiveAndDurableAudit(t *testing.T) {
	db, appService, securityService, cleanup := newSettingsApplications(t)
	defer cleanup()

	current, err := appService.GetGeneralSettings(context.Background())
	require.NoError(t, err)
	defer func() {
		_, _ = appService.UpdateGeneralSettings(context.Background(), map[string]string{domain.AppConfigTimezone: current.Items[0].EffectiveValue}, "system", "", "settings-e2e-restore")
	}()

	e, err := densehttp.NewControlPortalServerWithServices(
		&config.Config{ControlPortalToken: "settings-token"}, nil, nil, nil,
		densehttp.ControlPortalServices{Config: appService}, densehttp.HealthConfig{}, nil, securityService,
	)
	require.NoError(t, err)

	read := controlRequest(e, http.MethodGet, "/control/api/config/general", "settings-token", "")
	require.Equal(t, http.StatusOK, read.Code)

	updated := controlRequest(e, http.MethodPatch, "/control/api/config/general", "settings-token", `{"items":[{"key":"APP_TIMEZONE","value":"UTC"}]}`)
	require.Equal(t, http.StatusOK, updated.Code)
	require.Contains(t, updated.Body.String(), `"effective_value":"UTC"`)

	reloaded, err := settings.NewAppConfigService(settingspostgres.NewAppConfigRepository(db, storagepostgres.NewRLS()), nil).GeneralRuntimeConfig(context.Background())
	require.NoError(t, err)
	require.Equal(t, "UTC", reloaded.Timezone)

	originalLogs, err := appService.OperationLogRuntimeConfig(context.Background())
	require.NoError(t, err)
	defer func() {
		_, err := appService.UpdateOperationLogSettings(context.Background(),
			map[string]string{domain.AppConfigOperationLogMaxMiB: strconv.Itoa(originalLogs.MaxMiB)}, "control", "", "settings-e2e-restore")
		require.NoError(t, err)
	}()
	logs := controlRequest(e, http.MethodPatch, "/control/api/config/operation-logs", "settings-token",
		`{"items":[{"key":"OPERATION_LOG_MAX_MIB","value":"256"}]}`)
	require.Equal(t, http.StatusOK, logs.Code)
	require.Contains(t, logs.Body.String(), `"max_mib":256`)
	logs = controlRequest(e, http.MethodPatch, "/control/api/config/operation-logs", "settings-token",
		`{"items":[{"key":"OPERATION_LOG_MAX_MIB","value":"15"}]}`)
	require.Equal(t, http.StatusUnprocessableEntity, logs.Code)
	logConfig, err := settings.NewAppConfigService(settingspostgres.NewAppConfigRepository(db, storagepostgres.NewRLS()), nil).OperationLogRuntimeConfig(context.Background())
	require.NoError(t, err)
	require.Equal(t, 256, logConfig.MaxMiB)

	var auditCount int64
	db.Raw("SELECT count(*) FROM audit_log WHERE operation = $1 AND entity_id = $2", "APP_CONFIG_UPDATE", "general").Scan(&auditCount)
	require.GreaterOrEqual(t, auditCount, int64(1))
	t.Run("audit_retention", func(t *testing.T) {
		const path = "/control/api/config/audit-logs"
		const key = domain.AppConfigAuditLogRetentionDays
		const change = `{"items":[{"key":"AUDIT_LOG_RETENTION_DAYS","value":"90"}]}`
		repo := settingspostgres.NewAppConfigRepository(db, storagepostgres.NewRLS())
		initial, err := repo.SelectEntries(t.Context(), key)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, storagepostgres.NewRLS().WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
				if entry, ok := initial[key]; ok {
					return tx.Exec("UPDATE app_config SET value=?,updated_at=? WHERE key=?", entry.Value, entry.UpdatedAt, key).Error
				}
				return tx.Exec("DELETE FROM app_config WHERE key=?", key).Error
			}))
		}()
		r := controlRequest(e, http.MethodPatch, path, "settings-token", change)
		require.Equal(t, http.StatusOK, r.Code)
		require.Contains(t, r.Body.String(), `"effective_value":"90"`)
		var count int
		require.NoError(t, db.Raw("SELECT count(*) FROM audit_log WHERE operation='APP_CONFIG_UPDATE' AND entity_id='audit-logs' AND correlation_id=?", r.Header().Get("X-Correlation-ID")).Row().Scan(&count))
		require.Equal(t, 1, count)
		broken := settings.NewAppConfigService(repo, failRecallAudit{})
		_, err = broken.UpdateAuditLogSettings(t.Context(), "1", "control", "", "")
		require.Error(t, err)
		read, err := broken.GetAuditLogSettings(t.Context())
		require.NoError(t, err)
		require.Equal(t, "90", read.Items[0].Value)
		require.Equal(t, http.StatusUnprocessableEntity, controlRequest(e, http.MethodPatch, path, "settings-token", strings.Replace(change, "90", "366", 1)).Code)
		require.Equal(t, http.StatusUnauthorized, controlRequest(e, http.MethodPatch, path, "ordinary-team-fixture", change, uniqueSecurityTestIP()).Code)
		require.Equal(t, http.StatusOK, controlRequest(e, http.MethodPatch, path, "settings-token", strings.Replace(change, "90", "", 1)).Code)
		read, err = broken.GetAuditLogSettings(t.Context())
		require.NoError(t, err)
		require.Equal(t, "30", read.Items[0].Value)
	})
	t.Run("recall_fresh_durable_audit", func(t *testing.T) {
		assertRecallSettingRoundTrip(t, db, e, appService)
	})
}

func TestSettingsControlPortalRejectsUnauthorizedAndProtectedUpdates(t *testing.T) {
	_, appService, securityService, cleanup := newSettingsApplications(t)
	defer cleanup()
	e, err := densehttp.NewControlPortalServerWithServices(
		&config.Config{ControlPortalToken: "settings-token"}, nil, nil, nil,
		densehttp.ControlPortalServices{Config: appService}, densehttp.HealthConfig{}, nil, securityService,
	)
	require.NoError(t, err)

	unauthorized := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "")
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)
	deniedUpdate := controlRequest(e, http.MethodPatch, "/control/api/config/general", "wrong-token", `{"items":[{"key":"APP_TIMEZONE","value":"UTC"}]}`)
	require.Equal(t, http.StatusUnauthorized, deniedUpdate.Code)

	protected := controlRequest(e, http.MethodPatch, "/control/api/config/general", "settings-token", `{"items":[{"key":"update_time","value":"forged"}]}`)
	require.Equal(t, http.StatusUnprocessableEntity, protected.Code)
	require.NotContains(t, protected.Body.String(), "forged")
	const cachePath = "/control/api/config/prompt-cache"
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		denied := controlRequest(e, method, cachePath, "ordinary-team-token", `{"items":[{"key":"PROMPT_CACHE_ENABLED","value":"true"}]}`, uniqueSecurityTestIP())
		require.Equal(t, http.StatusUnauthorized, denied.Code)
	}
	require.Equal(t, http.StatusUnprocessableEntity, controlRequest(e, http.MethodPatch, cachePath, "settings-token", recallSettingBody("true")).Code)
	t.Run("recall_auth_and_validation", func(t *testing.T) {
		const path = "/control/api/config/recall"
		for _, method := range []string{http.MethodGet, http.MethodPatch} {
			rejected := controlRequest(e, method, path, "ordinary-team-token", recallSettingBody("true"), uniqueSecurityTestIP())
			require.Equal(t, http.StatusUnauthorized, rejected.Code)
		}
		for _, bad := range []string{`{"items":[]}`, `{"items":[{"key":"update_time","value":"forged"}]}`, `{"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":false}]}`} {
			rejected := controlRequest(e, http.MethodPatch, path, "settings-token", bad)
			require.Equal(t, http.StatusUnprocessableEntity, rejected.Code)
			require.NotContains(t, rejected.Body.String(), "forged")
		}
	})
}

func TestSecurityBanRoundTripAndDurableAudit(t *testing.T) {
	db, appService, securityService, cleanup := newSettingsApplications(t)
	defer cleanup()
	ctx := context.Background()
	banIP := uniqueSecurityTestIP()
	original, err := securityService.GetSecuritySettings(ctx)
	require.NoError(t, err)
	defer func() {
		_, _ = securityService.UpdateSecuritySettings(ctx, *original, "system", "", "settings-e2e-restore")
	}()
	e, err := densehttp.NewControlPortalServerWithServices(
		&config.Config{ControlPortalToken: "settings-token"}, nil, nil, nil,
		densehttp.ControlPortalServices{Config: appService}, densehttp.HealthConfig{}, nil, securityService,
	)
	require.NoError(t, err)

	settingsUpdate := controlRequest(e, http.MethodPatch, "/control/api/security/settings", "settings-token", `{"enabled":true,"failure_threshold":2,"failure_window_seconds":600,"ban_duration_seconds":0}`)
	require.Equal(t, http.StatusOK, settingsUpdate.Code)
	t.Run("request snapshots and concurrent ordering", func(t *testing.T) { assertSecurityBanRequestSnapshots(t, db, securityService, e) })
	firstFailure := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "", banIP)
	require.Equal(t, http.StatusUnauthorized, firstFailure.Code)
	secondFailure := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "", banIP)
	require.Equal(t, http.StatusUnauthorized, secondFailure.Code)
	blocked := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "", banIP)
	require.Equal(t, http.StatusForbidden, blocked.Code)
	active, err := securityService.CheckBan(ctx, banIP)
	require.NoError(t, err)
	require.NotNil(t, active)
	deleted := controlRequest(e, http.MethodDelete, "/control/api/security/bans/"+banIP, "settings-token", "", "192.0.2.45")
	require.Equal(t, http.StatusOK, deleted.Code)
	active, err = securityService.CheckBan(ctx, banIP)
	require.NoError(t, err)
	require.Nil(t, active)
	postResetFailure := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "", banIP)
	require.Equal(t, http.StatusUnauthorized, postResetFailure.Code)
	active, err = securityService.CheckBan(ctx, banIP)
	require.NoError(t, err)
	require.Nil(t, active)
	secondPostResetFailure := controlRequest(e, http.MethodGet, "/control/api/config/general", "wrong-token", "", banIP)
	require.Equal(t, http.StatusUnauthorized, secondPostResetFailure.Code)
	active, err = securityService.CheckBan(ctx, banIP)
	require.NoError(t, err)
	require.NotNil(t, active)
	cleanupBan := controlRequest(e, http.MethodDelete, "/control/api/security/bans/"+banIP, "settings-token", "", "192.0.2.45")
	require.Equal(t, http.StatusOK, cleanupBan.Code)

	var auditCount int64
	db.Raw("SELECT count(*) FROM audit_log WHERE operation IN ($1, $2, $3)", "SECURITY_SETTINGS_UPDATE", "SECURITY_AUTO_BAN", "SECURITY_UNBAN").Scan(&auditCount)
	require.GreaterOrEqual(t, auditCount, int64(3), fmt.Sprintf("expected durable security audit events, got %d", auditCount))
}
