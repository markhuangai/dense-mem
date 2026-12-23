package serverapp

import (
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	settings "github.com/markhuangai/dense-mem/internal/settings"
	settingscontract "github.com/markhuangai/dense-mem/internal/settings/contract"
)

func buildConfigurationApplication(repo settingscontract.AppConfigRepository, audit settings.ConfigAuditPreparer) *settings.AppConfigServiceImpl {
	return settings.NewAppConfigService(repo, audit)
}

func buildDecisionConfigurationApplication(repo settingscontract.AppConfigRepository, audit settings.ConfigAuditPreparer, cfg config.Config, logger observability.LogProvider) *settings.AppConfigServiceImpl {
	return settings.NewAppConfigServiceWithDecisions(repo, audit, decisionOptions(cfg, logger))
}

func decisionOptions(cfg config.Config, logger observability.LogProvider) settings.DecisionSettingsOptions {
	return settings.DecisionSettingsOptions{
		DecisionCache:   cfg.Decision.Configured() && modelprovider.DirectCacheSupport(cfg.Decision.Provider, cfg.Decision.APIURL, cfg.Decision.Model),
		GenerationCache: modelprovider.DirectCacheSupport("chat", cfg.GetAIVerifierAPIURL(), cfg.GetAIRememberModel()), AuthMode: cfg.Decision.AuthMode, Provider: domain.DecisionProviderStatus{
			Configured: cfg.Decision.Configured(), Provider: cfg.Decision.Provider, Model: cfg.Decision.Model, MaxInputTokens: cfg.Decision.MaxInputTokens, MaxQuestionInputTokens: cfg.Decision.MaxQuestionInputTokens, LongContextEnabled: cfg.Decision.LongContextEnabled,
		}, QuestionInputInheritsRequest: cfg.Decision.QuestionInputInheritsRequest, Logger: logger}
}
