package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type embeddingExchangeRecorder struct {
	exchanges []modelprovider.ProviderExchange
}

func embeddingMetricTotal(t *testing.T, metrics *observability.PrometheusMetrics, name string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	total := 0
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2)
		value, err := strconv.Atoi(fields[1])
		require.NoError(t, err)
		total += value
	}
	return total
}

func (r *embeddingExchangeRecorder) RecordProviderExchange(_ context.Context, exchange modelprovider.ProviderExchange) {
	r.exchanges = append(r.exchanges, exchange)
}

func TestOpenAIProviderRecordsBoundedExchange(t *testing.T) {
	const response = `{"data":[{"embedding":[0.1,0.2]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2,
	}, srv.Client())
	recorder := &embeddingExchangeRecorder{}
	ctx := modelprovider.WithExchangeRecorder(context.Background(), recorder)
	_, _, err := p.Embed(ctx, "capture me")
	require.NoError(t, err)
	require.Len(t, recorder.exchanges, 1)
	require.Equal(t, "embedding", recorder.exchanges[0].Component)
	require.Equal(t, response, string(recorder.exchanges[0].ResponseBody))
	require.Contains(t, string(recorder.exchanges[0].RequestBody), "embedding-model")
}

func TestOpenAIProviderConflictRetainsDiagnosticWithoutRetry(t *testing.T) {
	const body = `{"error":{"message":"fixture conflict detail","code":"fixture_embedding_conflict"}}`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "fixture-key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2,
	}, srv.Client())
	recorder := &embeddingExchangeRecorder{}
	_, _, err := p.Embed(modelprovider.WithExchangeRecorder(context.Background(), recorder), "conflict input")
	require.Error(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, embeddingcontract.FailureMetadata{Class: "provider_action_required", Code: "provider_contract_rejected", StatusCode: 409}, embeddingcontract.ClassifyFailure(err))
	require.NotContains(t, err.Error(), "fixture conflict detail")
	require.Len(t, recorder.exchanges, 1)
	require.Equal(t, 409, recorder.exchanges[0].StatusCode)
	require.Equal(t, body, string(recorder.exchanges[0].ResponseBody))
}

func TestOpenAIProviderAcceptsEmbeddingResponseAboveDiagnosticRetentionCap(t *testing.T) {
	padding := strings.Repeat("x", 17<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.1,0.2]}],"padding":"`+padding+`"}`)
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2,
	}, srv.Client())
	_, _, err := p.Embed(context.Background(), "capture me")
	require.NoError(t, err)
}

func TestOpenAIProviderAcceptsLongJSONNumberWithinWireBudget(t *testing.T) {
	longNumber := "0." + strings.Repeat("1", 48)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"embedding":[`+longNumber+`]}],"model":"embedding-model"}`)
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 1,
	}, srv.Client())
	_, _, err := p.Embed(context.Background(), "long number")
	require.NoError(t, err)
}

func TestOpenAIProvider_Embed_SendsBearerAuth(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "sk-123",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	vec, model, err := p.Embed(context.Background(), "hello")
	require.NoError(t, err)
	assert.Equal(t, "Bearer sk-123", gotAuth)
	assert.Equal(t, "m", model)
	assert.Equal(t, []float32{0.1, 0.2}, vec)
	assert.NotContains(t, gotBody, "api_key", "API key must not appear in body")
}

func TestOpenAIProvider_EmbedBatch_HappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify headers
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		// Parse and verify request body
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		assert.Equal(t, "text-embedding-3-small", reqBody["model"])
		assert.Equal(t, float64(3), reqBody["dimensions"])

		input, ok := reqBody["input"].([]interface{})
		require.True(t, ok)
		assert.Len(t, input, 2)
		assert.Equal(t, "hello", input[0])
		assert.Equal(t, "world", input[1])

		// Return response with two embeddings
		resp := `{"data":[{"embedding":[0.1,0.2,0.3]},{"embedding":[0.4,0.5,0.6]}]}`
		_, _ = w.Write([]byte(resp))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "test-key",
		AIEmbeddingModel:          "text-embedding-3-small",
		AIEmbeddingDimensions:     3,
		AIEmbeddingTimeoutSeconds: 10,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	vecs, model, err := p.EmbedBatch(context.Background(), []string{"hello", "world"})
	require.NoError(t, err)
	assert.Equal(t, "text-embedding-3-small", model)
	require.Len(t, vecs, 2)
	assert.Equal(t, []float32{0.1, 0.2, 0.3}, vecs[0])
	assert.Equal(t, []float32{0.4, 0.5, 0.6}, vecs[1])
}

func TestOpenAIProviderChunksBatchInOrder(t *testing.T) {
	var requests [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requests = append(requests, body.Input)
		data := make([]map[string]any, len(body.Input))
		for i, input := range body.Input {
			data[i] = map[string]any{"embedding": []float32{float32(len(input))}}
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
	}))
	defer srv.Close()
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
		AIEmbeddingMaxBatchItems: 2,
	}, srv.Client())

	vecs, model, err := p.EmbedBatch(context.Background(), []string{"a", "bb", "ccc", "dddd", "eeeee"})
	require.NoError(t, err)
	require.Equal(t, "m", model)
	require.Equal(t, [][]string{{"a", "bb"}, {"ccc", "dddd"}, {"eeeee"}}, requests)
	require.Equal(t, [][]float32{{1}, {2}, {3}, {4}, {5}}, vecs)
}

func TestOpenAIProviderMatchesResponseIndexes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}]}`)
	}))
	defer srv.Close()
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
	}, srv.Client())

	vectors, model, err := p.EmbedBatch(context.Background(), []string{"first", "second"})
	require.NoError(t, err)
	require.Equal(t, "m", model)
	require.Equal(t, [][]float32{{1}, {2}}, vectors)
}

