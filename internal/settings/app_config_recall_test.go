package settings

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

type selectRecallStub struct {
	*appConfigRepoStub
	keys [][]string
}

func (s *selectRecallStub) SelectEntries(ctx context.Context, keys ...string) (map[string]domain.AppConfigEntry, error) {
	s.keys = append(s.keys, append([]string(nil), keys...))
	return s.appConfigRepoStub.SelectEntries(ctx, keys...)
}
func TestRecallSettingsNeverUsesGlobalCacheOrExposesInvalidStoredValues(t *testing.T) {
	const key = domain.AppConfigRecallMultiHopEnabled
	ctx := t.Context()
	now := time.Now().UTC()
	repo := &selectRecallStub{appConfigRepoStub: newAppConfigRepoStub(now, nil)}
	audit := &appConfigAuditStub{}
	svc := NewAppConfigService(repo, audit)
	var logs strings.Builder
	svc.decisionOptions.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector("known-fixture"), &logs)
	for _, tc := range []struct {
		stored                    string
		present, enabled, invalid bool
	}{
		{"", false, false, false}, {"false", true, false, false}, {"true", true, true, false},
		{"", true, false, true}, {"1", true, false, true}, {"TRUE", true, false, true}, {"synthetic-unknown-value", true, false, true},
	} {
		if tc.present {
			repo.entries[key] = domain.AppConfigEntry{Key: key, Value: tc.stored, UpdatedAt: now}
		}
		cfg, err := svc.GetRecallSettings(ctx)
		require.NoError(t, err)
		require.Equal(t, tc.enabled, cfg.Effective.MultiHopEnabled)
		require.Equal(t, tc.invalid, cfg.InvalidStoredValue)
		require.Equal(t, []string{key, domain.AppConfigUpdateTimeKey}, repo.keys[len(repo.keys)-1])
		enabled, err := svc.RecallMultiHopEnabled(ctx)
		if tc.invalid {
			require.Error(t, err)
			require.Empty(t, cfg.Items[0].Value)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, tc.enabled, enabled)
		require.Equal(t, []string{key}, repo.keys[len(repo.keys)-1])
	}
	require.Zero(t, repo.listCalls)
	require.Zero(t, repo.updateTimeCalls)
	before := len(audit.entries)
	_, err := svc.UpdateRecallSettings(ctx, " false ", "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	fixed, err := svc.UpdateRecallSettings(ctx, "false", "control", "", "corr")
	require.NoError(t, err)
	require.False(t, fixed.InvalidStoredValue)
	require.Equal(t, "false", fixed.Items[0].Value)
	require.Len(t, audit.entries, before+1)
	out, err := json.Marshal(audit.entries[before])
	require.NoError(t, err)
	require.NotContains(t, string(out), "synthetic-unknown-value")
	require.NotContains(t, logs.String(), "synthetic-unknown-value")
	_, err = svc.UpdateRecallSettings(ctx, "false", "control", "", "same")
	require.NoError(t, err)
	require.Len(t, audit.entries, before+1)
	repo.listErr = errors.New("database unavailable")
	_, err = svc.GetRecallSettings(ctx)
	require.Error(t, err)
	enabled, err := svc.RecallMultiHopEnabled(ctx)
	require.False(t, enabled)
	require.Error(t, err)
}

func TestPromptCacheSaveDuringDecisionRegeneration(t *testing.T) {
	repo := newAppConfigRepoStub(time.Now().UTC(), nil)
	writer := NewAppConfigService(repo, &appConfigAuditStub{})
	other := NewAppConfigService(repo, nil)
	var logs strings.Builder
	protector := observability.NewCredentialProtector("test-key")
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
	var bodies [][]byte
	client := &http.Client{Transport: promptCacheTransport(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, b)
		response := `{"model":"gpt-6-luna","answers":[{"name":"safe","type":"predicate","probability":0.01}]}`
		if len(bodies) == 1 {
			if _, err := writer.UpdatePromptCacheSettings(t.Context(), "true", "control", "", "fixture"); err != nil {
				return nil, err
			}
			response = `{"model":"gpt-6-luna","answers":[]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	cfg := config.DecisionProviderConfig{Provider: "openai", APIURL: "https://api.openai.com/v1", Model: "gpt-6-luna", APIKey: "test-key", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000, MaxConcurrency: 1, TimeoutSeconds: 10}
	provider, err := decisionprovider.New(cfg, "o200k_base", client, logger, protector, nil)
	require.NoError(t, err)
	request := modelprovider.DecisionRequest{Workload: "fixture", OperationID: "operation", SettingsVersion: "fixture", Groups: []modelprovider.DecisionGroup{{ID: "item", Input: "fixture", Questions: []modelprovider.DecisionQuestion{{Name: "safe", Type: modelprovider.DecisionPredicate, Instructions: "Is it safe?"}}}}}
	ctx := modelprovider.FreezePromptCache(t.Context(), writer)
	_, err = provider.Decide(ctx, request)
	require.NoError(t, err)
	require.Len(t, bodies, 2)
	require.Equal(t, bodies[0], bodies[1])
	require.Contains(t, string(bodies[0]), `"prompt_cache_options":{"mode":"explicit"}`)
	require.False(t, modelprovider.CachePolicy(modelprovider.FreezePromptCache(ctx, other)).Enabled)
	_, err = provider.Decide(modelprovider.FreezePromptCache(t.Context(), other), request)
	require.NoError(t, err)
	require.Len(t, bodies, 3)
	require.NotContains(t, string(bodies[2]), "prompt_cache_options")
	require.Contains(t, logs.String(), "provider_default")
	require.NotContains(t, logs.String(), "test-key")
}

type promptCacheTransport func(*http.Request) (*http.Response, error)

func (f promptCacheTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPromptCacheIndependentReads(t *testing.T) {
	repo := newAppConfigRepoStub(time.Now().UTC(), map[string]string{domain.AppConfigRecallMultiHopEnabled: "true"})
	svc := NewAppConfigService(repo, nil)
	var logs strings.Builder
	svc.decisionOptions.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &logs)
	ctx := t.Context()
	cache, hop, err := svc.ReadRecallPolicy(ctx)
	require.NoError(t, err)
	require.True(t, hop && cache.Verified && !cache.Enabled)
	repo.entries[domain.AppConfigPromptCacheEnabled] = domain.AppConfigEntry{Value: "corrupt-private-canary"}
	cache, hop, err = svc.ReadRecallPolicy(ctx)
	require.NoError(t, err)
	require.True(t, hop)
	require.False(t, cache.Verified || cache.Enabled)
	repo.entries[domain.AppConfigPromptCacheEnabled] = domain.AppConfigEntry{Value: "true"}
	repo.entries[domain.AppConfigRecallMultiHopEnabled] = domain.AppConfigEntry{Value: "invalid"}
	cache, hop, err = svc.ReadRecallPolicy(ctx)
	require.Error(t, err)
	require.True(t, cache.Verified && cache.Enabled && !hop)
	repo.listErr = errors.New("private-db-failure")
	cache = svc.ReadPromptCache(ctx)
	require.False(t, cache.Verified || cache.Enabled)
	require.Contains(t, logs.String(), "read_failed")
	require.NotContains(t, logs.String(), "private-db-failure")
	require.NotContains(t, logs.String(), "corrupt-private-canary")
}
