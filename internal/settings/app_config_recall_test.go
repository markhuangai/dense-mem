package settings

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