func TestOpenAIProviderRejectsInvalidResponseIndexes(t *testing.T) {
	for name, response := range map[string]string{
		"missing":      `{"data":[{"index":0,"embedding":[1]},{"embedding":[2]}]}`,
		"duplicate":    `{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[2]}]}`,
		"out of range": `{"data":[{"index":0,"embedding":[1]},{"index":2,"embedding":[2]}]}`,
		"negative":     `{"data":[{"index":-1,"embedding":[1]},{"index":1,"embedding":[2]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, response)
			}))
			defer srv.Close()
			p := NewOpenAIEmbeddingProvider(&config.Config{
				AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
			}, srv.Client())

			vectors, model, err := p.EmbedBatch(context.Background(), []string{"first", "second"})
			require.Nil(t, vectors)
			require.Empty(t, model)
			require.Equal(t, "provider_response_invalid", embeddingcontract.ClassifyFailure(err).Code)
		})
	}
}

func TestOpenAIProviderRejectsLaterChunkWithoutPartialResult(t *testing.T) {
	for _, invalid := range []string{"http", "dimensions"} {
		t.Run(invalid, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if requests == 2 && invalid == "http" {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"code":"rate_limit"}}`)
					return
				}
				width := 1
				if requests == 2 {
					width = 2
				}
				var body struct {
					Input []string `json:"input"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				data := make([]map[string]any, len(body.Input))
				for i := range data {
					data[i] = map[string]any{"embedding": make([]float32, width)}
				}
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
			}))
			defer srv.Close()
			p := NewOpenAIEmbeddingProvider(&config.Config{
				AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
				AIEmbeddingMaxBatchItems: 2,
			}, srv.Client())

			vecs, model, err := p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
			require.Error(t, err)
			require.Nil(t, vecs)
			require.Empty(t, model)
			require.Equal(t, 2, requests)
		})
	}
}

type cancelOnCloseReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r *cancelOnCloseReader) Close() error {
	r.cancel()
	return nil
}

func TestOpenAIProviderChunkingPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var requests int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests > 1 {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: &cancelOnCloseReader{
				Reader: strings.NewReader(`{"data":[{"embedding":[1]}]}`),
				cancel: cancel,
			},
			Header: make(http.Header),
		}, nil
	})}
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: "http://embedding.test", AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
		AIEmbeddingMaxBatchItems: 1,
	}, client)
	vecs, model, err := p.EmbedBatch(ctx, []string{"first", "second"})
	require.Error(t, err)
	require.Nil(t, vecs)
	require.Empty(t, model)
}

func TestOpenAIProviderChunkingPreservesDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var requests int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests > 1 {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"embedding":[1]}]}`)),
			Header:     make(http.Header),
		}, nil
	})}
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: "http://embedding.test", AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1,
		AIEmbeddingMaxBatchItems: 1,
	}, client)
	vecs, model, err := p.EmbedBatch(ctx, []string{"first", "second"})
	require.Error(t, err)
	require.Nil(t, vecs)
	require.Empty(t, model)
	require.Equal(t, 2, requests)
}

