package http

import (
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/http/response"

	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/settings"
)

const recallConfigBodyKey = "control_recall_config"

type controlRecallConfigRequest struct{ Value string }

// BindAndValidateStrict rejects duplicate members, excessive nesting and trailing
// JSON. Use exact map keys here: encoding/json matches struct tags case-insensitively.
func (dto *controlRecallConfigRequest) UnmarshalJSON(data []byte) error {
	var body map[string][]map[string]string
	invalid := errors.New("expected one canonical Recall setting")
	if len(data) > 1024 {
		return invalid
	}
	if err := json.Unmarshal(data, &body); err != nil || len(body) != 1 || len(body["items"]) != 1 {
		return invalid
	}
	item := body["items"][0]
	if len(item) != 2 || item["key"] != domain.AppConfigRecallMultiHopEnabled || (item["value"] != "true" && item["value"] != "false") {
		return invalid
	}
	dto.Value = item["value"]
	return nil
}
func (h *controlConfigHandler) getRecallConfig(c *echo.Context) error {
	cfg, err := h.appConfig.GetRecallSettings(c.Request().Context())
	return controlRecallConfigResponse(c, cfg, err)
}
func (h *controlConfigHandler) updateRecallConfig(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[controlRecallConfigRequest](ctx, recallConfigBodyKey)
	cfg, err := h.appConfig.UpdateRecallSettings(ctx, body.Value, "control", c.RealIP(), httpmw.GetCorrelationID(ctx))
	return controlRecallConfigResponse(c, cfg, err)
}
func controlRecallConfigResponse(c *echo.Context, cfg *domain.RecallConfigSettings, err error) error {
	if errors.Is(err, settings.ErrInvalidAppConfig) {
		return httperr.New(httperr.VALIDATION_ERROR, "invalid Recall setting")
	}
	if err != nil || cfg == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "Recall settings unavailable")
	}
	return response.SuccessOK(c, cfg)
}
