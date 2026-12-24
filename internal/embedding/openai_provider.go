package embedding

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// OpenAIEmbeddingProvider implements EmbeddingProviderInterface for OpenAI-compatible APIs.
type OpenAIEmbeddingProvider struct {
	baseURL        string
	apiKey         string
	model          string
	dimensions     int
	omitDimensions bool
	maxBatchItems  int
	timeout        time.Duration
	httpClient     *http.Client
	sem            chan struct{}
	metrics        observability.DiscoverabilityMetrics
}

const (
	// Providers may use long decimal spellings for values that decode to float32;
	// this explicit JSON wire budget is independent of the in-memory type size.
	openAIEmbeddingMaxValueBytes    = 128
	openAIEmbeddingMaxResponseBytes = domain.MaxEmbeddingBatchDocuments*domain.MaxEmbeddingDimensions*openAIEmbeddingMaxValueBytes + (4 << 20)
)

// Compile-time assertion that OpenAIEmbeddingProvider implements EmbeddingProviderInterface.
var _ embeddingcontract.EmbeddingProviderInterface = (*OpenAIEmbeddingProvider)(nil)

// NewOpenAIEmbeddingProvider creates a new OpenAI-compatible embedding provider.
// If httpClient is nil, a default client with the configured timeout is used.
func NewOpenAIEmbeddingProvider(cfg config.ConfigProvider, httpClient *http.Client) *OpenAIEmbeddingProvider {
	timeout := time.Duration(cfg.GetAIEmbeddingTimeoutSeconds()) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Second
	}

	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &OpenAIEmbeddingProvider{
		baseURL:        cfg.GetAIAPIURL(),
		apiKey:         cfg.GetAIAPIKey(),
		model:          cfg.GetAIEmbeddingModel(),
		dimensions:     cfg.GetAIEmbeddingDimensions(),
		omitDimensions: config.AIEmbeddingOmitDimensions(cfg),
		maxBatchItems:  config.AIEmbeddingMaxBatchItems(cfg),
		timeout:        timeout,
		httpClient:     client,
		sem:            make(chan struct{}, config.AIEmbeddingMaxConcurrency(cfg)),
		metrics:        observability.NoopDiscoverabilityMetrics(),
	}
}

// SetMetrics attaches a DiscoverabilityMetrics recorder. A nil value is
// normalised to the noop recorder so call sites need no nil checks.
// Intended for bootstrap-time wiring; not safe to call mid-request.
func (p *OpenAIEmbeddingProvider) SetMetrics(m observability.DiscoverabilityMetrics) {
	if m == nil {
		m = observability.NoopDiscoverabilityMetrics()
	}
	p.metrics = m
}

// Embed returns the embedding for a single text.
func (p *OpenAIEmbeddingProvider) Embed(ctx context.Context, text string) ([]float32, string, error) {
	vecs, model, err := p.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, "", err
	}
	if len(vecs) == 0 {
		return nil, "", &embeddingcontract.ProviderError{
			Provider: "openai",
			Message:  "no embedding returned",
		}
	}
	return vecs[0], model, nil
}

// openAIEmbeddingRequest represents the request body for the OpenAI embeddings API.
type openAIEmbeddingRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions *int     `json:"dimensions,omitempty"`
}

type openAIEmbeddingUsage struct {
	PromptTokens int64 `json:"prompt_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

// openAIEmbeddingResponse represents the response from the OpenAI embeddings API.
type openAIEmbeddingResponse struct {
	Data []struct {
		Index     *int      `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage *openAIEmbeddingUsage `json:"usage"`
	Error *openAIProviderError  `json:"error"`
}

type openAIProviderError struct {
	Code string `json:"code"`
	Type string `json:"type"`
}

const nonJSONProviderErrorMessage = "provider returned a non-JSON error response"

