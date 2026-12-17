package decisionprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

const microsoftResponse = `{"model":"Microsoft-Decision-1.1","answers":{"safe":{"type":"noul","noul":0.9975},"position":{"type":"choice","choice":"a","confidence":0.9985,"probabilities":{"a":0.9990,"b":0.0010}},"relevance":{"type":"score","score":1.6335,"confidence":0.63,"probabilities":{"0":0.1,"1":0.1665,"2":0.7335}}},"usage":{"input_tokens":122,"output_tokens":3}}`

func TestDecisionMicrosoftResponse(t *testing.T) {
	p := fixtureProvider(t, "microsoft", "https://gateway.invalid", &bytes.Buffer{})
	questions := fixtureRequest().Groups[0].Questions
	questions[2].Levels = append(questions[2].Levels, modelprovider.DecisionLevel{Label: "high"})
	decode := func(body string) (modelprovider.DecisionResult, *modelprovider.DecisionUsage, error) {
		result, model, usage, err := p.adapter.decodeResponse("alias", []byte(body), questions)
		if err == nil {
			require.Equal(t, "Microsoft-Decision-1.1", model)
		}
		return result, usage, err
	}
	result, usage, err := decode(microsoftResponse)
	require.NoError(t, err)
	require.Equal(t, 122, usage.InputTokens)
	require.Equal(t, 3, usage.OutputTokens)
	require.Equal(t, 0.9975, *result.Answers["safe"].Probability)
	require.Equal(t, 0.9985, *result.Answers["position"].Confidence)
	require.Equal(t, 0.999, result.Answers["position"].Probabilities["a"])
	require.Equal(t, 1.6335, *result.Answers["relevance"].Score)
	for _, change := range [][2]string{
		{"Microsoft-Decision-1.1", "alias"}, {"Microsoft-Decision-1.1", ""}, {`"noul":0.9975`, `"noul":0.1,"noul":0.2`}, {"0.9975", "1.01"}, {`"type":"noul","noul":0.9975`, `"type":"refusal"`},
		{`"choice":"a"`, `"choice":"b"`}, {"0.9985", "null"}, {"0.9990", "0.88"}, {"1.6335", "1.5"}, {`"2":0.7335`, `"3":0.7335`}, {`"score":1.6335`, `"legend":null,"score":1.6335`}, {`"score":1.6335`, `"legend":{"0":"unknown"},"score":1.6335`},
	} {
		_, _, err := decode(strings.Replace(microsoftResponse, change[0], change[1], 1))
		require.Error(t, err, change[0])
	}
	base, _, _ := strings.Cut(microsoftResponse, `,"usage"`)
	_, usage, err = decode(base + "}")
	require.NoError(t, err)
	require.Nil(t, usage)
	for _, bad := range []string{"null", "{}", `{"input_tokens":1}`, `{"input_tokens":null,"output_tokens":0}`, `{"input_tokens":0,"output_tokens":-1}`, `{"input_tokens":1,"output_tokens":0,"unknown":1}`, `{"input_tokens":1,"output_tokens":0,"total_tokens":null}`, `{"input_tokens":1,"output_tokens":0,"total_tokens":3}`} {
		_, _, err := decode(base + `,"usage":` + bad + "}")
		require.Error(t, err, bad)
	}
	_, usage, err = decode(base + `,"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}}`)
	require.NoError(t, err)
	require.Zero(t, usage.OutputTokens)
}

