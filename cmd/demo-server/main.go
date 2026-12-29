package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/cmd/internal/demo"
	demopostgres "github.com/markhuangai/dense-mem/cmd/internal/demo/postgres"
	demoservice "github.com/markhuangai/dense-mem/cmd/internal/demo/service"
	"github.com/markhuangai/dense-mem/cmd/internal/serverapp"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := checkHealth(); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	processCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serverapp.RunFromEnvironment(processCtx, demoRuntimeOptions()); err != nil {
		serverapp.LogCommandFailure(processCtx, err)
		os.Exit(1)
	}
}

func validateDemoStartupConfig(cfg *config.Config) error {
	required := []struct {
		field string
		value string
	}{
		{"AI_API_URL", cfg.GetAIAPIURL()},
		{"AI_API_KEY", cfg.GetAIAPIKey()},
		{"AI_API_EMBEDDING_MODEL", cfg.GetAIEmbeddingModel()},
		{"AI_VERIFIER_MODEL", cfg.GetAIVerifierModel()},
		{"REDIS_ADDR", cfg.GetRedisAddr()},
	}
	for _, item := range required {
		if strings.TrimSpace(item.value) == "" {
			return &config.ValidationError{Field: item.field, Message: "required for demo server startup"}
		}
	}
	if cfg.GetAIEmbeddingDimensions() <= 0 {
		return &config.ValidationError{Field: "AI_API_EMBEDDING_DIMENSIONS", Message: "required for demo server startup"}
	}
	if !serverapp.VerifierConfigured(cfg) {
		return &config.ValidationError{Field: "AI_VERIFIER_MODEL", Message: "verifier configuration is required for demo server startup"}
	}
	return nil
}

func demoRuntimeOptions() serverapp.RuntimeOptions {
	quotas := demoservice.DefaultQuotas()
	var manager *demoservice.QuotaManager
	return serverapp.RuntimeOptions{
		ValidateStartup:      validateDemoStartupConfig,
		DisposableTrials:     true,
		DisableControlPortal: true,
		RequireRedis:         true,
		MetricsOnlyAddr:      ":8091",
		ConfigureRegistry: func(_ context.Context, runtime serverapp.RuntimeContext, reg registry.Registry) (registry.Registry, error) {
			manager = demoservice.NewQuotaManager(runtime.CounterStore, quotas)
			return demo.WrapRegistry(reg, manager)
		},
		RegisterRoutes: func(runtime serverapp.RuntimeContext) error {
			teams, ok := runtime.TeamService.(demoservice.TrialTeams)
			if !ok {
				return errors.New("demo trial team service unavailable")
			}
			provisioner := demoservice.NewProvisioner(teams, runtime.CredentialService, runtime.CounterStore, quotas)
			demo.RegisterRoutes(runtime.Echo, provisioner, os.Getenv("DEMO_PUBLIC_BASE_URL"), runtime.Config.UserPortalBasePath)
			return nil
		},
		BuildWorker: func(_ context.Context, runtime serverapp.RuntimeContext) (serverapp.RuntimeWorker, error) {
			repo := demopostgres.NewRepository(runtime.PostgresDB, runtime.RLS)
			cleaner := demoservice.NewCleaner(repo, runtime.TeamService, runtime.TrialEraser, runtime.Logger, 10*time.Minute)
			return cleaner, nil
		},
		PostAuthMiddleware:   []echo.MiddlewareFunc{deferredDemoQuotaMiddleware(&manager)},
		UserPortalMiddleware: []echo.MiddlewareFunc{deferredDemoQuotaMiddleware(&manager)},
	}
}

func deferredDemoQuotaMiddleware(manager **demoservice.QuotaManager) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if manager == nil || *manager == nil {
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "demo quota store unavailable")
			}
			return demo.RequestQuotaMiddleware(*manager)(next)(c)
		}
	}
}