func TestOpenAIProviderRecordsProviderUsageBeforeRejectingInvalidResult(t *testing.T) {
	rate := 1_000_000.0
	metrics := observability.NewPrometheusMetrics(observability.AIPricingResolverFunc(func(context.Context) (observability.AIPricing, error) {
		return observability.AIPricing{EmbeddingModel: "embedding-model", EmbeddingInputUSDPerMillionTokens: &rate}, nil
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"data":  []any{map[string]any{"embedding": []float32{0.1, 0.2}}},
			"usage": map[string]any{"prompt_tokens": 12},
		}))
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "embedding-model",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}, srv.Client())
	p.SetMetrics(metrics)
	ctx := observability.WithAIOperation(context.Background(), observability.AIOperationRecallEmbedding, 1)
	_, _, err := p.EmbedBatch(ctx, []string{"first", "second"})
	require.ErrorIs(t, err, embeddingcontract.ErrEmbeddingProvider)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recorder.Body.String()
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="embedding",kind="input",operation="recall_embedding",source="provider"} 12`)
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="embedding",kind="total",operation="recall_embedding",source="provider"} 12`)
	require.Contains(t, body, `densemem_usage_ai_provider_attempts_total{attribution="unattributed",component="embedding",credential_id="",model="embedding-model",operation="recall_embedding",outcome="error",profile_id="unknown",team_id="unknown"} 1`)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "densemem_ai_operation_cost_usd_total{") {
			continue
		}
		assert.Contains(t, line, `operation="recall_embedding"`)
		assert.Contains(t, line, `component="embedding"`)
		assert.Contains(t, line, `model="embedding-model"`)
		assert.True(t, strings.HasSuffix(line, " 12"), "cost line = %q; want 12 USD", line)
		return
	}
	t.Fatal("provider usage did not produce an AI operation cost sample")
}

func TestOpenAIProviderUsesTotalTokensWhenPromptTokensAreOmitted(t *testing.T) {
	rate := 1_000_000.0
	metrics := observability.NewPrometheusMetrics(observability.AIPricingResolverFunc(func(context.Context) (observability.AIPricing, error) {
		return observability.AIPricing{EmbeddingModel: "embedding-model", EmbeddingInputUSDPerMillionTokens: &rate}, nil
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"data":  []any{map[string]any{"embedding": []float32{0.1, 0.2}}},
			"usage": map[string]any{"total_tokens": 12},
		}))
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "embedding-model",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}, srv.Client())
	p.SetMetrics(metrics)
	ctx := observability.WithAIOperation(context.Background(), observability.AIOperationRecallEmbedding, 1)
	_, _, err := p.Embed(ctx, "total-only usage")
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recorder.Body.String()
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="embedding",kind="input",operation="recall_embedding",source="provider"} 12`)
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="embedding",kind="total",operation="recall_embedding",source="provider"} 12`)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "densemem_ai_operation_cost_usd_total{") {
			continue
		}
		assert.Contains(t, line, `operation="recall_embedding"`)
		assert.Contains(t, line, `component="embedding"`)
		assert.Contains(t, line, `model="embedding-model"`)
		assert.True(t, strings.HasSuffix(line, " 12"), "cost line = %q; want 12 USD", line)
		return
	}
	t.Fatal("total embedding tokens did not produce an AI operation cost sample")
}

