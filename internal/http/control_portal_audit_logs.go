package http

import (
	"encoding/json"
	"errors"

	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/settings"
)

const auditLogBodyKey = "control_audit_log_config"

type controlAuditLogRequest struct{ Value string }

// Exact keys and pointers distinguish an intentional reset from missing or null.
func (v *controlAuditLogRequest) UnmarshalJSON(data []byte) error {
	var body map[string][]map[string]*string
	invalid := errors.New("expected one audit retention setting")
	if len(data) > 1024 || json.Unmarshal(data, &body) != nil || len(body) != 1 || len(body["items"]) != 1 {
		return invalid
	}
	item := body["items"][0]
	if len(item) != 2 || item["key"] == nil || *item["key"] != domain.AppConfigAuditLogRetentionDays || item["value"] == nil {
		return invalid
	}
	v.Value = *item["value"]
	return nil
}

func (h *controlConfigHandler) getAuditLogConfig(c *echo.Context) error {
	cfg, err := h.appConfig.GetAuditLogSettings(c.Request().Context())
	return auditLogSettingsResponse(c, cfg, err)
}
func (h *controlConfigHandler) updateAuditLogConfig(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[controlAuditLogRequest](ctx, auditLogBodyKey)
	cfg, err := h.appConfig.UpdateAuditLogSettings(ctx, body.Value, "control", c.RealIP(), httpmw.GetCorrelationID(ctx))
	return auditLogSettingsResponse(c, cfg, err)
}
func auditLogSettingsResponse(c *echo.Context, cfg *domain.AuditLogSettings, err error) error {
	if errors.Is(err, settings.ErrInvalidAppConfig) {
		return httperr.New(httperr.VALIDATION_ERROR, "audit retention must be 1–365 whole days or empty to reset")
	}
	if err != nil || cfg == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "audit retention settings unavailable")
	}
	return response.SuccessOK(c, cfg)
}
