package config

import (
	"strings"

	"github.com/markhuangai/dense-mem/internal/assessor"
)

type aiVerifierAssessmentConfig interface {
	GetAIVerifierMaxInputTokens() int
	GetAIVerifierMaxOutputTokens() int
	GetAIVerifierMaxCandidateContextTokens() int
	GetAIVerifierTokenizer() string
}

// AIVerifierAssessmentBudget contains the semantic limits applied to a single
// integrated assessor request. They intentionally remain optional on
// ConfigProvider so existing test providers do not silently become invalid.
type AIVerifierAssessmentBudget struct {
	MaxInputTokens            int
	MaxOutputTokens           int
	MaxCandidateContextTokens int
	Tokenizer                 string
}

// AIVerifierAssessmentBudgetFor reads the assessor budget from cfg and falls
// back to the V2.4 defaults when an older provider does not expose it.
func AIVerifierAssessmentBudgetFor(cfg ConfigProvider) AIVerifierAssessmentBudget {
	budget := AIVerifierAssessmentBudget{
		MaxInputTokens:            DefaultAIVerifierMaxInputTokens,
		MaxOutputTokens:           DefaultAIVerifierMaxOutputTokens,
		MaxCandidateContextTokens: DefaultAIVerifierMaxCandidateContextTokens,
		Tokenizer:                 DefaultAIVerifierTokenizer,
	}
	assessmentConfig, ok := cfg.(aiVerifierAssessmentConfig)
	if !ok || assessmentConfig == nil {
		return budget
	}
	if value := assessmentConfig.GetAIVerifierMaxInputTokens(); value > 0 {
		budget.MaxInputTokens = value
	}
	if value := assessmentConfig.GetAIVerifierMaxOutputTokens(); value > 0 {
		budget.MaxOutputTokens = value
	}
	if value := assessmentConfig.GetAIVerifierMaxCandidateContextTokens(); value > 0 {
		budget.MaxCandidateContextTokens = value
	}
	if value := strings.TrimSpace(assessmentConfig.GetAIVerifierTokenizer()); value != "" {
		budget.Tokenizer = value
	}

	return budget
}

func (c *Config) GetAIVerifierMaxInputTokens() int {
	if c.AIVerifierMaxInputTokens <= 0 {
		return DefaultAIVerifierMaxInputTokens
	}
	return c.AIVerifierMaxInputTokens
}

func (c *Config) GetAIVerifierMaxOutputTokens() int {
	if c.AIVerifierMaxOutputTokens <= 0 {
		return DefaultAIVerifierMaxOutputTokens
	}
	return c.AIVerifierMaxOutputTokens
}

func (c *Config) GetAIVerifierMaxCandidateContextTokens() int {
	if c.AIVerifierMaxCandidateContextTokens <= 0 {
		return DefaultAIVerifierMaxCandidateContextTokens
	}
	return c.AIVerifierMaxCandidateContextTokens
}

func (c *Config) GetAIVerifierTokenizer() string {
	if tokenizer := strings.TrimSpace(c.AIVerifierTokenizer); tokenizer != "" {
		return tokenizer
	}
	return DefaultAIVerifierTokenizer
}

// SemanticAssessmentLimitsForConfig maps the configured assessor budget into the
// single limits value shared by the provider and placement worker.
func SemanticAssessmentLimitsForConfig(cfg ConfigProvider) assessor.SemanticAssessmentLimits {
	budget := AIVerifierAssessmentBudgetFor(cfg)
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.ProviderModel = cfg.GetAIVerifierModel()
	limits.ProviderSchemaName = assessor.SemanticAssessmentSchemaName
	limits.ProviderTemperatureDisabled = AIVerifierTemperatureDisabled(cfg)
	limits.Tokenizer = budget.Tokenizer
	limits.MaxInputTokens = budget.MaxInputTokens
	limits.MaxOutputTokens = budget.MaxOutputTokens
	limits.MaxCandidateContextTokens = budget.MaxCandidateContextTokens
	return limits
}
