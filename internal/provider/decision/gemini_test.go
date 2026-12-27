package decisionprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

const geminiAnswers = `{"answers":{"safe":{"type":"noul","noul":0.004,"confidence":0.996},"position":{"type":"choice","choice":"a","confidence":0.95,"probabilities":{"a":0.95,"b":0.05}},"relevance":{"type":"score","score":0.9,"confidence":0.7,"probabilities":{"0":0.1,"1":0.9},"legend":{"0":"unrelated: No bearing on the query.","1":"direct: Directly answers the query."}}}}`
const geminiCounts = `"total_input_tokens":152,"total_output_tokens":0,"total_tokens":152,"initial_input_tokens":152,"input_tokens_by_modality":[{"modality":"text","tokens":152}]`

func geminiWithUsage(fields string) string {
	return strings.TrimSuffix(geminiAnswers, "}") + `,"usage":{` + fields + `}}`
}

func TestDecisionGeminiProtocol(t *testing.T) {
	for _, model := range []string{"gemini-decision-1", "gemini-decision-2"} {
		t.Run(model, func(t *testing.T) {
			response := geminiWithUsage(geminiCounts)
			if model == "gemini-decision-1" {
				response = strings.NewReplacer("0.004", "0.01", "0.996", "0.99", "0.7", "0.9").Replace(response)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RequestURI() != "/v1beta/decisions" || r.Header.Get("x-goog-api-key") != "private-decision-fixture-key" || r.Header.Get("Authorization") != "" || r.Header.Get("TypeSafe-Danger-Zone-Long-Context") != "" {
					t.Error("wrong Google URL or credential isolation")
				}
				var payload struct {
					Model     string `json:"model"`
					Input     string `json:"input"`
					Questions map[string]struct {
						Type         string          `json:"type"`
						Instructions string          `json:"instructions"`
						Criteria     json.RawMessage `json:"criteria"`
					} `json:"questions"`
				}
				d := json.NewDecoder(r.Body)
				d.DisallowUnknownFields()
				if err := d.Decode(&payload); err != nil || payload.Model != model || payload.Input != `{"evidence-1":{"text":"Admitted exact evidence"}}` ||
					len(payload.Questions) != 3 || payload.Questions["safe"].Type != "noul" || payload.Questions["safe"].Criteria != nil ||
					!strings.Contains(payload.Questions["safe"].Instructions, `group "evidence-1"`) ||
					string(payload.Questions["position"].Criteria) != `{"a":"Position A","b":"Position B"}` ||
					string(payload.Questions["relevance"].Criteria) != `["unrelated: No bearing on the query.","direct: Directly answers the query."]` {
					t.Error("invalid Gemini decision request")
				}
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()
			var logs bytes.Buffer
			p := fixtureProvider(t, "gemini", server.URL, &logs)
			p.config.Model = model
			request := fixtureRequest()
			result, err := p.Decide(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, modelprovider.ValidateDecisionResult(request, result))
			require.Len(t, result.Receipts, 1)
			receipt := result.Receipts[0]
			require.Equal(t, model, receipt.RequestedModel)
			require.Empty(t, receipt.Model)
			require.Equal(t, &modelprovider.DecisionUsage{InputTokens: 152}, receipt.Usage)
			require.Contains(t, logs.String(), `"resolved_model_available":false`)
			require.NotContains(t, logs.String(), p.config.APIKey)
			if model == "gemini-decision-2" {
				require.Equal(t, 0.004, *result.Answers["safe"].Probability)
				require.Equal(t, 0.996, *result.Answers["safe"].Confidence)
			}
		})
	}
}

func TestDecisionGeminiModelCalibration(t *testing.T) {
	req := fixtureRequest()
	questions := req.Groups[0].Questions
	questions[2].Levels = []modelprovider.DecisionLevel{{Label: "Low"}, {Label: "Medium"}, {Label: "High"}}
	body := strings.Split(geminiAnswers, `"relevance":`)[0] + `"relevance":{"type":"score","score":1.8,"confidence":0.67,"probabilities":{"0":0.02,"1":0.16,"2":0.82},"legend":{"0":"Low","1":"Medium","2":"High"}}}}`
	result, _, usage, err := (codec{predicateConfidence: true, stringInput: true, envelope: decodeGeminiEnvelope}).decodeResponse("gemini-decision-2", []byte(body), questions)
	require.NoError(t, err)
	require.Nil(t, usage)
	require.Equal(t, 1.8, *result.Answers["relevance"].Score)
	require.Equal(t, 0.67, *result.Answers["relevance"].Confidence)
	for _, change := range []string{
		body,
		strings.NewReplacer("0.004", "0.01", "0.996", "0.99").Replace(body),
		strings.Replace(body, "0.67", "0.82", 1),
	} {
		_, _, _, err = (codec{predicateConfidence: true, stringInput: true, envelope: decodeGeminiEnvelope}).decodeResponse("gemini-decision-1", []byte(change), questions)
		require.Error(t, err)
	}
	for _, change := range []string{
		strings.NewReplacer("0.004", "0", "0.996", "1").Replace(body),
		strings.NewReplacer("0.004", "1", "0.996", "1").Replace(body),
		strings.NewReplacer("0.95", "0.5", "0.05", "0.5").Replace(body),
	} {
		_, _, _, err = (codec{predicateConfidence: true, stringInput: true, envelope: decodeGeminiEnvelope}).decodeResponse("gemini-decision-2", []byte(change), questions)
		require.NoError(t, err)
	}
}

func TestDecisionGeminiMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"absent confidence":         strings.Replace(geminiAnswers, `,"confidence":0.996`, "", 1),
		"probability as confidence": strings.Replace(geminiAnswers, "0.996", "0.004", 1),
		"choice confidence":         strings.Replace(geminiAnswers, "0.95", "0.5", 1),
		"wrong winner":              strings.Replace(geminiAnswers, `"choice":"a"`, `"choice":"b"`, 1),
		"bad score":                 strings.Replace(geminiAnswers, `"score":0.9`, `"score":0.8`, 1),
		"legend":                    strings.Replace(geminiAnswers, "unrelated", "unknown", 1),
		"unknown name":              strings.Replace(geminiAnswers, "safe", "other", 1),
		"duplicate":                 strings.Replace(geminiAnswers, `"safe":`, `"safe":{},"safe":`, 1),
		"missing":                   `{"answers":{}}`,
		"wrong type":                strings.Replace(geminiAnswers, "noul", "predicate", 1),
		"null":                      strings.Replace(geminiAnswers, "0.004", "null", 1),
		"extra":                     strings.Replace(geminiAnswers, `"safe":{`, `"safe":{"extra":1,`, 1),
		"blocked with answers":      strings.Replace(geminiAnswers, `"answers":`, `"prompt_feedback":{"block_reason":"safety"},"answers":`, 1),
		"wrong modality":            geminiWithUsage(strings.Replace(geminiCounts, "text", "image", 1)),
		"bad modality sum":          geminiWithUsage(strings.Replace(geminiCounts, `"tokens":152`, `"tokens":1`, 1)),
		"bad total":                 geminiWithUsage(strings.Replace(geminiCounts, `"total_tokens":152`, `"total_tokens":153`, 1)),
		"bad initial":               geminiWithUsage(strings.Replace(geminiCounts, `"initial_input_tokens":152`, `"initial_input_tokens":153`, 1)),
		"missing output":            geminiWithUsage(`"total_input_tokens":152`),
		"output":                    geminiWithUsage(`"total_input_tokens":152,"total_output_tokens":1`),
		"negative":                  geminiWithUsage(`"total_input_tokens":-1,"total_output_tokens":0`),
		"cache":                     geminiWithUsage(geminiCounts + `,"total_cached_tokens":1`),
		"thought":                   geminiWithUsage(geminiCounts + `,"total_thought_tokens":1`),
		"tools":                     geminiWithUsage(geminiCounts + `,"total_tool_use_tokens":1`),
		"foreign":                   geminiWithUsage(geminiCounts + `,"other":0`),
	} {
		t.Run(name, func(t *testing.T) {
			result, _, calls, err := recordedDecision(t, "gemini", 200, body)
			require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
			require.Empty(t, result.Answers)
			require.Equal(t, int32(2), calls)
		})
	}
}

