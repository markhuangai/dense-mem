package decisionprovider

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func TestDecisionCacheWriteBreakdown(t *testing.T) {
	const writes = `"cache_write_tokens":10`
	const valid = writes + `,"cache_write_tokens_details":{"ttl_30m_tokens":10,"ttl_12h_tokens":0}`
	with := func(value string) string { return strings.Replace(openAIAnswers, writes, value, 1) }
	for name, body := range map[string]string{
		"legacy":   openAIAnswers,
		"zero":     with(valid),
		"split":    with(writes + `,"cache_write_tokens_details":{"ttl_30m_tokens":4,"ttl_12h_tokens":6}`),
		"no reads": strings.Replace(with(valid), `"cached_tokens":20,`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			result, logs, calls, err := recordedDecision(t, "openai", http.StatusOK, body)
			require.NoError(t, err)
			require.Equal(t, int32(1), calls)
			require.Len(t, result.Answers, 3)
			require.Len(t, result.Receipts, 1)
			require.Equal(t, 10, result.Receipts[0].Usage.CacheWriteTokens)
			require.Equal(t, 100, result.Receipts[0].Usage.InputTokens)
			require.NotContains(t, logs, "decision.validation.regenerate")
		})
	}
	for name, body := range map[string]string{
		"null":              with(writes + `,"cache_write_tokens_details":null`),
		"missing aggregate": with(`"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":0}`),
		"missing counter":   with(strings.Replace(valid, `,"ttl_12h_tokens":0`, "", 1)),
		"null counter":      with(strings.Replace(valid, ":0", ":null", 1)),
		"extra":             with(strings.Replace(valid, "}", `,"extra":0}`, 1)),
		"duplicate":         with(strings.Replace(valid, "}", `,"ttl_12h_tokens":0}`, 1)),
		"case":              with(strings.Replace(valid, "ttl_", "TTL_", 1)),
		"case parent":       with(strings.Replace(valid, "cache_write_tokens_details", "CACHE_WRITE_TOKENS_DETAILS", 1)),
		"fraction":          with(strings.Replace(valid, ":0", ":0.1", 1)),
		"negative":          with(writes + `,"cache_write_tokens_details":{"ttl_30m_tokens":11,"ttl_12h_tokens":-1}`),
		"overflow":          with(strings.Replace(valid, ":0", ":18446744073709551616", 1)),
		"bad sum":           with(strings.Replace(valid, ":0", ":1", 1)),
		"incomplete usage":  strings.Replace(with(strings.Replace(valid, ":0", ":1", 1)), `"output_tokens":0,`, "", 1),
		"invalid answer":    strings.Replace(with(valid), `"probability":0.001`, `"probability":0.001,"confidence":1`, 1),
		"jev":               strings.Replace(typeSafeAnswers, `"input_tokens":100`, `"input_tokens":100,"input_tokens_details":{`+valid+`}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			vendor := "openai"
			if name == "jev" {
				vendor = "typesafe"
			}
			result, logs, calls, err := recordedDecision(t, vendor, http.StatusOK, body)
			require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
			require.Equal(t, int32(2), calls)
			require.Empty(t, result.Answers)
			require.Contains(t, logs, "decision.validation.discrepancy")
			require.Contains(t, logs, "decision.validation.regenerate")
			if name == "bad sum" {
				require.Contains(t, logs, "cache_write_tokens_details must partition cache_write_tokens")
			}
		})
	}
}

func recordedDecision(t *testing.T, vendor string, status int, body string) (modelprovider.DecisionResult, string, int32, error) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	var logs bytes.Buffer
	result, err := fixtureProvider(t, vendor, server.URL, &logs).Decide(t.Context(), fixtureRequest())
	return result, logs.String(), calls.Load(), err
}
