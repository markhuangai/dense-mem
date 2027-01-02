//go:build integration

package http

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/audit"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	"github.com/markhuangai/dense-mem/internal/equivalence/contract"
	grouppg "github.com/markhuangai/dense-mem/internal/equivalence/postgres"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
)

func TestSettingsControlPortalEquivalenceMaintenance(t *testing.T) {
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("requires disposable PostgreSQL")
	}
	var cluster testfixture.Cluster
	t.Cleanup(func() { require.NoError(t, cluster.Close()) })
	db, err := cluster.New(t.Context(), storage.RunUp)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	rls := storage.NewRLS()
	auditService := audit.New(auditpg.NewStore(db.App, rls))
	config := settings.NewAppConfigService(settingspg.NewAppConfigRepository(db.App, rls), auditService)
	store := grouppg.NewStore(db.App, rls)
	service := equivalence.NewMaintenanceService(equivalence.MaintenanceDependencies{
		Repository: store, Config: config, Audit: auditService,
		Organizer: func(model string, capacity int64, _ assessment.AttemptAccounting) *equivalence.Service {
			return equivalence.NewService(store, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(capacity)))
		},
	})
	router := echo.New()
	router.HTTPErrorHandler = httperr.ErrorHandler
	registerEquivalenceMaintenanceRoutes(router.Group("/control/api"), &controlConfigHandler{appConfig: config, equivalenceMaintenance: service})
	call := func(method, path, body string, status int, data any) {
		t.Helper()
		req := httptest.NewRequest(method, "/control/api"+path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, "%s %s: %s", method, path, res.Body.String())
		if data != nil {
			envelope := struct {
				Data any `json:"data"`
			}{data}
			require.NoError(t, json.Unmarshal(res.Body.Bytes(), &envelope))
		}
	}
	const cfg = "/config/equivalence-maintenance"
	const root = "/equivalence-maintenance"
	const runs = root + "/runs"
	var initial, updated domain.EquivalenceMaintenanceSettings
	call("GET", cfg, "", 200, &initial)
	require.False(t, initial.Effective.Enabled)
	call("PATCH", cfg, `{"items":[{"key":"EQUIVALENCE_MAINTENANCE_ENABLED","value":"true"},{"key":"EQUIVALENCE_MAINTENANCE_ENABLED","value":"false"}]}`, 422, nil)
	call("PATCH", cfg, `{"items":[{"key":"unknown","value":"true"}]}`, 422, nil)
	call("PATCH", cfg, `{"items":[{"key":"EQUIVALENCE_MAINTENANCE_ENABLED","value":"true"},{"key":"EQUIVALENCE_MAINTENANCE_MODEL","value":"fixture-model"},{"key":"EQUIVALENCE_MAINTENANCE_CONTEXT_WINDOW_TOKENS","value":"300000"},{"key":"EQUIVALENCE_MAINTENANCE_START_TIME_LOCAL","value":"`+time.Now().UTC().Format("15:04")+`"}]}`, 200, &updated)
	require.True(t, updated.Effective.Enabled)
	var pause, resume, run, replay contract.MaintenanceRun
	call("POST", root+"/pause", `{"operation_key":"pause"}`, 200, &pause)
	require.Equal(t, "pause", pause.Kind)
	var paused contract.MaintenanceStatus
	call("GET", root+"/status", "", 200, &paused)
	require.True(t, paused.Paused)
	call("POST", runs, `{"operation_key":"blocked"}`, 409, nil)
	call("POST", root+"/resume", `{"operation_key":"resume"}`, 200, &resume)
	require.Equal(t, "resume", resume.Kind)
	call("POST", root+"/pause", `{"operation_key":"pause"}`, 200, &replay)
	require.Equal(t, pause.ID, replay.ID)
	var active contract.MaintenanceStatus
	call("GET", root+"/status", "", 200, &active)
	require.False(t, active.Paused)
	require.True(t, active.Enabled)
	call("POST", runs, `{"operation_key":"manual","max_batches":2}`, 200, &run)
	require.Equal(t, 2, run.MaxBatches)
	require.Equal(t, "pending", run.Status)
	call("POST", runs, `{"operation_key":"manual","max_batches":3}`, 409, nil)
	call("POST", runs+"/bad/retry", `{"operation_key":"retry"}`, 400, nil)
	call("POST", runs+"/"+uuid.NewString()+"/retry", `{"operation_key":"retry"}`, 404, nil)
	call("POST", runs+"/"+run.ID+"/retry", `{"operation_key":"retry"}`, 422, nil)
	for _, query := range []string{"limit=bad", "limit=0", "cursor=bad", "cursor=" + uuid.NewString(), "unexpected=1"} {
		call("GET", runs+"?"+query, "", 422, nil)
	}
	var first, next contract.MaintenanceRunPage
	call("GET", runs+"?limit=1", "", 200, &first)
	require.Len(t, first.Runs, 1)
	require.Equal(t, run.ID, first.Runs[0].ID)
	require.Equal(t, run.ID, first.NextCursor)
	call("GET", runs+"?cursor="+first.NextCursor, "", 200, &next)
	require.NotEmpty(t, next.Runs)
	for _, item := range next.Runs {
		require.NotEqual(t, run.ID, item.ID)
	}
	var work contract.WorkPage
	call("GET", root+"/work?run="+run.ID+"&stage=equivalence&state=failed&limit=1&offset=0", "", 200, &work)
	require.Empty(t, work.Items)
}