func TestOpenAIProviderFeatureAttemptsCountEachRetriedHTTPCallOnce(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"server_error"}}`))
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"data":  []any{map[string]any{"embedding": []float32{0.1, 0.2}}},
			"usage": map[string]any{"prompt_tokens": 5},
		}))
	}))
	defer srv.Close()

	metrics := observability.NewPrometheusMetrics()
	provider := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2, AIEmbeddingTimeoutSeconds: 5,
	}, srv.Client())
	provider.SetMetrics(metrics)
	retry := NewRetryEmbeddingProviderWithKeyAndOptions(provider, newTestLogger(), "key", RetryEmbeddingOptions{
		MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond,
	})
	retry.SetMetrics(metrics)
	ctx := observability.WithAIOperation(context.Background(), observability.AIOperationSearchDocumentEmbedding, 1)
	_, _, err := retry.Embed(ctx, "text")
	require.NoError(t, err)
	require.EqualValues(t, 2, requests.Load())

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var embeddingRequests int
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if strings.HasPrefix(line, "densemem_embedding_requests_total{") {
			fields := strings.Fields(line)
			require.Len(t, fields, 2)
			count, err := strconv.Atoi(fields[1])
			require.NoError(t, err)
			embeddingRequests += count
		}
	}
	require.Equal(t, 2, embeddingRequests, "each retry must be counted once")
	require.Equal(t, 2, embeddingMetricTotal(t, metrics, "densemem_embedding_duration_seconds_count"))
	require.Zero(t, embeddingMetricTotal(t, metrics, "densemem_embedding_errors_total"))
	var attempts []string
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if strings.HasPrefix(line, "densemem_usage_ai_provider_attempts_total{") {
			attempts = append(attempts, line)
		}
	}
	require.Len(t, attempts, 2)
	require.Contains(t, strings.Join(attempts, "\n"), `outcome="error"`)
	require.Contains(t, strings.Join(attempts, "\n"), `outcome="ok"`)
	for _, line := range attempts {
		require.True(t, strings.HasSuffix(line, " 1"), "attempt counted more than once: %s", line)
	}
}

func TestRawEmbeddingMetricsCountChunksAndTerminalFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 2 {
			_, _ = writer.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = writer.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer server.Close()
	metrics := observability.NewPrometheusMetrics()
	provider := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: server.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model",
		AIEmbeddingDimensions: 2, AIEmbeddingMaxBatchItems: 1,
	}, server.Client())
	provider.SetMetrics(metrics)
	vectors, _, err := provider.EmbedBatch(context.Background(), []string{"first", "second"})
	require.Error(t, err)
	require.Nil(t, vectors)
	require.EqualValues(t, 2, requests.Load())
	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	requestsTotal, errorsTotal := 0, 0
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if strings.HasPrefix(line, "densemem_embedding_requests_total{") {
			value, parseErr := strconv.Atoi(fields[1])
			require.NoError(t, parseErr)
			requestsTotal += value
		}
		if strings.HasPrefix(line, "densemem_embedding_errors_total{") {
			value, parseErr := strconv.Atoi(fields[1])
			require.NoError(t, parseErr)
			errorsTotal += value
		}
	}
	require.Equal(t, 2, requestsTotal)
	require.Equal(t, 1, errorsTotal)
	require.Equal(t, 2, embeddingMetricTotal(t, metrics, "densemem_embedding_duration_seconds_count"))
}

func TestRawEmbeddingDeadlineWhileWaitingForCapacityIsRecorded(t *testing.T) {
	metrics := observability.NewPrometheusMetrics()
	provider := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: "http://127.0.0.1", AIAPIKey: "key", AIEmbeddingModel: "embedding-model",
		AIEmbeddingDimensions: 2, AIEmbeddingMaxConcurrency: 1,
	}, nil)
	provider.SetMetrics(metrics)
	provider.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _, err := provider.EmbedBatch(ctx, []string{"waiting"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, recorder.Body.String(), `densemem_embedding_requests_total{`)
	require.Contains(t, recorder.Body.String(), `densemem_embedding_errors_total{`)
	require.Contains(t, recorder.Body.String(), `code="timeout"`)
	require.NotContains(t, recorder.Body.String(), `densemem_usage_ai_provider_attempts_total{`)
	require.Equal(t, 1, embeddingMetricTotal(t, metrics, "densemem_embedding_requests_total"))
	require.Equal(t, 1, embeddingMetricTotal(t, metrics, "densemem_embedding_duration_seconds_count"))
	require.Equal(t, 1, embeddingMetricTotal(t, metrics, "densemem_embedding_errors_total"))
}

func TestRawEmbeddingSuccessAndCallerCancellationMetrics(t *testing.T) {
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		dispatches.Add(1)
		_, _ = writer.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer server.Close()
	metrics := observability.NewPrometheusMetrics()
	provider := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: server.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model",
		AIEmbeddingDimensions: 2, AIEmbeddingMaxConcurrency: 1,
	}, server.Client())
	provider.SetMetrics(metrics)
	_, _, err := provider.Embed(context.Background(), "success")
	require.NoError(t, err)
	require.EqualValues(t, 1, dispatches.Load())
	require.Equal(t, 1, embeddingMetricTotal(t, metrics, "densemem_embedding_requests_total"))
	require.Equal(t, 1, embeddingMetricTotal(t, metrics, "densemem_embedding_duration_seconds_count"))
	require.Zero(t, embeddingMetricTotal(t, metrics, "densemem_embedding_errors_total"))

	provider.sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = provider.Embed(ctx, "cancelled while waiting")
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 1, dispatches.Load())
	require.Equal(t, 2, embeddingMetricTotal(t, metrics, "densemem_embedding_requests_total"))
	require.Equal(t, 2, embeddingMetricTotal(t, metrics, "densemem_embedding_duration_seconds_count"))
	require.Zero(t, embeddingMetricTotal(t, metrics, "densemem_embedding_errors_total"))
}

func TestOpenAIProviderMarksMalformedSuccessfulResponseUnpriced(t *testing.T) {
	metrics := observability.NewPrometheusMetrics()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "embedding-model",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}, srv.Client())
	p.SetMetrics(metrics)
	ctx := observability.WithAIOperation(context.Background(), observability.AIOperationRecallEmbedding, 1)
	_, _, err := p.Embed(ctx, "malformed response")
	require.ErrorIs(t, err, embeddingcontract.ErrEmbeddingProvider)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if strings.HasPrefix(line, "densemem_ai_operation_unpriced_total{") &&
			strings.Contains(line, "operation=\"recall_embedding\"") &&
			strings.Contains(line, "component=\"embedding\"") &&
			strings.Contains(line, "model=\"embedding-model\"") &&
			strings.Contains(line, "reason=\"missing_usage\"") {
			assert.True(t, strings.HasSuffix(line, " 1"), "unpriced line = %q; want one missing-usage observation", line)
			return
		}
	}
	t.Fatal("malformed successful provider response did not produce an unpriced observation")
}

func TestOpenAIProviderDoesNotMarkMalformedProviderErrorUnpriced(t *testing.T) {
	metrics := observability.NewPrometheusMetrics()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("{"))
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "embedding-model",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}, srv.Client())
	p.SetMetrics(metrics)
	ctx := observability.WithAIOperation(context.Background(), observability.AIOperationRecallEmbedding, 1)
	_, _, err := p.Embed(ctx, "malformed provider error")
	require.Error(t, err)
	require.Contains(t, err.Error(), "status=429")

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if strings.HasPrefix(line, "densemem_ai_operation_unpriced_total{") &&
			strings.Contains(line, `operation="recall_embedding"`) &&
			strings.Contains(line, `component="embedding"`) &&
			strings.Contains(line, `model="embedding-model"`) &&
			strings.Contains(line, `reason="missing_usage"`) {
			t.Fatalf("HTTP 429 response must not produce a missing-usage observation: %s", line)
		}
	}
}

func TestOpenAIProvider_Non200Response(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid API key"}}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "bad-key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	_, _, err := p.Embed(context.Background(), "test")
	require.Error(t, err)
	var httpErr *embeddingcontract.ProviderHTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, 401, httpErr.Status)
	assert.Equal(t, "provider returned status 401", httpErr.Message)
	assert.NotContains(t, err.Error(), "Invalid API key")
}

func TestOpenAIProvider_NonJSONServerErrorIsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2.5")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`upstream unavailable`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	_, _, err := p.Embed(context.Background(), "test")
	require.Error(t, err)
	var httpErr *embeddingcontract.ProviderHTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusBadGateway, httpErr.Status)
	assert.Equal(t, nonJSONProviderErrorMessage, httpErr.Message)
	assert.NotContains(t, err.Error(), "upstream unavailable")
	assert.Equal(t, 2500*time.Millisecond, httpErr.RetryAfter)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOpenAIProviderErrorHelpersBoundProviderMetadata(t *testing.T) {
	if got := providerErrorCode(nil); got != "" {
		t.Fatalf("providerErrorCode(nil) = %q", got)
	}
	if got := providerErrorType(nil); got != "" {
		t.Fatalf("providerErrorType(nil) = %q", got)
	}
	value := openAIProviderError{Code: " quota ", Type: "type"}
	if got := providerErrorCode(&value); got != "quota" {
		t.Fatalf("providerErrorCode = %q", got)
	}
	if got := providerErrorType(&value); got != "type" {
		t.Fatalf("providerErrorType = %q", got)
	}
	if got := retryAfterDuration(""); got != 0 {
		t.Fatalf("retryAfterDuration(empty) = %s", got)
	}
	if got := retryAfterDuration("2.5"); got != 2500*time.Millisecond {
		t.Fatalf("retryAfterDuration(seconds) = %s", got)
	}
	if got := retryAfterDuration("invalid"); got != 0 {
		t.Fatalf("retryAfterDuration(invalid) = %s", got)
	}
}

func TestOpenAIProviderRejectsDimensionMismatchAfterFirstEmbedding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0]},{"embedding":[1]}],"model":"test-model"}`))
	}))
	defer srv.Close()
	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "test-model", AIEmbeddingDimensions: 2,
	}, srv.Client())

	_, _, err := p.EmbedBatch(context.Background(), []string{"first", "second"})
	require.Error(t, err)
	metadata := embeddingcontract.ClassifyFailure(err)
	assert.Equal(t, "provider_action_required", metadata.Class)
	assert.Equal(t, "provider_response_invalid", metadata.Code)
}

