package http

import (
	"errors"
	nethttp "net/http"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	settingspkg "github.com/markhuangai/dense-mem/internal/settings"
)

func (h *controlConfigHandler) getGeneralConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	settings, err := h.appConfig.GetGeneralSettings(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlGeneralConfig(settings)})
}

func (h *controlConfigHandler) updateGeneralConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	var body controlGeneralConfigRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	values := make(map[string]string, len(body.Items))
	for _, item := range body.Items {
		values[item.Key] = item.Value
	}
	settings, err := h.appConfig.UpdateGeneralSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		if errors.Is(err, settingspkg.ErrInvalidAppConfig) {
			return httperr.New(httperr.VALIDATION_ERROR, err.Error())
		}
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlGeneralConfig(settings)})
}

func (h *controlConfigHandler) getSSOConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	settings, err := h.appConfig.GetSSOSettings(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlSSOConfig(settings)})
}

func (h *controlConfigHandler) updateSSOConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	var body controlSSOConfigRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	values := make(map[string]string, len(body.Items))
	for _, item := range body.Items {
		values[item.Key] = item.Value
	}
	settings, err := h.appConfig.UpdateSSOSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		if errors.Is(err, settingspkg.ErrInvalidAppConfig) {
			return httperr.New(httperr.VALIDATION_ERROR, err.Error())
		}
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlSSOConfig(settings)})
}

func (h *controlConfigHandler) getOperationLogConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	settings, err := h.appConfig.GetOperationLogSettings(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlOperationLogConfig(settings)})
}

func (h *controlConfigHandler) updateOperationLogConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	var body controlOperationLogConfigRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	values := make(map[string]string, len(body.Items))
	for _, item := range body.Items {
		values[item.Key] = item.Value
	}
	settings, err := h.appConfig.UpdateOperationLogSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		if errors.Is(err, settingspkg.ErrInvalidAppConfig) {
			return httperr.New(httperr.VALIDATION_ERROR, err.Error())
		}
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlOperationLogConfig(settings)})
}

func (h *controlConfigHandler) getRecallFeedbackConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	settings, err := h.appConfig.GetRecallFeedbackSettings(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlRecallFeedbackConfig(settings)})
}

func (h *controlConfigHandler) updateRecallFeedbackConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	var body controlRecallFeedbackConfigRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	values := make(map[string]string, len(body.Items))
	for _, item := range body.Items {
		values[item.Key] = item.Value
	}
	settings, err := h.appConfig.UpdateRecallFeedbackSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		if errors.Is(err, settingspkg.ErrInvalidAppConfig) {
			return httperr.New(httperr.VALIDATION_ERROR, err.Error())
		}
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlRecallFeedbackConfig(settings)})
}

func (h *controlConfigHandler) getTelemetryPricingConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	settings, err := h.appConfig.GetTelemetryPricingSettings(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlTelemetryPricingConfig(settings, h.verifierModel, h.embeddingModel)})
}

func (h *controlConfigHandler) updateTelemetryPricingConfig(c *echo.Context) error {
	if h.appConfig == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "app config service unavailable")
	}
	var body controlTelemetryPricingConfigRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	if len(body.Items) == 0 {
		return httperr.New(httperr.VALIDATION_ERROR, "at least one telemetry pricing item is required")
	}
	values := make(map[string]string, len(body.Items))
	for _, item := range body.Items {
		if item.Value == nil {
			return httperr.New(httperr.VALIDATION_ERROR, "telemetry pricing value is required")
		}
		values[item.Key] = *item.Value
	}
	settings, err := h.appConfig.UpdateTelemetryPricingSettings(c.Request().Context(), values, "control", c.RealIP(), middleware.GetCorrelationID(c.Request().Context()))
	if err != nil {
		if errors.Is(err, settingspkg.ErrInvalidAppConfig) {
			return httperr.New(httperr.VALIDATION_ERROR, err.Error())
		}
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toControlTelemetryPricingConfig(settings, h.verifierModel, h.embeddingModel)})
}

type controlGeneralConfigRequest struct {
	Items []controlSSOConfigItemRequest `json:"items"`
}

type controlSSOConfigRequest struct {
	Items []controlSSOConfigItemRequest `json:"items"`
}

type controlOperationLogConfigRequest struct {
	Items []controlSSOConfigItemRequest `json:"items"`
}

type controlRecallFeedbackConfigRequest struct {
	Items []controlSSOConfigItemRequest `json:"items"`
}

type controlTelemetryPricingConfigRequest struct {
	Items []controlTelemetryPricingConfigItemRequest `json:"items"`
}

type controlTelemetryPricingConfigItemRequest struct {
	Key   string  `json:"key"`
	Value *string `json:"value"`
}

type controlSSOConfigItemRequest struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type controlGeneralConfigResponse struct {
	UpdateTime string                         `json:"update_time"`
	Items      []controlSSOConfigItemResponse `json:"items"`
	Effective  domain.GeneralRuntimeConfig    `json:"effective"`
}

type controlSSOConfigResponse struct {
	UpdateTime            string                         `json:"update_time"`
	Items                 []controlSSOConfigItemResponse `json:"items"`
	UserPortalCallbackURL string                         `json:"user_portal_callback_url"`
}

type controlOperationLogConfigResponse struct {
	UpdateTime string                           `json:"update_time"`
	Items      []controlSSOConfigItemResponse   `json:"items"`
	Effective  domain.OperationLogRuntimeConfig `json:"effective"`
}

type controlRecallFeedbackConfigResponse struct {
	UpdateTime string                             `json:"update_time"`
	Items      []controlSSOConfigItemResponse     `json:"items"`
	Effective  domain.RecallFeedbackRuntimeConfig `json:"effective"`
}

