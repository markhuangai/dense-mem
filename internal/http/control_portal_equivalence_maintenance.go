package http

import (
	"errors"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/settings"
)

const equivalenceMaintenanceConfigBodyKey = "equivalenceMaintenanceConfig"
const equivalenceMaintenanceCommandBodyKey = "equivalenceMaintenanceCommand"
const equivalenceMaintenancePauseBodyKey = "equivalenceMaintenancePause"

type controlEquivalenceMaintenanceConfigItem struct {
	Key   string `json:"key" validate:"required,max=64"`
	Value string `json:"value" validate:"max=16384"`
}
type controlEquivalenceMaintenanceConfigRequest struct {
	Items []controlEquivalenceMaintenanceConfigItem `json:"items" validate:"required,min=1,max=8,dive"`
}
type controlEquivalenceMaintenanceRunRequest struct {
	OperationKey string `json:"operation_key" validate:"required,max=128"`
	MaxBatches   int    `json:"max_batches" validate:"min=0,max=100"`
}
type controlEquivalenceMaintenancePauseRequest struct {
	OperationKey string `json:"operation_key" validate:"required,max=128"`
}

func registerEquivalenceMaintenanceRoutes(api *echo.Group, h *controlConfigHandler) {
	if h.appConfig != nil {
		api.GET("/config/equivalence-maintenance", h.getEquivalenceMaintenanceConfig)
		api.PATCH("/config/equivalence-maintenance", h.updateEquivalenceMaintenanceConfig, middleware.BindAndValidateStrict[controlEquivalenceMaintenanceConfigRequest](equivalenceMaintenanceConfigBodyKey))
	}
	if h.equivalenceMaintenance == nil {
		return
	}
	api.GET("/equivalence-maintenance/status", h.getEquivalenceMaintenanceStatus)
	api.GET("/equivalence-maintenance/work", h.listEquivalenceWork)
	api.GET("/equivalence-maintenance/runs", h.listEquivalenceMaintenanceRuns)
	api.POST("/equivalence-maintenance/runs", h.runEquivalenceMaintenance, middleware.BindAndValidateStrict[controlEquivalenceMaintenanceRunRequest](equivalenceMaintenanceCommandBodyKey))
	api.POST("/equivalence-maintenance/runs/:runId/retry", h.retryEquivalenceMaintenance, middleware.BindAndValidateStrict[controlEquivalenceMaintenanceRunRequest](equivalenceMaintenanceCommandBodyKey))
	api.POST("/equivalence-maintenance/pause", h.pauseEquivalenceMaintenance, middleware.BindAndValidateStrict[controlEquivalenceMaintenancePauseRequest](equivalenceMaintenancePauseBodyKey))
	api.POST("/equivalence-maintenance/resume", h.resumeEquivalenceMaintenance, middleware.BindAndValidateStrict[controlEquivalenceMaintenancePauseRequest](equivalenceMaintenancePauseBodyKey))
}

func (h *controlConfigHandler) getEquivalenceMaintenanceConfig(c *echo.Context) error {
	value, err := h.appConfig.GetEquivalenceMaintenanceSettings(c.Request().Context())
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, value)
}

func (h *controlConfigHandler) updateEquivalenceMaintenanceConfig(c *echo.Context) error {
	body := middleware.MustGetValidatedBody[controlEquivalenceMaintenanceConfigRequest](c.Request().Context(), equivalenceMaintenanceConfigBodyKey)
	values := map[string]string{}
	for _, item := range body.Items {
		if _, duplicate := values[item.Key]; duplicate {
			return httperr.New(httperr.VALIDATION_ERROR, "duplicate equivalence maintenance configuration key")
		}
		values[item.Key] = item.Value
	}
	value, err := h.appConfig.UpdateEquivalenceMaintenanceSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, value)
}

func (h *controlConfigHandler) getEquivalenceMaintenanceStatus(c *echo.Context) error {
	value, err := h.equivalenceMaintenance.Status(c.Request().Context())
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, value)
}

func (h *controlConfigHandler) listEquivalenceMaintenanceRuns(c *echo.Context) error {
	for key := range c.QueryParams() {
		if key != "limit" && key != "cursor" {
			return httperr.New(httperr.VALIDATION_ERROR, "unknown equivalence maintenance run query parameter")
		}
	}
	limit := 50
	if raw := c.QueryParam("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil {
			return httperr.New(httperr.VALIDATION_ERROR, "invalid run limit")
		}
	}
	value, err := h.equivalenceMaintenance.Runs(c.Request().Context(), c.QueryParam("cursor"), limit)
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, value)
}