func TestOpenAIProviderParsesAllowlistedFailureCodeAndTypeWithoutMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"billing secret detail","code":"insufficient_quota","type":"insufficient_quota","unknown":"discard"}}`))
	}))
	defer srv.Close()

	p := NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: srv.URL, AIAPIKey: "key", AIEmbeddingModel: "m", AIEmbeddingDimensions: 2,
	}, srv.Client())
	_, _, err := p.Embed(context.Background(), "test")
	var httpErr *embeddingcontract.ProviderHTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, "insufficient_quota", httpErr.Code)
	assert.Equal(t, "insufficient_quota", httpErr.Type)
	assert.NotContains(t, err.Error(), "billing secret detail")
	metadata := embeddingcontract.ClassifyFailure(err)
	assert.Equal(t, "provider_action_required", metadata.Class)
	assert.Equal(t, "provider_quota_exhausted", metadata.Code)
}

func TestOpenAIProvider_WrongDimensions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return embedding with wrong dimensions
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3,0.4]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2, // Config says 2, but server returns 4
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	_, _, err := p.Embed(context.Background(), "test")
	require.Error(t, err)
	assert.ErrorIs(t, err, embeddingcontract.ErrEmbeddingProvider)
	assert.Contains(t, err.Error(), "expected 2 dimensions, got 4")
}

func TestOpenAIProvider_WrongNumberOfEmbeddings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return fewer embeddings than requested
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	_, _, err := p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
	require.Error(t, err)
	assert.ErrorIs(t, err, embeddingcontract.ErrEmbeddingProvider)
	assert.Contains(t, err.Error(), "expected 3 embeddings, got 1")
}

func TestOpenAIProvider_IsAvailable(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		key        string
		model      string
		dimensions int
		want       bool
	}{
		{
			name:       "all configured",
			url:        "https://api.example.com",
			key:        "key",
			model:      "model",
			dimensions: 1536,
			want:       true,
		},
		{
			name:       "missing URL",
			url:        "",
			key:        "key",
			model:      "model",
			dimensions: 1536,
			want:       false,
		},
		{
			name:       "missing key",
			url:        "https://api.example.com",
			key:        "",
			model:      "model",
			dimensions: 1536,
			want:       false,
		},
		{
			name:       "missing model",
			url:        "https://api.example.com",
			key:        "key",
			model:      "",
			dimensions: 1536,
			want:       false,
		},
		{
			name:       "zero dimensions",
			url:        "https://api.example.com",
			key:        "key",
			model:      "model",
			dimensions: 0,
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				AIAPIURL:                  tt.url,
				AIAPIKey:                  tt.key,
				AIEmbeddingModel:          tt.model,
				AIEmbeddingDimensions:     tt.dimensions,
				AIEmbeddingTimeoutSeconds: 5,
			}
			p := NewOpenAIEmbeddingProvider(cfg, nil)
			assert.Equal(t, tt.want, p.IsAvailable())
		})
	}
}

func TestOpenAIProvider_ModelNameAndDimensions(t *testing.T) {
	cfg := &config.Config{
		AIAPIURL:                  "https://api.example.com",
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "text-embedding-3-small",
		AIEmbeddingDimensions:     1536,
		AIEmbeddingTimeoutSeconds: 30,
	}
	p := NewOpenAIEmbeddingProvider(cfg, nil)

	assert.Equal(t, "text-embedding-3-small", p.ModelName())
	assert.Equal(t, 1536, p.Dimensions())
}

func TestOpenAIProvider_DefaultTimeout(t *testing.T) {
	cfg := &config.Config{
		AIAPIURL:                  "https://api.example.com",
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 0, // Zero timeout should default to 30s
	}
	p := NewOpenAIEmbeddingProvider(cfg, nil)

	assert.Equal(t, 30*time.Second, p.timeout)
}

func TestOpenAIProvider_NilHTTPClient(t *testing.T) {
	cfg := &config.Config{
		AIAPIURL:                  "https://api.example.com",
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 10,
	}
	p := NewOpenAIEmbeddingProvider(cfg, nil)

	assert.NotNil(t, p.httpClient)
}

func TestOpenAIProvider_TrailingSlashInURL(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL + "/", // Trailing slash
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     1,
		AIEmbeddingTimeoutSeconds: 5,
	}
	p := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	_, _, err := p.Embed(context.Background(), "test")
	require.NoError(t, err)
	assert.Equal(t, "/embeddings", gotURL)
}

func TestOpenAIProvider_ImplementsInterface(t *testing.T) {
	// Compile-time assertion that OpenAIEmbeddingProvider implements embeddingcontract.EmbeddingProviderInterface
	var _ embeddingcontract.EmbeddingProviderInterface = (*OpenAIEmbeddingProvider)(nil)
	assert.True(t, true, "compile-time interface assertion passed")
}

func TestOpenAIProvider_EmbedBatchCapsConcurrentRequests(t *testing.T) {
	var active atomic.Int64
	var maximum atomic.Int64
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		defer active.Add(-1)
		for {
			observed := maximum.Load()
			if current <= observed || maximum.CompareAndSwap(observed, current) {
				break
			}
		}
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
		AIEmbeddingMaxConcurrency: 2,
	}
	provider := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	errs := make(chan error, 3)
	var calls sync.WaitGroup
	for range 3 {
		calls.Add(1)
		go func() {
			defer calls.Done()
			_, _, err := provider.EmbedBatch(context.Background(), []string{"text"})
			errs <- err
		}()
	}

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for requests to enter the provider")
		}
	}
	select {
	case <-started:
		t.Fatal("third request entered before a provider slot was released")
	case <-time.After(100 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })
	calls.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int64(2), maximum.Load())
}

func TestOpenAIProvider_EmbedBatchWaitHonorsContextCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		AIAPIURL:                  srv.URL,
		AIAPIKey:                  "key",
		AIEmbeddingModel:          "m",
		AIEmbeddingDimensions:     2,
		AIEmbeddingTimeoutSeconds: 5,
		AIEmbeddingMaxConcurrency: 1,
	}
	provider := NewOpenAIEmbeddingProvider(cfg, srv.Client())

	firstDone := make(chan error, 1)
	go func() {
		_, _, err := provider.EmbedBatch(context.Background(), []string{"first"})
		firstDone <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the first request")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := provider.EmbedBatch(ctx, []string{"second"})
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, embeddingcontract.ErrEmbeddingTimeout)

	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-firstDone)
}

func TestOpenAIProvider_OmitDimensions(t *testing.T) {
	for _, omit := range []bool{false, true} {
		for _, wrongWidth := range []bool{false, true} {
			t.Run(strconv.FormatBool(omit)+"/wrongWidth="+strconv.FormatBool(wrongWidth), func(t *testing.T) {
				calls := 0
				recorder := &embeddingExchangeRecorder{}
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					require.Equal(t, "/v1/embeddings", req.URL.Path)
					var body map[string]json.RawMessage
					require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
					dimensions, present := body["dimensions"]
					require.Equal(t, !omit, present)
					if present {
						require.JSONEq(t, "2", string(dimensions))
					}
					require.JSONEq(t, `"native-model"`, string(body["model"]))
					var inputs []string
					require.NoError(t, json.Unmarshal(body["input"], &inputs))
					data := make([]map[string]any, len(inputs))
					for i := range inputs {
						vector := []float32{float32(calls), float32(i)}
						if wrongWidth {
							vector = vector[:1]
						}
						data[len(inputs)-1-i] = map[string]any{"index": i, "embedding": vector}
					}
					response, err := json.Marshal(map[string]any{"data": data})
					require.NoError(t, err)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(response)))}, nil
				})}
				cfg := &config.Config{AIAPIURL: "http://embedding.test/v1", AIAPIKey: "fixture-key", AIEmbeddingModel: "native-model", AIEmbeddingDimensions: 2, AIEmbeddingOmitDimensions: omit, AIEmbeddingMaxBatchItems: 2}
				provider := NewOpenAIEmbeddingProvider(cfg, client)
				ctx := modelprovider.WithExchangeRecorder(context.Background(), recorder)
				vector, model, err := provider.Embed(ctx, "single")
				if wrongWidth {
					require.Error(t, err)
					require.Nil(t, vector)
					require.Empty(t, model)
					require.Equal(t, "provider_response_invalid", embeddingcontract.ClassifyFailure(err).Code)
				} else {
					require.NoError(t, err)
					require.Equal(t, []float32{1, 0}, vector)
					require.Equal(t, "native-model", model)
				}
				vectors, _, err := provider.EmbedBatch(ctx, []string{"first", "second", "third"})
				if wrongWidth {
					require.Error(t, err)
					require.Nil(t, vectors)
				} else {
					require.NoError(t, err)
					require.Equal(t, [][]float32{{2, 0}, {2, 1}, {3, 0}}, vectors)
					require.Equal(t, 3, calls)
				}
				require.Equal(t, 2, provider.Dimensions())
				require.Equal(t, "native-model", provider.ModelName())
				require.NotEmpty(t, recorder.exchanges)
				for _, exchange := range recorder.exchanges {
					require.Equal(t, http.StatusOK, exchange.StatusCode)
					require.NotContains(t, string(exchange.RequestBody), "fixture-key")
					var body map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(exchange.RequestBody, &body))
					_, present := body["dimensions"]
					require.Equal(t, !omit, present)
					var projection struct {
						Data []struct {
							Dimensions int `json:"embedding_dimensions"`
						} `json:"data"`
					}
					require.NoError(t, json.Unmarshal(exchange.ResponseBodyProjection, &projection))
					require.NotEmpty(t, projection.Data)
					for _, item := range projection.Data {
						expectedWidth := 2
						if wrongWidth {
							expectedWidth = 1
						}
						require.Equal(t, expectedWidth, item.Dimensions)
					}
				}
			})
		}
	}
}

func TestOpenAIProvider_FixedWidthEndpoint(t *testing.T) {
	for _, omit := range []bool{false, true} {
		t.Run(strconv.FormatBool(omit), func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body map[string]json.RawMessage
				require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
				status, response := http.StatusOK, `{"data":[{"index":0,"embedding":[0.25,0.5]}]}`
				if _, present := body["dimensions"]; present {
					status, response = http.StatusBadRequest, `{"error":{"code":"invalid_request_error","type":"invalid_request_error"}}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
			})}
			provider := NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: "http://embedding.test/v1", AIAPIKey: "fixture", AIEmbeddingModel: "native-model", AIEmbeddingDimensions: 2, AIEmbeddingOmitDimensions: omit}, client)
			recorder := observability.NewProviderExchangeRecorder(observability.NewCredentialProtector("fixture"))
			vector, _, err := provider.Embed(modelprovider.WithExchangeRecorder(context.Background(), recorder), "native text")
			if omit {
				require.NoError(t, err)
				require.Equal(t, []float32{0.25, 0.5}, vector)
			} else {
				require.Error(t, err)
				require.Nil(t, vector)
				require.Equal(t, "provider_contract_rejected", embeddingcontract.ClassifyFailure(err).Code)
			}
			exchanges := recorder.Snapshot()
			require.Len(t, exchanges, 1)
			exchange := exchanges[0]
			require.Equal(t, "embedding", exchange.Component)
			require.Equal(t, "native-model", exchange.Model)
			require.NotContains(t, string(exchange.RequestBody), `"fixture"`)
			var captured map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(exchange.RequestBody, &captured))
			require.NotContains(t, captured, "authorization")
			require.NotContains(t, captured, "api_key")
			require.JSONEq(t, `["native text"]`, string(captured["input"]))
			if omit {
				require.Equal(t, http.StatusOK, exchange.StatusCode)
				require.NotContains(t, captured, "dimensions")
				require.JSONEq(t, `{"data":[{"index":0,"embedding":[0.25,0.5]}]}`, string(exchange.ResponseBody))
			} else {
				require.Equal(t, http.StatusBadRequest, exchange.StatusCode)
				require.JSONEq(t, "2", string(captured["dimensions"]))
				require.JSONEq(t, `{"error":{"code":"invalid_request_error","type":"invalid_request_error"}}`, string(exchange.ResponseBody))
			}
		})
	}
}

