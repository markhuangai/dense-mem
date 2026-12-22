//go:build integration

package settings_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	store "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func recallSettingBody(value string) string {
	return fmt.Sprintf(`{"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":%q}]}`, value)
}

type failRecallAudit struct{}

func (failRecallAudit) Prepare(context.Context, access.AuditLogEntry) (audit.Entry, error) {
	return audit.Entry{}, errors.New("synthetic audit unavailable")
}

// Invoked inside TestSettingsControlPortalPositiveAndDurableAudit, which is
// registered in the real settings PostgreSQL precheck. Only its disposable
// system row is seeded/temporarily corrupted; original value is restored.
func assertRecallSettingRoundTrip(t *testing.T, db *gorm.DB, e http.Handler, writer *settings.AppConfigServiceImpl) {
	t.Helper()
	assertPromptCacheRoundTrip(t, db, e, writer)
	const key = domain.AppConfigRecallMultiHopEnabled
	const path = "/control/api/config/recall"
	ctx := t.Context()
	rls := store.NewRLS()
	repo := settingspg.NewAppConfigRepository(db, rls)
	original, err := repo.SelectEntries(ctx, key)
	require.NoError(t, err)
	systemWrite := func(ctx context.Context, sql string, args ...any) error {
		return rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error { return tx.Exec(sql, args...).Error })
	}
	defer func() {
		if row, ok := original[key]; ok {
			require.NoError(t, systemWrite(context.Background(), `INSERT INTO app_config(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value,updated_at=EXCLUDED.updated_at`, key, row.Value, row.UpdatedAt))
		} else {
			require.NoError(t, systemWrite(context.Background(), "DELETE FROM app_config WHERE key=?", key))
		}
	}()
	require.NoError(t, systemWrite(ctx, "DELETE FROM app_config WHERE key=?", key))
	type portalView struct {
		Data domain.RecallConfigSettings `json:"data"`
	}
	get := func() domain.RecallConfigSettings {
		r := controlRequest(e, http.MethodGet, path, "settings-token", "")
		require.Equal(t, http.StatusOK, r.Code)
		var view portalView
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &view))
		require.Len(t, view.Data.Items, 1)
		require.Equal(t, key, view.Data.Items[0].Key)
		require.NotEmpty(t, view.Data.UpdateTime)
		return view.Data
	}
	patch := func(v string) (domain.RecallConfigSettings, string) {
		r := controlRequest(e, http.MethodPatch, path, "settings-token", recallSettingBody(v))
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		var view portalView
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &view))
		require.Len(t, view.Data.Items, 1)
		id := r.Header().Get("X-Correlation-ID")
		require.NotEmpty(t, id)
		return view.Data, id
	}
	auditCount := func(corr string) int {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit_log WHERE operation='APP_CONFIG_UPDATE' AND entity_id='recall' AND correlation_id=?`, corr).Scan(&n).Error)
		return n
	}
	reader := settings.NewAppConfigService(settingspg.NewAppConfigRepository(db, store.NewRLS()), nil)
	assertRead := func(s *settings.AppConfigServiceImpl, want bool) {
		enabled, err := s.RecallMultiHopEnabled(ctx)
		require.NoError(t, err)
		require.Equal(t, want, enabled)
	}
	before, err := repo.SelectEntries(ctx, key, domain.AppConfigUpdateTimeKey)
	require.NoError(t, err)
	missing := get()
	require.False(t, missing.Effective.MultiHopEnabled || missing.InvalidStoredValue)
	require.Empty(t, missing.Items[0].Value)
	require.Equal(t, "false", missing.Items[0].EffectiveValue)
	assertRead(reader, false)
	after, err := repo.SelectEntries(ctx, key, domain.AppConfigUpdateTimeKey)
	require.NoError(t, err)
	require.Equal(t, before, after, "GET and normal reads must not seed a value")
	off, corr := patch("false")
	require.Equal(t, "false", off.Items[0].Value)
	require.False(t, off.Effective.MultiHopEnabled)
	require.Equal(t, 1, auditCount(corr))
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit_log WHERE correlation_id=? AND entity_id='recall' AND actor_role='control' AND client_ip='192.0.2.44' AND before_payload->'items'->0->>'value'='' AND after_payload->'items'->0->>'value'='false'`, corr).Scan(&n).Error)
	require.Equal(t, 1, n, "absent -> explicit false is an audited insert")
	off2, corr := patch("false")
	require.Equal(t, off.UpdateTime, off2.UpdateTime)
	require.Zero(t, auditCount(corr))
	on, corr := patch("true")
	require.Equal(t, "true", on.Items[0].Value)
	require.True(t, on.Effective.MultiHopEnabled)
	require.Equal(t, 1, auditCount(corr))
	assertRead(reader, true)
	fresh := settings.NewAppConfigService(settingspg.NewAppConfigRepository(db, store.NewRLS()), nil)
	assertRead(fresh, true)
	patch("false")
	assertRead(reader, false)
	assertRead(fresh, false)

	// Four concurrent writers requesting the same transition must produce ONE durable
	// transition and one audit; their separate transactions validate under the revision lock.
	corr = "recall-concurrent-" + uuid.NewString()
	start := make(chan struct{})
	errs := make(chan error, 4)
	for range 4 {
		go func() {
			<-start
			_, err := writer.UpdateRecallSettings(ctx, "true", "control", "192.0.2.44", corr)
			errs <- err
		}()
	}
	close(start)
	for range 4 {
		require.NoError(t, <-errs)
	}
	require.Equal(t, 1, auditCount(corr))
	assertRead(reader, true)
	state, err := repo.SelectEntries(ctx, key, domain.AppConfigUpdateTimeKey)
	require.NoError(t, err)
	corr = "recall-rollback-" + uuid.NewString()
	broken := settings.NewAppConfigService(repo, failRecallAudit{})
	_, err = broken.UpdateRecallSettings(ctx, "false", "control", "192.0.2.44", corr)
	require.Error(t, err)
	rolled, err := repo.SelectEntries(ctx, key, domain.AppConfigUpdateTimeKey)
	require.NoError(t, err)
	require.Equal(t, state, rolled)
	require.Zero(t, auditCount(corr))
	assertRead(reader, true)

	const invalid = "synthetic-corrupt-not-for-output"
	require.NoError(t, systemWrite(ctx, "UPDATE app_config SET value=? WHERE key=?", invalid, key))
	bad := get()
	require.True(t, bad.InvalidStoredValue)
	require.False(t, bad.Effective.MultiHopEnabled)
	require.Empty(t, bad.Items[0].Value)
	require.Equal(t, "false", bad.Items[0].EffectiveValue)
	b, err := json.Marshal(bad)
	require.NoError(t, err)
	require.NotContains(t, string(b), invalid)
	value, err := reader.RecallMultiHopEnabled(ctx)
	require.Error(t, err)
	require.False(t, value)
	cold := settings.NewAppConfigService(repo, nil)
	_, err = cold.GetGeneralSettings(ctx)
	require.NoError(t, err, "bad optional row must not poison unrelated cold reads")
	repaired, corr := patch("false")
	require.False(t, repaired.InvalidStoredValue)
	require.Equal(t, "false", repaired.Items[0].Value)
	assertRead(reader, false)
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit_log WHERE correlation_id=? AND entity_id='recall' AND before_payload->>'invalid_stored_value'='true' AND before_payload->'items'->0->>'value'='' AND after_payload->>'invalid_stored_value'='false' AND after_payload->'items'->0->>'value'='false' AND before_payload::text NOT LIKE ?`, corr, "%"+invalid+"%").Scan(&n).Error)
	require.Equal(t, 1, n)
}

func assertPromptCacheRoundTrip(t *testing.T, db *gorm.DB, e http.Handler, writer *settings.AppConfigServiceImpl) {
	t.Helper()
	ctx := t.Context()
	const key = domain.AppConfigPromptCacheEnabled
	const path = "/control/api/config/prompt-cache"
	rls := store.NewRLS()
	repo := settingspg.NewAppConfigRepository(db, rls)
	original, err := repo.SelectEntries(ctx, key)
	require.NoError(t, err)
	exec := func(sql string, args ...any) {
		require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error { return tx.Exec(sql, args...).Error }))
	}
	defer func() {
		exec("DELETE FROM app_config WHERE key=?", key)
		if row, ok := original[key]; ok {
			exec("INSERT INTO app_config(key,value,updated_at) VALUES(?,?,?)", key, row.Value, row.UpdatedAt)
		}
	}()
	exec("DELETE FROM app_config WHERE key=?", key)
	reader := settings.NewAppConfigService(repo, nil)
	missing := reader.ReadPromptCache(ctx)
	require.True(t, missing.Verified)
	require.False(t, missing.Enabled)
	before, err := writer.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	write := func(value string, wantAudit int) {
		r := controlRequest(e, http.MethodPatch, path, "settings-token", fmt.Sprintf(`{"items":[{"key":"PROMPT_CACHE_ENABLED","value":%q}]}`, value))
		require.Equal(t, http.StatusOK, r.Code)
		var count int
		require.NoError(t, db.Raw("SELECT count(*) FROM audit_log WHERE correlation_id=? AND entity_id='prompt-cache' AND before_payload::text NOT LIKE '%corrupt-canary%'", r.Header().Get("X-Correlation-ID")).Scan(&count).Error)
		require.Equal(t, wantAudit, count)
	}
	write("true", 1)
	write("true", 0)
	require.True(t, reader.ReadPromptCache(ctx).Enabled)
	after, err := writer.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Revision, after.Revision)
	rollback := settings.NewAppConfigService(repo, failRecallAudit{})
	_, err = rollback.UpdatePromptCacheSettings(ctx, "false", "control", "", "rollback")
	require.Error(t, err)
	require.True(t, reader.ReadPromptCache(ctx).Enabled)
	exec("UPDATE app_config SET value=? WHERE key=?", "corrupt-canary", key)
	require.False(t, reader.ReadPromptCache(ctx).Verified)
	get := controlRequest(e, http.MethodGet, path, "settings-token", "")
	require.Equal(t, http.StatusOK, get.Code)
	require.NotContains(t, get.Body.String(), "corrupt-canary")
	write("false", 1)
	require.False(t, settings.NewAppConfigService(repo, nil).ReadPromptCache(ctx).Enabled)
}