func TestDecisionAdapterProxy(t *testing.T) {
	for _, tc := range []struct{ vendor, route, header, body string }{
		{"openai", "/decisions", "Authorization", openAIAnswers}, {"typesafe", "/systemone", "Authorization", typeSafeAnswers}, {"gemini", "/decisions", "x-goog-api-key", geminiAnswers}, {"microsoft", "/systemone", "api-key", strings.Replace(typeSafeAnswers, "jev-1.14.0", "microsoft-decision-1.1", 1)},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			const key = "synthetic-gateway-key"
			file := filepath.Join(t.TempDir(), "fixture")
			require.NoError(t, os.WriteFile(file, []byte(key+"\n"), 0600))
			for k, v := range map[string]string{"POSTGRES_DSN": "postgres://fixture:fixture@invalid/fixture?sslmode=disable", "CONTROL_PORTAL_TOKEN": "synthetic-control", "AI_API_URL": "https://fixture.invalid", "AI_API_KEY": "fixture-embedding", "AI_API_EMBEDDING_MODEL": "embedding", "AI_API_EMBEDDING_DIMENSIONS": "3", "AI_VERIFIER_MODEL": "fixture", "AI_DECISION_PROVIDER": tc.vendor, "AI_DECISION_MODEL": "alias", "AI_DECISION_MAX_INPUT_TOKENS": "32000", "AI_DECISION_MAX_QUESTION_INPUT_TOKENS": "32000", "AI_DECISION_AUTH_MODE": "", "AI_DECISION_LONG_CONTEXT_ENABLED": "false"} {
				t.Setenv(k, v)
			}
			if tc.vendor == "gemini" {
				t.Setenv("AI_DECISION_MODEL", "gemini-decision-2")
			}
			for _, path := range []string{"/v1", "/v1/", "/gateway/nested/v1", "/gateway/nested/v1/"} {
				var calls atomic.Int32
				var status atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if r.Method != "POST" || r.URL.RequestURI() != strings.TrimRight(path, "/")+tc.route {
						t.Error("unexpected Decision destination")
					}
					for _, h := range []string{"Authorization", "x-goog-api-key", "api-key", "TypeSafe-Danger-Zone-Long-Context"} {
						want := ""
						if h == tc.header {
							want = key
							if h == "Authorization" {
								want = "Bearer " + key
							}
						}
						if r.Header.Get(h) != want || len(r.Header.Values(h)) > 1 {
							t.Error("wrong credential header", h)
						}
					}
					wire, _ := io.ReadAll(r.Body)
					expected, _, err := encodeRequest(tc.vendor, os.Getenv("AI_DECISION_MODEL"), fixtureRequest().Groups)
					if err != nil || !bytes.Equal(wire, expected) {
						t.Error("wrong request codec")
					}
					w.Header().Set("apim-request-id", "fixture-identity")
					w.Header().Set("Location", "/unexpected")
					w.Header().Set("Retry-After", "3")
					if status.Load() == 0 {
						_, _ = io.WriteString(w, `{"error":"`+key+`"}`)
						return
					}
					w.WriteHeader(int(status.Load()))
					_, _ = io.WriteString(w, tc.body)
				}))
				defer server.Close()
				t.Setenv("AI_DECISION_API_URL", server.URL+path)
				if strings.HasSuffix(path, "/") {
					t.Setenv("AI_DECISION_API_KEY_FILE", file)
					t.Setenv("AI_DECISION_API_KEY", "")
				} else {
					t.Setenv("AI_DECISION_API_KEY_FILE", "")
					t.Setenv("AI_DECISION_API_KEY", key)
				}
				cfg, err := config.Load()
				require.NoError(t, err)
				var logs bytes.Buffer
				protector := observability.NewCredentialProtector(cfg.Decision.APIKey)
				p, err := New(cfg.Decision, "cl100k_base", server.Client(), observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs), protector, nil)
				require.NoError(t, err)
				groups := fixtureRequest().Groups
				groups[0].Input = "escaped \"日本語\\\n"
				groups = append(groups, modelprovider.DecisionGroup{ID: "a", Input: "<tag>", Questions: []modelprovider.DecisionQuestion{{Name: "another", Type: modelprovider.DecisionPredicate, Instructions: "Does this match?"}}})
				packed, err := p.pack(t.Context(), groups, nil)
				require.NoError(t, err)
				expected, _, err := encodeRequest(tc.vendor, p.config.Model, groups)
				require.NoError(t, err)
				require.Equal(t, expected, packed[0].body)
				statuses := []int32{200}
				if path == "/gateway/nested/v1/" {
					statuses = append(statuses, 401, 404, 307, 0, 422, 413, 429, 403, 400, 500)
				}
				for _, code := range statuses {
					status.Store(code)
					before := calls.Load()
					result, err := p.Decide(t.Context(), fixtureRequest())
					if code == 200 {
						require.NoError(t, err)
						require.Len(t, result.Answers, 3)
						if tc.vendor == "microsoft" {
							require.Equal(t, "fixture-identity", result.Receipts[0].ProviderRequestID)
						}
					} else {
						require.Error(t, err)
						require.Empty(t, result.Answers)
						require.NotContains(t, err.Error(), key)
						if code == 0 {
							require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
							before++
						}
						if code == 422 && tc.vendor == "microsoft" {
							require.ErrorContains(t, err, "provider_request")
						}
						if code == 429 {
							var rate *modelprovider.RateLimitError
							require.ErrorAs(t, err, &rate)
							require.EqualValues(t, 3, rate.RetryAfter)
						}
					}
					require.Equal(t, before+1, calls.Load())
				}
				require.NotContains(t, logs.String(), key)
				if tc.vendor == "microsoft" {
					cfg.Decision.APIKey = ""
					cfg.Decision.AuthMode = config.DecisionManagedIdentity
					_, err = New(cfg.Decision, "cl100k_base", server.Client(), p.logger, protector, nil)
					require.Error(t, err)
				}
			}
		})
	}
}