func TestMCPStageTimingCapacityDeadlineAndRetry(t *testing.T) {
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) { testMCPStageRetry(t, mode) })
	}
}
func testMCPStageRetry(t *testing.T, mode string) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer server.Close()
	p := NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2, AIEmbeddingMaxConcurrency: 1}, server.Client())
	metrics := observability.NewPrometheusMetrics()
	observer := observability.NewMCPObserver([]string{"recall_memory"}, metrics, nil)
	p.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	ctx, call := observer.Start(ctx, "recall_memory", time.Now(), nil)
	_, _, err := p.Embed(ctx, "waiting")
	call.Finish(ctx, time.Now(), "cancelled")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, requests.Load())
	<-p.sem
	ctx, call = observer.Start(t.Context(), "recall_memory", time.Now(), nil)
	retry := NewRetryEmbeddingProvider(p, nil)
	if mode == "batch" {
		_, _, err = retry.EmbedBatch(ctx, []string{"retry"})
	} else {
		_, _, err = retry.Embed(ctx, "retry")
	}
	call.Finish(ctx, time.Now(), "success")
	require.NoError(t, err)
	require.EqualValues(t, 2, requests.Load())
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, pair := range [][2]string{{"deadline_exceeded", "provider_wait"}, {"error", "provider_attempt"}, {"success", "backoff"}, {"success", "provider_attempt"}} {
		require.Contains(t, w.Body.String(), `densemem_mcp_stage_duration_seconds_count{outcome="`+pair[0]+`",stage="`+pair[1]+`",tool="recall_memory"} 1`+"\n")
	}
}

