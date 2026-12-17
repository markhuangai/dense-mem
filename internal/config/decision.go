package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const (
	DecisionAPIKey          = "api_key"
	DecisionManagedIdentity = "managed_identity"
)

var foundryHost = regexp.MustCompile(`(?i)^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.services\.ai\.azure\.com$`)

type DecisionProviderConfig struct {
	AuthMode                     string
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
	return c.Provider == "openai" || c.Provider == "typesafe" || c.Provider == "gemini" || c.Provider == "microsoft"
}

func (c DecisionProviderConfig) Configured() bool {
	return c.Validate() == nil
}

func loadDecisionProviderConfig() (DecisionProviderConfig, error) {
	c := DecisionProviderConfig{
		Provider: strings.TrimSpace(os.Getenv("AI_DECISION_PROVIDER")),
		AuthMode: strings.TrimSpace(os.Getenv("AI_DECISION_AUTH_MODE")),
		APIURL:   strings.TrimRight(strings.TrimSpace(os.Getenv("AI_DECISION_API_URL")), "/"),
		APIKey:   strings.TrimSpace(os.Getenv("AI_DECISION_API_KEY")),
		Model:    strings.TrimSpace(os.Getenv("AI_DECISION_MODEL")),
	}
	if c.Provider == "" {
		c.Provider = "disabled"
	}
	if c.Provider == "disabled" {
		return c, nil
	}
	var err error
	if c.AuthMode == "" {
		c.AuthMode = DecisionAPIKey
	}
	if c.AuthMode == DecisionManagedIdentity && os.Getenv("AI_DECISION_API_KEY_FILE") != "" {
		return c, &ValidationError{Field: "AI_DECISION_API_KEY_FILE", Message: "must be empty for managed identity"}
	}
	if c.AuthMode == DecisionAPIKey {
		c.APIKey, err = loadCredentialFile("AI_DECISION_API_KEY", c.APIKey)
		if err != nil {
			return c, err
		}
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
		*field.target, err = parseIntOrDefault(field.name, field.fallback)
		if err != nil {
			return c, err
		}
	}
	if (c.Provider == "openai" || c.Provider == "gemini") && strings.TrimSpace(os.Getenv("AI_DECISION_MAX_QUESTION_INPUT_TOKENS")) == "" {
		c.MaxQuestionInputTokens = c.MaxInputTokens
		c.QuestionInputInheritsRequest = true
	}
	c.LongContextEnabled, err = parseBoolOrDefault("AI_DECISION_LONG_CONTEXT_ENABLED", false)
	if err != nil {
		return c, err
	}
	return c, c.Validate()
}

func (c DecisionProviderConfig) Validate() error {
	if !c.supportedProvider() {
		return &ValidationError{Field: "AI_DECISION_PROVIDER", Message: "must be disabled, openai, typesafe, gemini, or microsoft"}
	}
	for _, field := range []struct{ name, value string }{
		{"AI_DECISION_API_URL", c.APIURL}, {"AI_DECISION_MODEL", c.Model},
	} {
		if strings.TrimSpace(field.value) == "" {
			return &ValidationError{Field: field.name, Message: "required for an enabled decision provider"}
		}
	}
	switch c.AuthMode {
	case "", DecisionAPIKey:
		if strings.TrimSpace(c.APIKey) == "" {
			return &ValidationError{Field: "AI_DECISION_API_KEY", Message: "required for API key authentication"}
		}
	case DecisionManagedIdentity:
		if c.Provider != "microsoft" {
			return &ValidationError{Field: "AI_DECISION_AUTH_MODE", Message: "managed_identity requires microsoft"}
		}
		if c.APIKey != "" {
			return &ValidationError{Field: "AI_DECISION_API_KEY", Message: "must be empty for managed identity"}
		}
	default:
		return &ValidationError{Field: "AI_DECISION_AUTH_MODE", Message: "must be api_key or managed_identity"}
	}
	if c.Provider == "gemini" && c.Model != "gemini-decision-1" && c.Model != "gemini-decision-2" {
		return &ValidationError{Field: "AI_DECISION_MODEL", Message: "must be gemini-decision-1 or gemini-decision-2"}
	}
	endpoint, err := url.Parse(c.APIURL)
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil || strings.ContainsAny(c.APIURL, "?#") {
		return &ValidationError{Field: "AI_DECISION_API_URL", Message: "must be an HTTP(S) base URL without credentials, query, or fragment"}
	}
	if c.Provider == "microsoft" {
		if endpoint.Scheme != "https" || strings.HasSuffix(strings.TrimRight(endpoint.Path, "/"), "/systemone") {
			return &ValidationError{Field: "AI_DECISION_API_URL", Message: "use an HTTPS base URL without /systemone"}
		}
		if c.AuthMode == DecisionManagedIdentity && (!foundryHost.MatchString(endpoint.Hostname()) || (endpoint.Port() != "" && endpoint.Port() != "443") || strings.HasSuffix(endpoint.Host, ":") || strings.TrimRight(endpoint.EscapedPath(), "/") != "/providers/microsoft/v1") {
			return &ValidationError{Field: "AI_DECISION_API_URL", Message: "managed identity requires the direct Foundry HTTPS resource base on port 443"}
		}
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
	if provider == "microsoft" && maxQuestion > 32768 {
		return &ValidationError{Field: "AI_DECISION_MAX_QUESTION_INPUT_TOKENS", Message: "Microsoft shared state plus each question must not exceed 32768 tokens"}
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
