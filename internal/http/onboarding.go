package http

import (
	"context"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/http/dto"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/onboarding"
)

const providerTestBody = "onboarding_provider_test_body"

type onboardingProbe interface {
	Run(context.Context) onboarding.ProbeResult
}

func registerControlOnboarding(api *echo.Group, status *access.OnboardingService, probe onboardingProbe) {
	if status != nil {
		api.GET("/onboarding", func(c *echo.Context) error {
			selection, err := onboardingSelection(c, true)
			if err != nil {
				return err
			}
			ctx, viewer := onboardingOperator(c.Request().Context())
			view, err := status.Control(ctx, viewer, selection)
			if err != nil {
				return err
			}
			c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
			return response.SuccessOK(c, view)
		})
	}
	if probe != nil {
		api.POST("/onboarding/provider-test", func(c *echo.Context) error {
			if _, err := onboardingSelection(c, false); err != nil {
				return err
			}
			ctx, _ := onboardingOperator(c.Request().Context())
			c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
			return response.SuccessOK(c, probe.Run(ctx))
		}, httpmw.BindAndValidateStrict[dto.OnboardingProviderTestRequest](providerTestBody))
	}
}

func registerUserOnboarding(api *echo.Group, status *access.OnboardingService) {
	if status == nil {
		return
	}
	api.GET("/onboarding", func(c *echo.Context) error {
		if _, err := onboardingSelection(c, false); err != nil {
			return err
		}
		result, err := status.User(c.Request().Context())
		if err != nil {
			return err
		}
		c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
		return response.SuccessOK(c, result)
	}, httpmw.RequireScopes("read"))
}

func onboardingSelection(c *echo.Context, allowTeam bool) (uuid.UUID, error) {
	query, err := url.ParseQuery(c.Request().URL.RawQuery)
	if err != nil {
		return uuid.Nil, httperr.New(httperr.VALIDATION_ERROR, "invalid onboarding query")
	}
	if len(query) == 0 {
		return uuid.Nil, nil
	}
	if !allowTeam || len(query) != 1 || len(query["team_id"]) != 1 {
		return uuid.Nil, httperr.New(httperr.VALIDATION_ERROR, "unsupported onboarding query")
	}
	raw := query["team_id"][0]
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil || id.String() != raw {
		return uuid.Nil, httperr.New(httperr.VALIDATION_ERROR, "team_id must be one canonical UUID")
	}
	return id, nil
}

func onboardingOperator(ctx context.Context) (context.Context, string) {
	viewer := strings.TrimPrefix(controlPortalActorFromContext(ctx), "control_portal:")
	switch viewer {
	case "token_session", "sso":
		id, _ := uuid.Parse(controlPortalActorIdentityFromContext(ctx))
		return observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: id, Class: viewer}), viewer
	default:
		return ctx, "control_token"
	}
}