// EmbedBatch returns embeddings for multiple texts in the same order as inputs.
func (p *OpenAIEmbeddingProvider) EmbedBatch(ctx context.Context, texts []string) (vectors [][]float32, model string, err error) {
	defer func() {
		if !embeddingMetricsSuppressed(ctx) && err != nil && !errors.Is(ctx.Err(), context.Canceled) {
			code := classifyEmbeddingError(err)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = "timeout"
			}
			observability.RecordEmbeddingError(ctx, p.metrics, p.model, code)
		}
	}()
	return p.embedBatch(ctx, texts, func(chunkCtx context.Context, chunk []string) ([][]float32, string, error) {
		started := time.Now()
		result, resultModel, chunkErr := p.embedChunk(chunkCtx, chunk)
		if !embeddingMetricsSuppressed(chunkCtx) {
			observability.RecordEmbeddingLatency(chunkCtx, p.metrics, p.model, float64(time.Since(started).Milliseconds()), classifyEmbeddingError(chunkErr))
		}
		return result, resultModel, chunkErr
	})
}

func (p *OpenAIEmbeddingProvider) embedBatch(ctx context.Context, texts []string, embed func(context.Context, []string) ([][]float32, string, error)) ([][]float32, string, error) {
	if len(texts) <= p.maxBatchItems {
		if len(texts) > 0 {
			requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "embedding_batch", Batch: 1, Batches: 1})
		}
		return embed(ctx, texts)
	}

	result := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += p.maxBatchItems {
		end := min(start+p.maxBatchItems, len(texts))
		requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "embedding_batch", Batch: start/p.maxBatchItems + 1, Batches: (len(texts) + p.maxBatchItems - 1) / p.maxBatchItems})
		chunk, _, chunkErr := embed(modelprovider.WithEmbeddingRange(ctx, start, end), texts[start:end])
		if chunkErr != nil {
			return nil, "", chunkErr
		}
		result = append(result, chunk...)
	}
	return result, p.model, nil
}

