package settings

import (
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestRerankEvaluationPolicyUsesOneFreshReadAndRequiresExplicitOverrides(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	rev := now.Format(time.RFC3339Nano)
	values := map[string]string{domain.AppConfigRecallMultiHopEnabled: "false"}
	for _, k := range decisionKeys() {
		values[k] = "false"
	}
	values[domain.AppConfigDecisionReranking] = "true"
	repo := &selectRecallStub{appConfigRepoStub: newAppConfigRepoStub(now, values)}
	svc := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{
		Configured: true, Provider: "openai", Model: "gpt-6-luna", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}})
	cfg, err := svc.ReadRerankEvaluationPolicy(t.Context(), rev, false)
	require.NoError(t, err)
	require.Equal(t, rev, cfg.Revision)
	require.Len(t, repo.keys, 1)
	require.Len(t, repo.keys[0], 10)
	require.Zero(t, repo.updateTimeCalls)
	require.Zero(t, repo.listCalls)

	// The missing true value defaults to true. Only an authoritative
	// presence check, not effective equality/revision alone, detects it.
	delete(repo.entries, domain.AppConfigDecisionReranking)
	_, err = svc.ReadRerankEvaluationPolicy(t.Context(), rev, false)
	require.ErrorIs(t, err, errRerankEvaluationPolicy)
	repo.entries[domain.AppConfigDecisionReranking] = domain.AppConfigEntry{Key: domain.AppConfigDecisionReranking, Value: "true", UpdatedAt: now}

	delete(repo.entries, domain.AppConfigRecallMultiHopEnabled)
	_, err = svc.ReadRerankEvaluationPolicy(t.Context(), rev, false)
	require.ErrorIs(t, err, errRerankEvaluationPolicy)
	repo.entries[domain.AppConfigRecallMultiHopEnabled] = domain.AppConfigEntry{Key: domain.AppConfigRecallMultiHopEnabled, Value: "true", UpdatedAt: now}
	_, err = svc.ReadRerankEvaluationPolicy(t.Context(), rev, true)
	require.NoError(t, err)
	for _, mismatch := range []string{"", now.Add(time.Second).Format(time.RFC3339Nano)} {
		_, err = svc.ReadRerankEvaluationPolicy(t.Context(), mismatch, true)
		require.ErrorIs(t, err, errRerankEvaluationPolicy)
	}
	repo.entries[domain.AppConfigDecisionMaxInputTokens] = domain.AppConfigEntry{Key: domain.AppConfigDecisionMaxInputTokens, Value: "31999"}
	_, err = svc.ReadRerankEvaluationPolicy(t.Context(), rev, true)
	require.ErrorIs(t, err, errRerankEvaluationPolicy)
	require.Zero(t, repo.updateTimeCalls)
	require.Zero(t, repo.listCalls)
}