type controlTelemetryPricingConfigResponse struct {
	UpdateTime string                               `json:"update_time"`
	Items      []controlSSOConfigItemResponse       `json:"items"`
	Effective  controlTelemetryPricingRuntimeConfig `json:"effective"`
}

type controlTelemetryPricingRuntimeConfig struct {
	VerifierModel                     string                       `json:"verifier_model"`
	EmbeddingModel                    string                       `json:"embedding_model"`
	VerifierInputUSDPerMillionTokens  *float64                     `json:"verifier_input_usd_per_million_tokens"`
	VerifierOutputUSDPerMillionTokens *float64                     `json:"verifier_output_usd_per_million_tokens"`
	EmbeddingInputUSDPerMillionTokens *float64                     `json:"embedding_input_usd_per_million_tokens"`
	ModelPrices                       []domain.TelemetryModelPrice `json:"model_prices"`
}

type controlSSOConfigItemResponse struct {
	Key             string `json:"key"`
	Value           string `json:"value"`
	EffectiveValue  string `json:"effective_value"`
	ValidationError string `json:"validation_error,omitempty"`
	UpdatedAt       string `json:"updated_at"`
}

func toControlGeneralConfig(settings *domain.GeneralConfigSettings) controlGeneralConfigResponse {
	if settings == nil {
		return controlGeneralConfigResponse{Items: []controlSSOConfigItemResponse{}}
	}
	items := make([]controlSSOConfigItemResponse, 0, len(settings.Items))
	for _, item := range settings.Items {
		items = append(items, controlSSOConfigItemResponse{
			Key:            item.Key,
			Value:          item.Value,
			EffectiveValue: item.EffectiveValue,
			UpdatedAt:      item.UpdatedAt.Format(time.RFC3339),
		})
	}
	return controlGeneralConfigResponse{
		UpdateTime: settings.UpdateTime,
		Items:      items,
		Effective:  settings.Effective,
	}
}

func toControlSSOConfig(settings *domain.SSOConfigSettings) controlSSOConfigResponse {
	if settings == nil {
		return controlSSOConfigResponse{Items: []controlSSOConfigItemResponse{}}
	}
	response := controlSSOConfigResponse{
		UpdateTime: settings.UpdateTime,
		Items:      make([]controlSSOConfigItemResponse, 0, len(settings.Items)),
	}
	for _, item := range settings.Items {
		if item.Key == domain.AppConfigPublicBaseURL {
			response.UserPortalCallbackURL = userPortalSSOCallbackURL(item.EffectiveValue)
		}
		response.Items = append(response.Items, controlSSOConfigItemResponse{
			Key:            item.Key,
			Value:          item.Value,
			EffectiveValue: item.EffectiveValue,
			UpdatedAt:      item.UpdatedAt.Format(time.RFC3339),
		})
	}
	return response
}

func toControlOperationLogConfig(settings *domain.OperationLogConfigSettings) controlOperationLogConfigResponse {
	if settings == nil {
		return controlOperationLogConfigResponse{Items: []controlSSOConfigItemResponse{}}
	}
	items := make([]controlSSOConfigItemResponse, 0, len(settings.Items))
	for _, item := range settings.Items {
		items = append(items, controlSSOConfigItemResponse{
			Key:            item.Key,
			Value:          item.Value,
			EffectiveValue: item.EffectiveValue,
			UpdatedAt:      item.UpdatedAt.Format(time.RFC3339),
		})
	}
	return controlOperationLogConfigResponse{
		UpdateTime: settings.UpdateTime,
		Items:      items,
		Effective:  settings.Effective,
	}
}

func toControlRecallFeedbackConfig(settings *domain.RecallFeedbackConfigSettings) controlRecallFeedbackConfigResponse {
	if settings == nil {
		return controlRecallFeedbackConfigResponse{Items: []controlSSOConfigItemResponse{}}
	}
	items := make([]controlSSOConfigItemResponse, 0, len(settings.Items))
	for _, item := range settings.Items {
		items = append(items, controlSSOConfigItemResponse{
			Key:            item.Key,
			Value:          item.Value,
			EffectiveValue: item.EffectiveValue,
			UpdatedAt:      item.UpdatedAt.Format(time.RFC3339),
		})
	}
	return controlRecallFeedbackConfigResponse{
		UpdateTime: settings.UpdateTime,
		Items:      items,
		Effective:  settings.Effective,
	}
}

func toControlTelemetryPricingConfig(settings *domain.TelemetryPricingConfigSettings, verifierModel, embeddingModel string) controlTelemetryPricingConfigResponse {
	response := controlTelemetryPricingConfigResponse{
		Items: []controlSSOConfigItemResponse{},
		Effective: controlTelemetryPricingRuntimeConfig{
			VerifierModel:  verifierModel,
			EmbeddingModel: embeddingModel,
		},
	}
	if settings == nil {
		return response
	}
	response.UpdateTime = settings.UpdateTime
	response.Items = make([]controlSSOConfigItemResponse, 0, len(settings.Items))
	for _, item := range settings.Items {
		response.Items = append(response.Items, controlSSOConfigItemResponse{
			Key:             item.Key,
			Value:           item.Value,
			EffectiveValue:  item.EffectiveValue,
			ValidationError: item.ValidationError,
			UpdatedAt:       item.UpdatedAt.Format(time.RFC3339),
		})
	}
	response.Effective.VerifierInputUSDPerMillionTokens = settings.Effective.VerifierInputUSDPerMillionTokens
	response.Effective.VerifierOutputUSDPerMillionTokens = settings.Effective.VerifierOutputUSDPerMillionTokens
	response.Effective.EmbeddingInputUSDPerMillionTokens = settings.Effective.EmbeddingInputUSDPerMillionTokens
	response.Effective.ModelPrices = settings.Effective.ModelPrices
	return response
}