func TestDecisionGeminiFailures(t *testing.T) {
	for _, code := range []string{"safety", "prohibited_content", "blocklist", "image_safety", "content_blocked", "feedback"} {
		status, body := 400, `{"error":{"code":"`+code+`","message":"vendor text"}}`
		if code == "feedback" {
			status, body = 200, `{"answers":{},"prompt_feedback":{"block_reason":"other","block_reason_message":"vendor text"}}`
		}
		result, logs, calls, err := recordedDecision(t, "gemini", status, body)
		var failure *modelprovider.ProviderError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "refusal", failure.FailureClass)
		require.Equal(t, int32(1), calls)
		require.Empty(t, result.Answers)
		require.NotContains(t, err.Error(), "vendor text")
		require.Contains(t, logs, "decision.refused")
	}
	for _, status := range []int{400, 401, 429, 503} {
		result, logs, calls, err := recordedDecision(t, "gemini", status, `{"error":{"code":"bad_request"}}`)
		require.Error(t, err)
		require.Empty(t, result.Answers)
		require.Equal(t, int32(1), calls)
		require.NotContains(t, logs, "decision.refused")
	}
	result, logs, calls, err := recordedDecision(t, "gemini", 200, geminiWithUsage(`"total_input_tokens":32001,"total_output_tokens":0`))
	require.Error(t, err)
	require.Equal(t, int32(1), calls)
	require.Empty(t, result.Answers)
	require.Contains(t, logs, "reported_context_limit")
}

