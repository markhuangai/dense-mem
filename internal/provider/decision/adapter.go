package decisionprovider

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

type adapter interface {
	route() string
	wireLimit() int
	prepareState([]byte) ([]byte, error)
	encodePreparedQuestion(string, modelprovider.DecisionQuestion, bool) (preparedDecisionQuestion, error)
	encodePreparedBatch(string, batchOptions, []preparedDecisionGroup) ([]byte, []byte, []modelprovider.DecisionQuestion, preparedDecisionQuestion, error)
	authenticate(*http.Request, config.DecisionProviderConfig) (string, error)
	decodeResponse(string, []byte, []modelprovider.DecisionQuestion) (modelprovider.DecisionResult, string, *modelprovider.DecisionUsage, error)
	refused(int, []byte) bool
	contextRejected(int) bool
	requestID(http.Header) string
}

type codec struct {
	array, stringInput, allowRefusal, predicateConfidence, optionalLegend bool
	envelope                                                              func([]byte) (json.RawMessage, string, *modelprovider.DecisionUsage, error)
}
type openAIAdapter struct{ codec }
type jevAdapter struct{ codec }
type geminiAdapter struct{ codec }
type microsoftAdapter struct {
	codec
	identity azcore.TokenCredential
}

func newAdapter(cfg config.DecisionProviderConfig) (adapter, error) {
	switch cfg.Provider {
	case "openai":
		return openAIAdapter{codec{array: true, stringInput: true}}, nil
	case "typesafe":
		return jevAdapter{codec{allowRefusal: true}}, nil
	case "gemini":
		return geminiAdapter{codec{stringInput: true, predicateConfidence: true, envelope: decodeGeminiEnvelope}}, nil
	case "microsoft":
		a := microsoftAdapter{codec: codec{optionalLegend: true, envelope: decodeMicrosoftEnvelope}}
		if cfg.AuthMode == config.DecisionManagedIdentity {
			cred, err := newIdentity(nil)
			if err != nil {
				return nil, errors.New("could not initialize managed identity")
			}
			a.identity = cred
		}
		return a, nil
	default:
		return nil, errors.New("unsupported decision provider")
	}
}

func newIdentity(transport policy.Transporter) (*azidentity.ManagedIdentityCredential, error) {
	return azidentity.NewManagedIdentityCredential(&azidentity.ManagedIdentityCredentialOptions{ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}}})
}

func (codec) route() string { return "/decisions" }

func (jevAdapter) route() string { return "/systemone" }

func (microsoftAdapter) route() string { return "/systemone" }

func (codec) wireLimit() int { return modelprovider.MaxDecisionRequestWireBytes }

func (jevAdapter) wireLimit() int { return 32 << 20 }

func (codec) refused(int, []byte) bool { return false }

func (geminiAdapter) refused(status int, body []byte) bool {
	return status == 400 && geminiSafetyError(body)
}

func (codec) contextRejected(status int) bool { return status == 413 || status == 422 }

func (microsoftAdapter) contextRejected(status int) bool { return status == 413 }

func (codec) requestID(h http.Header) string { return boundedIdentity(h.Get("x-request-id")) }

func (microsoftAdapter) requestID(h http.Header) string {
	for _, key := range []string{"x-request-id", "apim-request-id", "x-ms-request-id"} {
		if id := h.Get(key); modelprovider.ValidProviderRequestID(id) && id != "" {
			return id
		}
	}
	return ""
}

func (codec) authenticate(r *http.Request, c config.DecisionProviderConfig) (string, error) {
	r.Header.Set("Authorization", "Bearer "+c.APIKey)
	return "", nil
}

func (a jevAdapter) authenticate(r *http.Request, c config.DecisionProviderConfig) (string, error) {
	if c.LongContextEnabled {
		r.Header.Set("TypeSafe-Danger-Zone-Long-Context", "true")
	}
	return a.codec.authenticate(r, c)
}

func (geminiAdapter) authenticate(r *http.Request, c config.DecisionProviderConfig) (string, error) {
	r.Header.Set("x-goog-api-key", c.APIKey)
	return "", nil
}

func (a microsoftAdapter) authenticate(r *http.Request, c config.DecisionProviderConfig) (string, error) {
	if a.identity == nil {
		r.Header.Set("api-key", c.APIKey)
		return "", nil
	}
	token, err := a.identity.GetToken(r.Context(), policy.TokenRequestOptions{Scopes: []string{"https://cognitiveservices.azure.com/.default"}})
	if err != nil || token.Token == "" {
		return "", errors.New("managed identity authentication failed")
	}
	r.Header.Set("Authorization", "Bearer "+token.Token)
	return token.Token, nil
}

func decodeMicrosoftEnvelope(body []byte) (json.RawMessage, string, *modelprovider.DecisionUsage, error) {
	var e struct {
		Model   string          `json:"model"`
		Answers json.RawMessage `json:"answers"`
		Usage   json.RawMessage `json:"usage"`
	}
	if err := strict(body, &e); err != nil {
		return nil, "", nil, err
	}
	var usage *modelprovider.DecisionUsage
	if e.Usage != nil {
		var counts map[string]*int
		if err := strict(e.Usage, &counts); err != nil || counts["input_tokens"] == nil || counts["output_tokens"] == nil {
			return nil, "", nil, errors.New("invalid decision token usage")
		}
		for k, v := range counts {
			if v == nil || *v < 0 || (k != "input_tokens" && k != "output_tokens" && k != "total_tokens") {
				return nil, "", nil, errors.New("invalid decision token counter")
			}
		}
		usage = &modelprovider.DecisionUsage{InputTokens: *counts["input_tokens"], OutputTokens: *counts["output_tokens"]}
		if total := counts["total_tokens"]; total != nil && *total-usage.InputTokens != usage.OutputTokens {
			return nil, "", nil, errors.New("inconsistent decision total")
		}
	}
	if !strings.EqualFold(e.Model, "microsoft-decision-1.1") {
		return nil, "", usage, errors.New("unexpected resolved decision model")
	}
	return e.Answers, e.Model, usage, nil
}
