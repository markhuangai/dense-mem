package settings

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestAuditLogRetentionRepair(t *testing.T) {
	ctx := t.Context()
	const key = domain.AppConfigAuditLogRetentionDays
	repo := newAppConfigRepoStub(time.Now(), nil)
	delete(repo.entries, key)
	recorder := &appConfigAuditStub{}
	svc := NewAppConfigService(repo, recorder)
	var logs strings.Builder
	svc.decisionOptions.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector("fixture"), &logs)
	current, err := svc.GetAuditLogSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, "30", current.Items[0].EffectiveValue)
	require.Empty(t, current.Items[0].Value)
	for _, bad := range []string{"0", "366", "-1", "1.5", "01", "+1", " ", "sensitive-canary"} {
		_, err := svc.UpdateAuditLogSettings(ctx, bad, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	require.Empty(t, recorder.entries)
	for _, bad := range []string{"", "sensitive-canary"} {
		repo.entries[key] = domain.AppConfigEntry{Key: key, Value: bad}
		current, err = svc.GetAuditLogSettings(ctx)
		require.NoError(t, err)
		require.True(t, current.InvalidStoredValue)
		require.Empty(t, current.Items[0].Value)
		require.Empty(t, current.Items[0].EffectiveValue)
		repaired, err := svc.UpdateAuditLogSettings(ctx, "", "control", "", "repair")
		require.NoError(t, err)
		require.False(t, repaired.InvalidStoredValue)
		require.Equal(t, "30", repaired.Items[0].Value)
	}
	for _, value := range []string{"1", "365", "365"} {
		updated, err := svc.UpdateAuditLogSettings(ctx, value, "control", "", "")
		require.NoError(t, err)
		require.Equal(t, value, updated.Items[0].EffectiveValue)
	}
	require.Len(t, recorder.entries, 4)
	raw, err := json.Marshal(recorder.entries)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "sensitive-canary")
	require.NotContains(t, logs.String(), "sensitive-canary")
	require.Zero(t, repo.listCalls)
	require.Zero(t, repo.updateTimeCalls)
}