func TestDecisionGeminiQuestionKeys(t *testing.T) {
	for _, name := range []string{"security_0_1", "e1_p2", "item_22_match_12", "evidence_49", "parent_1", "equivalent_2", strings.Repeat("x", 64)} {
		require.NoError(t, validateGeminiQuestion(modelprovider.DecisionQuestion{Name: name}))
	}
	p := fixtureProvider(t, "gemini", "http://fixture.invalid", new(bytes.Buffer))
	for _, key := range []string{"invalid.name", strings.Repeat("a", 65), "日本語"} {
		request := fixtureRequest()
		request.Groups[0].Questions[0].Name = key
		result, err := p.Decide(t.Context(), request)
		require.Error(t, err)
		require.Empty(t, result.Receipts)
	}
	for _, key := range []string{" a", "a ", "a\nb", "a\u00a0b", strings.Repeat("a", 129)} {
		request := fixtureRequest()
		request.Groups[0].Questions[1].Choices[0].Value = key
		result, err := p.Decide(t.Context(), request)
		require.Error(t, err)
		require.Empty(t, result.Receipts)
	}
}

func TestDecisionGeminiDeadlineAndFiltering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer server.Close()
	var logs bytes.Buffer
	p := fixtureProvider(t, "gemini", server.URL, &logs)
	p.logger = observability.NewWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, err := p.Decide(ctx, fixtureRequest())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, logs.String(), "decision.task.completed")
	require.NotContains(t, logs.String(), "decision.exchange.payload")
}

func TestDecisionUsageRequiresConsistentModalities(t *testing.T) {
	const base = `{"total_input_tokens":10,"total_output_tokens":0,`
	for _, field := range []string{
		`"initial_input_tokens":11`,
		`"total_tokens":null`,
		`"total_thought_tokens":-1`,
		`"input_tokens_by_modality":{}`,
		`"input_tokens_by_modality":[{"modality":"text","tokens":9}]`,
		`"input_tokens_by_modality":[{"modality":"other","tokens":10}]`,
		`"input_tokens_by_modality":[{"modality":"text","tokens":5},{"modality":"text","tokens":5}]`,
		`"grounding_tool_count":true`,
		`"grounding_tool_count":[{"type":"google_search","count":1}]`,
	} {
		usage, err := geminiUsage(json.RawMessage(base + field + "}"))
		require.Error(t, err, field)
		require.Nil(t, usage)
	}
	usage, err := geminiUsage(json.RawMessage(base + `"input_tokens_by_modality":[{"modality":"text","tokens":10}],"grounding_tool_count":[{"type":"google_maps","count":0}]}`))
	require.NoError(t, err)
	require.Equal(t, 10, usage.InputTokens)
}