func (p *OpenAIEmbeddingProvider) embedChunk(ctx context.Context, texts []string) (vectors [][]float32, model string, err error) {
	wait := observability.StartMCPStage(ctx, "provider_wait")
	err = modelprovider.AcquireConcurrency(ctx, p.sem)
	wait.Finish(err)
	if err != nil {
		return nil, "", err
	}
	defer modelprovider.ReleaseConcurrency(p.sem)
	attempt := observability.StartMCPStage(ctx, "provider_attempt")
	defer func() { attempt.Finish(err) }()

	url := strings.TrimSuffix(p.baseURL, "/") + "/embeddings"

	reqBody := openAIEmbeddingRequest{
		Model: p.model,
		Input: texts,
	}

	if !p.omitDimensions {
		reqBody.Dimensions = &p.dimensions
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, "", &embeddingcontract.ProviderError{
			Provider: "openai",
			Message:  "failed to marshal request",
			Cause:    err,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", &embeddingcontract.ProviderError{
			Provider: "openai",
			Message:  "failed to create request",
			Cause:    err,
		}
	}

	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Content-Type", "application/json")

	if modelprovider.AdmissionCallbackFromContext(ctx) != nil {
		identity := modelprovider.RequestIdentity{Provider: "openai", Model: p.model, Policy: "embeddings", RequestHash: fmt.Sprintf("%x", sha256.Sum256(bodyBytes))}
		if err := modelprovider.NotifyRequestAdmission(ctx, identity); err != nil {
			return nil, "", err
		}
	}
	attemptStart := time.Now()
	resp, err := p.httpClient.Do(req)
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = classifyEmbeddingError(err)
		}
		observability.RecordEmbeddingProviderAttempt(ctx, p.metrics, p.model, time.Since(attemptStart).Seconds(), outcome)
	}()
	if err != nil {
		recordEmbeddingExchange(ctx, p.model, bodyBytes, nil, "", 0, "no_response", nil, err)
		return nil, "", &embeddingcontract.ProviderError{
			Provider: "openai",
			Message:  "request failed",
			Cause:    err,
		}
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, openAIEmbeddingMaxResponseBytes+1))
	if err != nil {
		recordEmbeddingExchange(ctx, p.model, bodyBytes, rawBody, resp.Header.Get("Content-Type"), resp.StatusCode, "response_read_failed", nil, err)
		if resp.StatusCode != http.StatusOK {
			var partial openAIEmbeddingResponse
			_ = json.Unmarshal(rawBody, &partial)
			return nil, "", &embeddingcontract.ProviderHTTPError{Status: resp.StatusCode, Message: nonJSONProviderErrorMessage, Code: providerErrorCode(partial.Error), Type: providerErrorType(partial.Error), RetryAfter: retryAfterDuration(resp.Header.Get("Retry-After"))}
		}
		return nil, "", &embeddingcontract.ProviderError{
			Provider:     "openai",
			Message:      "failed to read response",
			Cause:        err,
			FailureCode:  "provider_network_error",
			FailureClass: "transient",
		}
	}
	if len(rawBody) > openAIEmbeddingMaxResponseBytes {
		recordEmbeddingExchange(ctx, p.model, bodyBytes, rawBody, resp.Header.Get("Content-Type"), resp.StatusCode, "response_too_large", nil, nil)
		return nil, "", &embeddingcontract.ProviderError{Provider: "openai", Message: "provider response exceeds transport limit", FailureCode: "provider_response_invalid", FailureClass: "provider_action_required"}
	}
	var respBody openAIEmbeddingResponse
	if err := json.Unmarshal(rawBody, &respBody); err != nil {
		recordEmbeddingExchange(ctx, p.model, bodyBytes, rawBody, resp.Header.Get("Content-Type"), resp.StatusCode, "captured", nil, nil)
		if resp.StatusCode != http.StatusOK {
			return nil, "", &embeddingcontract.ProviderHTTPError{
				Status:     resp.StatusCode,
				Message:    nonJSONProviderErrorMessage,
				RetryAfter: retryAfterDuration(resp.Header.Get("Retry-After")),
			}
		}
		if resp.StatusCode == http.StatusOK {
			observability.RecordAIOperationUnpriced(ctx, p.metrics, observability.AIComponentEmbedding, p.model, "missing_usage")
		}
		return nil, "", &embeddingcontract.ProviderError{
			Provider:     "openai",
			Message:      "provider response was invalid",
			Cause:        err,
			FailureCode:  "provider_response_invalid",
			FailureClass: "provider_action_required",
		}
	}
	dimensions := make([]int, len(respBody.Data))
	for index, item := range respBody.Data {
		dimensions[index] = len(item.Embedding)
	}
	recordEmbeddingExchange(ctx, p.model, bodyBytes, rawBody, resp.Header.Get("Content-Type"), resp.StatusCode, "captured", dimensions, nil)

	if resp.StatusCode != http.StatusOK {
		return nil, "", &embeddingcontract.ProviderHTTPError{
			Status:     resp.StatusCode,
			Message:    fmt.Sprintf("provider returned status %d", resp.StatusCode),
			Code:       providerErrorCode(respBody.Error),
			Type:       providerErrorType(respBody.Error),
			RetryAfter: retryAfterDuration(resp.Header.Get("Retry-After")),
		}
	}
	if err := p.recordEmbeddingUsage(ctx, respBody.Usage, len(texts)); err != nil {
		return nil, "", err
	}

	if len(respBody.Data) != len(texts) {
		return nil, "", &embeddingcontract.ProviderError{
			Provider:     "openai",
			Message:      fmt.Sprintf("expected %d embeddings, got %d", len(texts), len(respBody.Data)),
			FailureCode:  "provider_response_invalid",
			FailureClass: "provider_action_required",
		}
	}

	hasIndexes := false
	for _, item := range respBody.Data {
		if item.Index != nil {
			hasIndexes = true
			break
		}
	}
	result := make([][]float32, len(respBody.Data))
	seen := make([]bool, len(respBody.Data))
	for responseIndex, item := range respBody.Data {
		if len(item.Embedding) != p.dimensions {
			return nil, "", &embeddingcontract.ProviderError{
				Provider:     "openai",
				Message:      fmt.Sprintf("expected %d dimensions, got %d at index %d", p.dimensions, len(item.Embedding), responseIndex),
				FailureCode:  "provider_response_invalid",
				FailureClass: "provider_action_required",
			}
		}
		outputIndex := responseIndex
		if hasIndexes {
			if item.Index == nil || *item.Index < 0 || *item.Index >= len(result) || seen[*item.Index] {
				return nil, "", &embeddingcontract.ProviderError{
					Provider:     "openai",
					Message:      fmt.Sprintf("invalid embedding index at response position %d", responseIndex),
					FailureCode:  "provider_response_invalid",
					FailureClass: "provider_action_required",
				}
			}
			outputIndex = *item.Index
			seen[outputIndex] = true
		}
		result[outputIndex] = item.Embedding
	}

	return result, p.model, nil
}