type decisionCharges struct{ before, after atomic.Int32 }

func (a *decisionCharges) BeforeDecisionExchange(ctx context.Context, _ modelprovider.DecisionReceipt) (context.Context, error) {
	a.before.Add(1)
	return ctx, nil
}
func (a *decisionCharges) AfterDecisionExchange(context.Context, modelprovider.DecisionReceipt, bool) error {
	a.after.Add(1)
	return nil
}

type decisionSink struct{ bytes.Buffer }

func (s *decisionSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	return json.NewEncoder(&s.Buffer).Encode(record)
}
func syntheticResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{Request: r, StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}
func TestDecisionMicrosoftIdentity(t *testing.T) {
	for _, k := range []string{"IDENTITY_ENDPOINT", "IDENTITY_HEADER", "IDENTITY_SERVER_THUMBPRINT", "MSI_ENDPOINT", "MSI_SECRET", "IMDS_ENDPOINT", "AZURE_POD_IDENTITY_AUTHORITY_HOST"} {
		t.Setenv(k, "")
	}
	for _, mode := range []string{"reuse", "refresh", "echo", "unavailable", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			// MSAL shares the managed identity cache across clients in one process.
			if os.Getenv("DENSE_MEM_TEST_IDENTITY_CASE") != mode {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDecisionMicrosoftIdentity$/^"+mode+"$")
				cmd.Env = append(os.Environ(), "DENSE_MEM_TEST_IDENTITY_CASE="+mode)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("isolated identity test: %v\n%s", err, out)
				}
				return
			}
			var requests, inferences atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 200*time.Millisecond)
				defer stop()
			}
			const actor = "fixture-actor-secret"
			const secret = "synthetic-ms-token"
			credential, err := newIdentity(&http.Client{Transport: decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				n := requests.Add(1)
				if r.URL.Query().Get("resource") != "https://cognitiveservices.azure.com" || r.URL.Query().Has("client_id") {
					t.Error("unexpected identity selector or audience")
				}
				switch mode {
				case "unavailable":
					return syntheticResponse(r, 400, secret), nil
				case "cancel":
					cancel()
					return nil, context.Canceled
				case "deadline":
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				expiry := time.Now().Add(time.Hour)
				if mode == "refresh" && n == 1 {
					expiry = time.Now().Add(time.Minute)
				}
				return syntheticResponse(r, 200, fmt.Sprintf(`{"access_token":"%s-%d","expires_on":"%d","resource":"https://cognitiveservices.azure.com","token_type":"Bearer"}`, secret, n, expiry.Unix())), nil
			})})
			require.NoError(t, err)
			var logs bytes.Buffer
			var sink decisionSink
			protector := observability.NewCredentialProtector()
			logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
			require.NoError(t, logger.AttachSink(&sink))
			cfg := config.DecisionProviderConfig{Provider: "microsoft", Model: "test-alias", AuthMode: config.DecisionManagedIdentity, APIURL: "https://test.services.ai.azure.com/providers/microsoft/v1", MaxInputTokens: 64000, MaxQuestionInputTokens: 32768, MaxConcurrency: 1, TimeoutSeconds: 5}
			client := &http.Client{Transport: decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				inferences.Add(1)
				token := fmt.Sprintf("%s-%d", secret, requests.Load())
				if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("api-key") != "" || r.Header.Get("x-goog-api-key") != "" {
					t.Error("identity header mismatch")
				}
				body := strings.Replace(typeSafeAnswers, "jev-1.14.0", "Microsoft-Decision-1.1", 1)
				if mode == "echo" {
					body = fmt.Sprintf(`{"model":%q,"answers":{},%q:%q}`, token, token, actor)
				}
				res := syntheticResponse(r, 200, body)
				res.Header.Set("x-request-id", token)
				res.Header.Set("Content-Type", actor)
				return res, nil
			})}
			p, err := New(cfg, "cl100k_base", client, logger, protector, nil)
			require.NoError(t, err)
			a := p.adapter.(microsoftAdapter)
			a.identity = credential
			p.adapter = a
			recorder := observability.NewProviderExchangeRecorder(protector)
			charges := &decisionCharges{}
			ctx = modelprovider.WithDecisionExchangeAccounting(modelprovider.WithExchangeRecorder(observability.WithAuthenticationSecrets(ctx, actor), recorder), charges)
			result, err := p.Decide(ctx, fixtureRequest())
			switch mode {
			case "reuse", "refresh":
				require.NoError(t, err)
				_, err = p.Decide(ctx, fixtureRequest())
				require.NoError(t, err)
				expected := 1
				if mode == "refresh" {
					expected = 2
				}
				require.EqualValues(t, expected, requests.Load())
				require.EqualValues(t, 2, inferences.Load())
			case "echo":
				require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
				require.EqualValues(t, 2, inferences.Load())
			default:
				require.Error(t, err)
				require.Zero(t, inferences.Load())
				require.Contains(t, logs.String(), "authentication")
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if mode == "deadline" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			}
			require.Equal(t, inferences.Load(), charges.before.Load())
			require.Equal(t, inferences.Load(), charges.after.Load())
			require.NotEmpty(t, sink.String())
			all := fmt.Sprint(logs.String(), sink.String(), result.Receipts, err)
			for _, entry := range recorder.Snapshot() {
				all += string(entry.ResponseBody) + entry.ResponseContentType
			}
			for _, s := range []string{secret, actor} {
				if strings.Contains(all, s) {
					t.Fatal("authentication material escaped protection")
				}
			}
		})
	}
}

