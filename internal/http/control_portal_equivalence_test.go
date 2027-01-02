package http

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/equivalence"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/settings"
	"github.com/stretchr/testify/require"
)

func TestControlEquivalenceMaintenanceValidationUsesEquivalenceNames(t *testing.T) {
	router := echo.New()
	router.HTTPErrorHandler = httperr.ErrorHandler
	registerEquivalenceMaintenanceRoutes(router.Group("/control/api"), &controlConfigHandler{
		appConfig:              settings.NewAppConfigService(nil, nil),
		equivalenceMaintenance: equivalence.NewMaintenanceService(equivalence.MaintenanceDependencies{}),
	})
	for _, query := range []string{"limit=51", "offset=-1", "stage=other", "state=completed", "state=failed&state=pending", "stage=equivalence&stage=equivalence", "run=bad", "item=bad"} {
		req := httptest.NewRequest(http.MethodGet, "/control/api/equivalence-maintenance/work?"+query, nil)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusUnprocessableEntity, res.Code, query)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/config/equivalence-maintenance", `{"items":[{}]}`},
		{http.MethodPost, "/equivalence-maintenance/runs", `{}`},
		{http.MethodPost, "/equivalence-maintenance/pause", `{}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/control/api"+tc.path, strings.NewReader(tc.body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
			body := strings.ToLower(response.Body.String())
			require.Contains(t, body, "equivalencemaintenance")
		})
	}
}

func TestControlEquivalenceRunRejectsTargetFields(t *testing.T) {
	router := echo.New()
	router.HTTPErrorHandler = httperr.ErrorHandler
	registerEquivalenceMaintenanceRoutes(router.Group("/control/api"), &controlConfigHandler{
		equivalenceMaintenance: equivalence.NewMaintenanceService(equivalence.MaintenanceDependencies{}),
	})
	for _, body := range []string{
		`{"operation_key":"run","team_id":"` + uuid.NewString() + `"}`,
		`{"operation_key":"run","evidence_ids":["` + uuid.NewString() + `"]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/control/api/equivalence-maintenance/runs", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	}
}

func TestControlEquivalenceMaintenanceErrorResponses(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		cause  error
		status int
	}{
		{"invalid command", contract.ErrInvalid, http.StatusUnprocessableEntity},
		{"invalid settings", settings.ErrInvalidAppConfig, http.StatusUnprocessableEntity},
		{"unauthorized", contract.ErrUnauthorized, http.StatusForbidden},
		{"missing run", contract.ErrNotFound, http.StatusNotFound},
		{"conflicting command", contract.ErrConflict, http.StatusConflict},
		{"paused", contract.ErrMaintenancePaused, http.StatusConflict},
		{"disabled", contract.ErrMaintenanceDisabled, http.StatusConflict},
		{"window closed", contract.ErrWindowClosed, http.StatusConflict},
		{"context configuration", contract.ErrConfiguration, http.StatusConflict},
		{"accounting unavailable", contract.ErrAccounting, http.StatusServiceUnavailable},
		{"lease lost", contract.ErrLeaseLost, http.StatusServiceUnavailable},
		{"unknown failure", errors.New("unknown internal failure"), http.StatusServiceUnavailable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			router := echo.New()
			router.HTTPErrorHandler = httperr.ErrorHandler
			router.GET("/control/api/equivalence-maintenance/status", func(*echo.Context) error {
				return equivalenceMaintenanceControlError(fmt.Errorf("internal diagnostic details: %w", testCase.cause))
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/control/api/equivalence-maintenance/status", nil))
			require.Equal(t, testCase.status, response.Code)
			require.NotContains(t, response.Body.String(), "internal diagnostic details")
			require.NotContains(t, response.Body.String(), "unknown internal failure")
		})
	}
}