func recordEmbeddingExchange(ctx context.Context, model string, requestBody, responseBody []byte, responseContentType string, statusCode int, outcome string, embeddingDimensions []int, transportErr error) {
	recorder := modelprovider.ExchangeRecorderFromContext(ctx)
	if recorder == nil {
		return
	}
	captureState := ""
	if len(requestBody) > modelprovider.MaxProviderDiagnosticBodyBytes || len(responseBody) > modelprovider.MaxProviderDiagnosticBodyBytes {
		captureState = "truncated"
	}
	if failure := modelprovider.TransientNetworkFailure(transportErr); failure != "" {
		if outcome == "no_response" {
			captureState = "no_response"
		} else if captureState == "" {
			captureState = "interrupted"
		}
		outcome = failure
	}
	now := time.Now()
	exchange := modelprovider.ProviderExchange{
		Component: "embedding", Model: model,
		RequestBody: append([]byte(nil), requestBody...), ResponseBody: responseBody, ResponseBodySize: len(responseBody),
		RequestContentType: "application/json", ResponseContentType: responseContentType,
		StatusCode: statusCode, Outcome: outcome, CaptureState: captureState, StartedAt: now, CompletedAt: now,
	}
	if embeddingDimensions != nil {
		exchange.ResponseBodyProjection = modelprovider.ProjectEmbeddingProviderResponse(responseBody, embeddingDimensions)
	}
	recorder.RecordProviderExchange(ctx, exchange)
}

func (p *OpenAIEmbeddingProvider) recordEmbeddingUsage(ctx context.Context, usage *openAIEmbeddingUsage, itemCount int) error {
	if usage == nil {
		observability.RecordAIOperationUnpriced(ctx, p.metrics, observability.AIComponentEmbedding, p.model, "missing_usage")
		return nil
	}
	inputTokens := usage.PromptTokens
	if inputTokens == 0 && usage.TotalTokens > 0 {
		inputTokens = usage.TotalTokens
	}
	totalTokens := usage.TotalTokens
	if totalTokens == 0 && inputTokens > 0 {
		totalTokens = inputTokens
	}
	observability.RecordEmbeddingTokens(ctx, p.metrics, p.model, inputTokens, totalTokens)
	observability.RecordAIOperationUsage(ctx, p.metrics, observability.AIOperationUsage{
		Component:   observability.AIComponentEmbedding,
		Model:       p.model,
		InputTokens: inputTokens,
		ItemCount:   itemCount,
		Source:      observability.AITokenSourceProvider,
	})
	return modelprovider.NotifyEmbeddingUsage(ctx, inputTokens)
}

func providerErrorCode(err *openAIProviderError) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(err.Code)
}

func providerErrorType(err *openAIProviderError) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(err.Type)
}

func retryAfterDuration(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 {
		return time.Duration(seconds * float64(time.Second))
	}
	if retryAt, err := http.ParseTime(value); err == nil {
		if delay := time.Until(retryAt); delay > 0 {
			return delay
		}
	}
	return 0
}

// ModelName returns the configured model identifier.
func (p *OpenAIEmbeddingProvider) ModelName() string {
	return p.model
}

// Dimensions returns the configured vector length.
func (p *OpenAIEmbeddingProvider) Dimensions() int {
	return p.dimensions
}

// IsAvailable returns true when the provider is configured to serve requests.
func (p *OpenAIEmbeddingProvider) IsAvailable() bool {
	return p.baseURL != "" && p.apiKey != "" && p.model != "" && p.dimensions > 0
}
