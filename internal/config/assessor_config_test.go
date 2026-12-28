package config

import "testing"

type assessorConfigProviderStub struct {
	ConfigProvider
	inputTokens            int
	outputTokens           int
	candidateContextTokens int
	predicateOptions       int
	tokenizer              string
}

type legacyAssessorConfigProviderStub struct {
	ConfigProvider
	inputTokens            int
	outputTokens           int
	candidateContextTokens int
	tokenizer              string
}

func (s legacyAssessorConfigProviderStub) GetAIVerifierMaxInputTokens() int {
	return s.inputTokens
}

func (s legacyAssessorConfigProviderStub) GetAIVerifierMaxOutputTokens() int {
	return s.outputTokens
}

func (s legacyAssessorConfigProviderStub) GetAIVerifierMaxCandidateContextTokens() int {
	return s.candidateContextTokens
}

func (s legacyAssessorConfigProviderStub) GetAIVerifierTokenizer() string {
	return s.tokenizer
}

func (s assessorConfigProviderStub) GetAIVerifierMaxInputTokens() int {
	return s.inputTokens
}

func (s assessorConfigProviderStub) GetAIVerifierMaxOutputTokens() int {
	return s.outputTokens
}

func (s assessorConfigProviderStub) GetAIVerifierMaxCandidateContextTokens() int {
	return s.candidateContextTokens
}

func (s assessorConfigProviderStub) GetAIVerifierTokenizer() string {
	return s.tokenizer
}

func TestMemoryAutoWriteConfidenceThresholdDefaultsOnlyWhenUnset(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MemoryAutoWriteConfidenceThreshold; got != DefaultMemoryAutoWriteConfidenceThreshold {
		t.Fatalf("omitted threshold = %v, want %v", got, DefaultMemoryAutoWriteConfidenceThreshold)
	}

	t.Setenv("MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MemoryAutoWriteConfidenceThreshold; got != 0 {
		t.Fatalf("explicit zero threshold = %v, want 0", got)
	}
}

func TestLoadAssessorTokenBudgetAndRejectsObsoleteVariables(t *testing.T) {
	t.Run("overrides", func(t *testing.T) {
		clearEnv()
		setRequiredEnv()
		t.Setenv("AI_VERIFIER_MAX_INPUT_TOKENS", "1234")
		t.Setenv("AI_VERIFIER_MAX_OUTPUT_TOKENS", "567")
		t.Setenv("AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS", "789")
		t.Setenv("AI_VERIFIER_TOKENIZER", "cl100k_base")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}
		budget := AIVerifierAssessmentBudgetFor(&cfg)
		if budget.MaxInputTokens != 1234 || budget.MaxOutputTokens != 567 || budget.MaxCandidateContextTokens != 789 || budget.Tokenizer != "cl100k_base" {
			t.Fatalf("assessor budget = %#v", budget)
		}
	})

	for _, tc := range []struct {
		name  string
		key   string
		value string
	}{
		{"assessor prefix", "AI_ASSESSOR_MODEL", "old"},
		{"input bytes", "AI_VERIFIER_MAX_INPUT_BYTES", "131072"},
		{"output bytes", "AI_VERIFIER_MAX_OUTPUT_BYTES", "131072"},
		{"candidate bytes", "AI_VERIFIER_MAX_CANDIDATE_CONTEXT_BYTES", "32768"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv()
			setRequiredEnv()
			t.Setenv(tc.key, tc.value)
			_, err := Load()
			if err == nil {
				t.Fatal("Load() expected obsolete assessor configuration error, got nil")
			}
			validationErr, ok := err.(*ValidationError)
			if !ok || validationErr.Field != tc.key {
				t.Fatalf("Load() error = %v, want %s validation error", err, tc.key)
			}
		})
	}
}

func TestAssessorConfigFallbacks(t *testing.T) {
	budget := AIVerifierAssessmentBudgetFor(assessorConfigProviderStub{
		inputTokens:            -1,
		outputTokens:           0,
		candidateContextTokens: -2,
		tokenizer:              "   ",
	})
	if budget != (AIVerifierAssessmentBudget{
		MaxInputTokens:            DefaultAIVerifierMaxInputTokens,
		MaxOutputTokens:           DefaultAIVerifierMaxOutputTokens,
		MaxCandidateContextTokens: DefaultAIVerifierMaxCandidateContextTokens,
		Tokenizer:                 DefaultAIVerifierTokenizer,
	}) {
		t.Fatalf("fallback budget = %#v", budget)
	}

	budget = AIVerifierAssessmentBudgetFor(assessorConfigProviderStub{
		inputTokens:            10,
		outputTokens:           20,
		candidateContextTokens: 30,
		predicateOptions:       40,
		tokenizer:              " custom ",
	})
	if budget != (AIVerifierAssessmentBudget{MaxInputTokens: 10, MaxOutputTokens: 20, MaxCandidateContextTokens: 30, Tokenizer: "custom"}) {
		t.Fatalf("configured budget = %#v", budget)
	}
}

func TestAssessorBudgetPreservesLegacyOptionalConfig(t *testing.T) {
	budget := AIVerifierAssessmentBudgetFor(legacyAssessorConfigProviderStub{
		inputTokens:            10,
		outputTokens:           20,
		candidateContextTokens: 30,
		tokenizer:              "legacy-tokenizer",
	})

	if budget != (AIVerifierAssessmentBudget{
		MaxInputTokens:            10,
		MaxOutputTokens:           20,
		MaxCandidateContextTokens: 30,
		Tokenizer:                 "legacy-tokenizer",
	}) {
		t.Fatalf("legacy assessor budget = %#v", budget)
	}
}
