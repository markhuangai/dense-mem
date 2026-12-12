//go:build integration

package settings_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspostgres "github.com/markhuangai/dense-mem/internal/settings/postgres"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func TestPublicBaseURLCutoverControlAndDestinationGuard(t *testing.T) {
	ctx := t.Context()
	db, writer, security, cleanup := newSettingsApplications(t)
	defer cleanup()
	rls := storagepostgres.NewRLS()
	repo := settingspostgres.NewAppConfigRepository(db, rls)
	reader := settings.NewAppConfigService(repo, nil)
	initial, err := repo.List(ctx)
	require.NoError(t, err)
	clientID := uuid.NewString()
	defer func() {
		require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
			if err := tx.Exec(`DELETE FROM oauth_clients WHERE client_id=?`, clientID).Error; err != nil {
				return err
			}
			for _, key := range []string{domain.AppConfigPublicBaseURL, domain.AppConfigUpdateTimeKey} {
				entry := initial[key]
				if err := tx.Exec(`UPDATE app_config SET value=?,updated_at=? WHERE key=?`, entry.Value, entry.UpdatedAt, key).Error; err != nil {
					return err
				}
			}
			return nil
		}))
	}()
	_, err = reader.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	control, err := densehttp.NewControlPortalServerWithServices(&config.Config{ControlPortalToken: "settings-token"},
		nil, nil, nil, densehttp.ControlPortalServices{Config: writer}, densehttp.HealthConfig{}, nil, security)
	require.NoError(t, err)
	const endpoint = "/control/api/config/sso"
	view := controlRequest(control, http.MethodGet, endpoint, "settings-token", "")
	require.Equal(t, http.StatusOK, view.Code)
	require.Contains(t, view.Body.String(), `"PUBLIC_BASE_URL"`)
	require.NotContains(t, view.Body.String(), `"SSO_PUBLIC_BASE_URL"`)
	require.NotContains(t, view.Body.String(), `"MCP_PUBLIC_BASE_URL"`)

	destination := "https://" + clientID + ".example.test/new"
	initialBase := "https://" + clientID + ".example.test"
	update := func(base, corr string) error {
		_, err := writer.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: base}, "control", "", corr)
		return err
	}
	require.NoError(t, update(initialBase, clientID))
	previous, err := repo.List(ctx)
	require.NoError(t, err)
	var audited int64
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM audit_log WHERE operation='APP_CONFIG_UPDATE' AND entity_id='sso' AND correlation_id=?`, clientID).Scan(&audited).Error
	}))
	require.Equal(t, int64(1), audited)
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`LOCK TABLE oauth_grants IN ROW EXCLUSIVE MODE`).Error; err != nil {
			return err
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := writer.UpdateSSOSettings(probe, map[string]string{domain.AppConfigPublicBaseURL: destination}, "control", "", clientID)
		require.ErrorIs(t, err, settings.ErrInvalidAppConfig)
		require.ErrorContains(t, err, "retry the PUBLIC_BASE_URL update")
		return nil
	}))
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO oauth_clients(client_id,registration_kind,redirect_uris)
			VALUES (?,'dcr',ARRAY['http://127.0.0.1/callback'])`, clientID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO oauth_auth_requests(request_hash,browser_binding_hash,client_id,redirect_uri,code_challenge,code_challenge_method,resource,expires_at)
			VALUES (?,'binding',?,'http://127.0.0.1/callback','challenge','S256',?,now()+interval '10 minutes')`, clientID, clientID, destination+"/mcp/c/Second").Error
	}))
	patch := `{"items":[{"key":"PUBLIC_BASE_URL","value":"` + destination + `"}]}`
	denied := controlRequest(control, http.MethodPatch, endpoint, "settings-token", patch)
	require.Equal(t, http.StatusUnprocessableEntity, denied.Code)
	require.Contains(t, denied.Body.String(), "revoke its active grants")
	mixed := controlRequest(control, http.MethodPatch, endpoint, "settings-token",
		`{"items":[{"key":"PUBLIC_BASE_URL","value":""},{"key":"MCP_PUBLIC_BASE_URL","value":""}]}`)
	require.Equal(t, http.StatusUnprocessableEntity, mixed.Code)
	require.Contains(t, mixed.Body.String(), "use PUBLIC_BASE_URL")

	require.NoError(t, db.Exec(`ALTER TABLE audit_log ADD CONSTRAINT public_base_url_test_reject_audit
		CHECK (correlation_id IS DISTINCT FROM 'public-base-url-test-audit-rollback') NOT VALID`).Error)
	defer func() {
		require.NoError(t, db.Exec(`ALTER TABLE audit_log DROP CONSTRAINT IF EXISTS public_base_url_test_reject_audit`).Error)
	}()
	require.Error(t, update("", "public-base-url-test-audit-rollback"))
	unchanged, err := repo.List(ctx)
	require.NoError(t, err)
	for _, key := range []string{domain.AppConfigPublicBaseURL, domain.AppConfigUpdateTimeKey} {
		require.Equal(t, previous[key], unchanged[key])
	}

	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE oauth_auth_requests SET expires_at=now() WHERE request_hash=?`, clientID).Error
	}))
	accepted := controlRequest(control, http.MethodPatch, endpoint, "settings-token", patch)
	require.Equal(t, http.StatusOK, accepted.Code)
	require.Contains(t, accepted.Body.String(), destination+"/ui/api/sso/callback")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		runtime, err := reader.SSORuntimeConfig(ctx)
		assert.NoError(c, err)
		assert.Equal(c, destination, runtime.PublicBaseURL)
		assert.True(c, runtime.CookieSecure)
	}, settings.DefaultAppConfigCacheCheckInterval+3*time.Second, 100*time.Millisecond)
	require.NoError(t, update("", "public-base-url-test-clear"))
	current, err := writer.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	require.Empty(t, current.PublicBaseURL)
	require.False(t, current.CookieSecure)
}