func TestRecallHopEmbeddingRechecksAfterQueueAndOnRetry(t *testing.T) {
	var reached, admissions int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reached++
		return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unavailable"}}`)), Request: r}, nil
	})}
	cfg := &config.Config{AIAPIURL: "https://fixture.invalid/v1", AIAPIKey: "fixture", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1}
	raw := NewOpenAIEmbeddingProvider(cfg, client)
	provider := NewRetryEmbeddingProviderWithKeyAndOptions(raw, nil, "", RetryEmbeddingOptions{MaxRetries: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond})
	denied := errors.New("live read no longer available")
	ctx := modelprovider.WithAdmissionCallback(t.Context(), func(context.Context) error {
		admissions++
		if admissions > 1 {
			return denied
		}
		return nil
	})
	_, _, err := provider.Embed(ctx, "authorized fixture")
	require.ErrorIs(t, err, denied)
	require.Equal(t, 2, admissions)
	require.Equal(t, 1, reached)
}

func TestHeadingUnitEmbeddingUsage(t *testing.T) {
	var admissions int
	var observed []int64
	ctx := modelprovider.WithAdmissionCallback(t.Context(), func(context.Context) error { admissions++; return nil })
	ctx = modelprovider.WithEmbeddingUsage(ctx, func(_ context.Context, n int64) error { observed = append(observed, n); return nil })
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		usage := []string{`null`, `{"total_tokens":11}`, `{"prompt_tokens":7,"total_tokens":9}`, `{}`}[admissions-1]
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: r, Body: io.NopCloser(strings.NewReader(`{"data":[{"index":0,"embedding":[1]}],"model":"m","usage":` + usage + `}`))}, nil
	})}
	provider := NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: "https://fixture.invalid/v1", AIAPIKey: "fixture", AIEmbeddingModel: "m", AIEmbeddingDimensions: 1}, client)
	for range 4 {
		_, _, err := provider.Embed(ctx, "fixture")
		require.NoError(t, err)
	}
	require.Equal(t, []int64{11, 7}, observed)
}