func (h *controlConfigHandler) runEquivalenceMaintenance(c *echo.Context) error {
	return h.equivalenceMaintenanceRunCommand(c, "run", "")
}
func (h *controlConfigHandler) retryEquivalenceMaintenance(c *echo.Context) error {
	id, err := parseControlUUID(c.Param("runId"), "run ID")
	if err != nil {
		return err
	}
	return h.equivalenceMaintenanceRunCommand(c, "retry", id.String())
}
func (h *controlConfigHandler) equivalenceMaintenanceRunCommand(c *echo.Context, action, runID string) error {
	body := middleware.MustGetValidatedBody[controlEquivalenceMaintenanceRunRequest](c.Request().Context(), equivalenceMaintenanceCommandBodyKey)
	return h.equivalenceMaintenanceCommand(c, domain.EquivalenceMaintenanceCommand{OperationKey: body.OperationKey, Action: action, MaxBatches: body.MaxBatches, RetryRunID: runID})
}
func (h *controlConfigHandler) pauseEquivalenceMaintenance(c *echo.Context) error {
	return h.equivalenceMaintenancePauseCommand(c, "pause")
}
func (h *controlConfigHandler) resumeEquivalenceMaintenance(c *echo.Context) error {
	return h.equivalenceMaintenancePauseCommand(c, "resume")
}
func (h *controlConfigHandler) equivalenceMaintenancePauseCommand(c *echo.Context, action string) error {
	body := middleware.MustGetValidatedBody[controlEquivalenceMaintenancePauseRequest](c.Request().Context(), equivalenceMaintenancePauseBodyKey)
	return h.equivalenceMaintenanceCommand(c, domain.EquivalenceMaintenanceCommand{OperationKey: body.OperationKey, Action: action})
}
func (h *controlConfigHandler) equivalenceMaintenanceCommand(c *echo.Context, input domain.EquivalenceMaintenanceCommand) error {
	value, err := h.equivalenceMaintenance.Command(c.Request().Context(), input, c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, value)
}

func equivalenceMaintenanceControlError(err error) error {
	code := equivalence.MaintenanceErrorCode(err)
	switch {
	case code == "invalid_input", errors.Is(err, settings.ErrInvalidAppConfig):
		return httperr.New(httperr.VALIDATION_ERROR, "invalid equivalence maintenance input")
	case code == "unauthorized":
		return httperr.New(httperr.FORBIDDEN, "operator authorization required")
	case code == "not_found":
		return httperr.New(httperr.NOT_FOUND, "equivalence maintenance run not found")
	case code == "conflict":
		return httperr.New(httperr.CONFLICT, "equivalence maintenance operation conflicts with its durable state")
	case code == "maintenance_paused":
		return httperr.New(httperr.CONFLICT, "equivalence maintenance is paused")
	case code == "maintenance_disabled":
		return httperr.New(httperr.CONFLICT, "equivalence maintenance is disabled")
	case code == "window_closed":
		return httperr.New(httperr.CONFLICT, "equivalence maintenance window is closed")
	case code == "configuration_invalid":
		return httperr.New(httperr.CONFLICT, "configure an equivalence maintenance context window with sufficient request and response capacity")
	default:
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "equivalence maintenance unavailable")
	}
}

func (h *controlConfigHandler) listEquivalenceWork(c *echo.Context) error {
	limit, offset := 50, 0
	for key, values := range c.QueryParams() {
		invalid := httperr.New(httperr.VALIDATION_ERROR, "invalid equivalence work filter")
		if len(values) != 1 || values[0] == "" {
			return invalid
		}
		switch key {
		case "stage", "run", "state":
		case "limit", "offset":
			value, err := strconv.Atoi(values[0])
			if err != nil {
				return invalid
			}
			if key == "limit" {
				limit = value
			} else {
				offset = value
			}
		default:
			return invalid
		}
	}
	page, err := h.equivalenceMaintenance.Work(c.Request().Context(), c.QueryParam("stage"), c.QueryParam("run"), c.QueryParam("state"), offset, limit)
	if err != nil {
		return equivalenceMaintenanceControlError(err)
	}
	return response.SuccessOK(c, page)
}
