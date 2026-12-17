package config

import (
	"fmt"
	"net/url"
	"strings"
)

type DecisionProviderConfig struct {
	Provider                     string
	APIURL                       string
	APIKey                       string `json:"-"`
	Model                        string
	MaxInputTokens               int
	MaxQuestionInputTokens       int
	QuestionInputInheritsRequest bool `json:"-"`
	TimeoutSeconds               int
	MaxConcurrency               int
	LongContextEnabled           bool
}

func (c DecisionProviderConfig) supportedProvider() bool {
	return c.Provider == "openai" || c.Provider == "typesafe" || c.Provider == "gemini"
}

func (c DecisionProviderConfig) Configured() bool {
	return c.supportedProvider() &&
		c.APIURL != "" && c.APIKey != "" && c.Model != "" &&
		c.MaxInputTokens > 0 && c.MaxQuestionInputTokens > 0
}

func (in inputs) loadDecisionProviderConfig() (DecisionProviderConfig, error) {
	c := DecisionProviderConfig{
		Provider: strings.TrimSpace(in.get("AI_DECISION_PROVIDER")),
		APIURL:   strings.TrimRight(strings.TrimSpace(in.get("AI_DECISION_API_URL")), "/"),
		APIKey:   strings.TrimSpace(in.get("AI_DECISION_API_KEY")),
		Model:    strings.TrimSpace(in.get("AI_DECISION_MODEL")),
	}
	if c.Provider == "" {
		c.Provider = "disabled"
	}
	if c.Provider == "disabled" {
		return c, nil
	}
	var err error
	c.APIKey, err = in.loadCredentialFile("AI_DECISION_API_KEY", c.APIKey)
	if err != nil {
		return c, err
	}
	for _, field := range []struct {
		name     string
		fallback int
		target   *int
	}{
		{"AI_DECISION_MAX_INPUT_TOKENS", 0, &c.MaxInputTokens},
		{"AI_DECISION_MAX_QUESTION_INPUT_TOKENS", 0, &c.MaxQuestionInputTokens},
		{"AI_DECISION_TIMEOUT_SECONDS", 10, &c.TimeoutSeconds},
		{"AI_DECISION_MAX_CONCURRENCY", 4, &c.MaxConcurrency},
	} {
		*field.target, err = in.parseIntOrDefault(field.name, field.fallback)
		if err != nil {
			return c, err
		}
	}
	if (c.Provider == "openai" || c.Provider == "gemini") && strings.TrimSpace(in.get("AI_DECISION_MAX_QUESTION_INPUT_TOKENS")) == "" {
		c.MaxQuestionInputTokens = c.MaxInputTokens
		c.QuestionInputInheritsRequest = true
	}
	c.LongContextEnabled, err = in.parseBoolOrDefault("AI_DECISION_LONG_CONTEXT_ENABLED", false)
	if err != nil {
		return c, err
	}
	return c, c.Validate()
}

func (c DecisionProviderConfig) Validate() error {
	if !c.supportedProvider() {
		return &ValidationError{Field: "AI_DECISION_PROVIDER", Message: "must be disabled, openai, typesafe, or gemini"}
	}
	for _, field := range []struct{ name, value string }{
		{"AI_DECISION_API_URL", c.APIURL}, {"AI_DECISION_API_KEY", c.APIKey}, {"AI_DECISION_MODEL", c.Model},
	} {
		if strings.TrimSpace(field.value) == "" {
			return &ValidationError{Field: field.name, Message: "required for an enabled decision provider"}
		}
	}
	if c.Provider == "gemini" && c.Model != "gemini-decision-1" && c.Model != "gemini-decision-2" {
		return &ValidationError{Field: "AI_DECISION_MODEL", Message: "must be gemini-decision-1 or gemini-decision-2"}
	}
	endpoint, err := url.Parse(c.APIURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return &ValidationError{Field: "AI_DECISION_API_URL", Message: "must be an HTTP(S) base URL without credentials, query, or fragment"}
	}
	for _, field := range []struct {
		name  string
		value int
	}{
		{"AI_DECISION_TIMEOUT_SECONDS", c.TimeoutSeconds}, {"AI_DECISION_MAX_CONCURRENCY", c.MaxConcurrency},
	} {
		if field.value <= 0 {
			return &ValidationError{Field: field.name, Message: "must be greater than zero"}
		}
	}
	if err := ValidateDecisionTokenBudgets(c.Provider, c.LongContextEnabled, c.MaxInputTokens, c.MaxQuestionInputTokens); err != nil {
		return err
	}
	if c.TimeoutSeconds > 86400 || c.MaxConcurrency > 128 {
		return &ValidationError{Field: "AI_DECISION_PROVIDER", Message: "timeout must not exceed 86400 seconds and concurrency must not exceed 128"}
	}
	if c.LongContextEnabled && c.Provider != "typesafe" {
		return &ValidationError{Field: "AI_DECISION_LONG_CONTEXT_ENABLED", Message: "is supported only by typesafe"}
	}
	return nil
}

func ValidateDecisionTokenBudgets(provider string, longContext bool, maxInput, maxQuestion int) error {
	if maxInput <= 0 {
		return &ValidationError{Field: "AI_DECISION_MAX_INPUT_TOKENS", Message: "must be greater than zero"}
	}
	if maxQuestion <= 0 {
		return &ValidationError{Field: "AI_DECISION_MAX_QUESTION_INPUT_TOKENS", Message: "must be greater than zero"}
	}
	if maxQuestion > maxInput {
		return &ValidationError{Field: "AI_DECISION_MAX_QUESTION_INPUT_TOKENS", Message: "must not exceed AI_DECISION_MAX_INPUT_TOKENS"}
	}
	if provider == "gemini" && maxInput > 262144 {
		return &ValidationError{Field: "AI_DECISION_MAX_INPUT_TOKENS", Message: "configured Gemini input must not exceed 262144 tokens per request"}
	}
	if provider == "typesafe" {
		requestLimit, questionLimit := 64000, 32000
		if longContext {
			requestLimit, questionLimit = 262000, 262000
		}
		if maxInput > requestLimit {
			return &ValidationError{Field: "AI_DECISION_MAX_INPUT_TOKENS", Message: fmt.Sprintf("configured TypeSafe limits must not exceed %d per request and %d per question", requestLimit, questionLimit)}
		}
		if maxQuestion > questionLimit {
			return &ValidationError{Field: "AI_DECISION_MAX_QUESTION_INPUT_TOKENS", Message: fmt.Sprintf("configured TypeSafe limits must not exceed %d per request and %d per question", requestLimit, questionLimit)}
		}
	}
	return nil
}