func TestDecisionMicrosoftBatchBoundaries(t *testing.T) {
	var calls atomic.Int32
	p := fixtureProvider(t, "microsoft", "https://gateway.invalid", &bytes.Buffer{})
	p.client.Transport = decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		var wire struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			return nil, err
		}
		answers := map[string]any{}
		if n%2 == 1 {
			for name := range wire.Questions {
				answers[name] = map[string]any{"type": "noul", "noul": 0.1}
			}
		}
		b, err := json.Marshal(map[string]any{"model": "microsoft-decision-1.1", "answers": answers, "usage": map[string]int{"input_tokens": 100, "output_tokens": 3}})
		return syntheticResponse(r, 200, string(b)), err
	})
	request := fixtureRequest()
	request.MaxInputTokens = 64000
	request.MaxQuestionInputTokens = 32769
	_, err := p.Decide(t.Context(), request)
	require.Error(t, err)
	request.MaxQuestionInputTokens = 10
	_, err = p.Decide(t.Context(), request)
	var budget *modelprovider.DecisionInputBudgetError
	require.ErrorAs(t, err, &budget)
	require.Greater(t, budget.Observed, budget.Limit)
	require.Zero(t, calls.Load())
	request.Groups = nil
	request.MaxQuestionInputTokens = 32768
	for i := 0; i < 2; i++ {
		group := modelprovider.DecisionGroup{ID: fmt.Sprint(i), Input: "state"}
		for j := 0; j < 201; j++ {
			group.Questions = append(group.Questions, modelprovider.DecisionQuestion{Name: fmt.Sprintf("q_%d_%d", i, j), Type: modelprovider.DecisionPredicate, Instructions: "Is this supported?"})
		}
		request.Groups = append(request.Groups, group)
	}
	charges := &decisionCharges{}
	result, err := p.Decide(modelprovider.WithDecisionExchangeAccounting(t.Context(), charges), request)
	require.ErrorIs(t, err, modelprovider.ErrVerifierMalformedResponse)
	require.Empty(t, result.Answers)
	require.Len(t, result.Receipts, 4)
	require.EqualValues(t, 4, calls.Load())
	require.EqualValues(t, 4, charges.before.Load())
	require.EqualValues(t, 4, charges.after.Load())
	for _, receipt := range result.Receipts {
		require.NotNil(t, receipt.Usage)
		require.Equal(t, 100, receipt.Usage.InputTokens)
	}
}
func TestDecisionAdapterInvalidSelection(t *testing.T) {
	p := fixtureProvider(t, "openai", "https://gateway.invalid", &bytes.Buffer{})
	for _, vendor := range []string{"disabled", "unknown", "openai", "gemini", "typesafe"} {
		cfg := p.config
		cfg.Provider = vendor
		if vendor != "disabled" && vendor != "unknown" {
			cfg.AuthMode = config.DecisionManagedIdentity
			cfg.APIKey = ""
		}
		_, err := New(cfg, p.tokenizer, p.client, p.logger, p.protector, nil)
		require.Error(t, err)
	}
}
