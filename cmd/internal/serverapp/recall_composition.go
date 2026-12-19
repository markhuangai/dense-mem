package serverapp

import (
	"context"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recall "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"time"
)

type recallApplicationDependencies struct {
	EvaluationProfile     recallcontract.EvaluationProfile
	ExpansionEnabled      bool
	Hop                   recall.HopConfig
	DisableQueryEmbedding bool
	Decisions             modelprovider.DecisionProvider
	DecisionSettings      modelprovider.DecisionSettings
	Logger                observability.LogProvider
	DiagnosticProtector   observability.DiagnosticProtector
	Search                recallcontract.SearchRepository
	Provider              embeddingcontract.EmbeddingProviderInterface

	TopicMaintenanceConfig recall.TopicMaintenanceConfigProvider
	Metrics                observability.DiscoverabilityMetrics
}

func buildRecallApplication(deps recallApplicationDependencies) recall.RecallService {
	return recall.NewRecallService(deps.recallDependencies())
}

func (deps recallApplicationDependencies) recallDependencies() recall.RecallDependencies {
	return recall.RecallDependencies{
		EvaluationProfile: deps.EvaluationProfile,
		Hop:               deps.Hop,
		ExpansionEnabled:  deps.ExpansionEnabled, DisableQueryEmbedding: deps.DisableQueryEmbedding,
		Decisions: deps.Decisions, DecisionSettings: deps.DecisionSettings, Logger: deps.Logger,
		DiagnosticProtector:    deps.DiagnosticProtector,
		Search:                 deps.Search,
		Provider:               deps.Provider,
		TopicMaintenanceConfig: deps.TopicMaintenanceConfig,
		Metrics:                deps.Metrics,
	}
}

// recallHopConfig shares the configured server transport and its admission gate;
// never create a second model client or inherit the MCP caller's reader model.
func recallHopConfig(cfg config.Config, transport modelprovider.StructuredTransport, limits assessor.SemanticAssessmentLimits, logger observability.LogProvider, readEnabled func(context.Context) (bool, error)) recall.HopConfig {
	return recall.HopConfig{ReadEnabled: readEnabled, EvaluationExpected: cfg.RecallEvaluationHopExpected,
		EvaluationDecisionRerank: cfg.RecallEvaluationRerankScope.JobID != "", EvaluationRerankScope: cfg.RecallEvaluationRerankScope,
		Timeout:   time.Duration(cfg.GetAIVerifierTimeoutSeconds()) * time.Second,
		Transport: transport, Model: aiSessionModelsForConfig(&cfg).remember, Tokenizer: limits.Tokenizer, MaxInputTokens: limits.MaxInputTokens,
		MaxOutputTokens: limits.MaxOutputTokens, DisableTemperature: limits.ProviderTemperatureDisabled, Decision: decisionOptions(cfg, logger).Provider}
}
