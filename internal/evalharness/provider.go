package evalharness

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type AnswerTransport struct {
	URL     string
	Key     string
	Client  *http.Client
	Capture *Capture
}

type readerCostKey struct{}

type incompleteAnswer struct{ reason string }

func (e *incompleteAnswer) Error() string { return e.reason }

func (transport AnswerTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	messages := []map[string]string{}
	for _, message := range request.Messages {
		messages = append(messages, map[string]string{"role": message.Role, "content": message.Content})
	}
	body := map[string]any{"model": request.Model, "messages": messages, "max_completion_tokens": request.MaxOutputTokens, "response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": request.SchemaName, "strict": true, "schema": request.Schema}}}
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			Cost    json.RawMessage `json:"cost_usd"`
			Details struct {
				Cached *int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			Input  *int `json:"prompt_tokens"`
			Output *int `json:"completion_tokens"`
			Total  *int `json:"total_tokens"`
		} `json:"usage"`
	}
	client := HTTPClient{Client: transport.Client, ExchangeCapture: transport.Capture}
	if transport.Capture != nil {
		ctx = answerCaptureContext(ctx)
	}
	if err := client.doJSON(ctx, http.MethodPost, endpoint(transport.URL, "/chat/completions"), transport.Key, body, &response); err != nil {
		if errors.Is(err, errMalformedHTTPJSON) {
			return modelprovider.StructuredResult{}, &incompleteAnswer{reason: "answer provider returned malformed JSON"}
		}
		return modelprovider.StructuredResult{}, err
	}
	result := modelprovider.StructuredResult{}
	if response.Usage != nil {
		result.UsageAvailable = true
		if target, ok := ctx.Value(readerCostKey{}).(**float64); ok {
			var cost *float64
			if json.Unmarshal(response.Usage.Cost, &cost) == nil && cost != nil && *cost >= 0 {
				*target = cost
			}
		}
		if cached := response.Usage.Details.Cached; cached != nil && *cached >= 0 {
			result.Diagnostics = &modelprovider.CallDiagnostics{Cache: &modelprovider.CacheDiagnostics{CachedTokens: cached}}
		}
		result.PromptTokens, result.CompletionTokens, result.TotalTokens = -1, -1, -1
		if response.Usage.Input != nil {
			result.PromptTokens = *response.Usage.Input
		}
		if response.Usage.Output != nil {
			result.CompletionTokens = *response.Usage.Output
		}
		if response.Usage.Total != nil {
			result.TotalTokens = *response.Usage.Total
		}
	}
	if len(response.Choices) != 1 {
		return result, &incompleteAnswer{reason: "answer provider must return one complete choice"}
	}
	result.Content = response.Choices[0].Message.Content
	if response.Choices[0].FinishReason != "stop" {
		return result, &incompleteAnswer{reason: "answer provider did not finish a complete response"}
	}
	return result, nil
}

// Request-scoped credentials need the same encoded forms as configured runner credentials.
func answerCaptureContext(ctx context.Context) context.Context {
	secrets := observability.AuthenticationSecretsFromContext(ctx)
	if len(secrets) == 0 {
		return ctx
	}
	for _, secret := range secrets {
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			secrets = append(secrets, encoding.EncodeToString([]byte(secret)))
		}
		encoded := hex.EncodeToString([]byte(secret))
		secrets = append(secrets, encoded, strings.ToUpper(encoded))
	}
	return observability.WithAuthenticationSecrets(ctx, secrets...)
}
