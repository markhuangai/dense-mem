//go:build integration

package http

import (
	"context"
	"database/sql"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/onboarding"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspostgres "github.com/markhuangai/dense-mem/internal/settings/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestOnboardingIsolationIntegration(t *testing.T) {
	admin := setupSSOHTTPIntegrationDB(t)
	ctx := t.Context()
	rls := storage.NewRLS()
	seed := &oauthIntegrationEnv{db: admin, rls: rls}
	teamA, keyA := seed.createTeamKey(t, ctx)
	teamB, keyB := seed.createTeamKey(t, ctx)
	teamWithExpiry, _ := seed.createTeamKey(t, ctx)
	revokedTeam, revokedKey := seed.createTeamKey(t, ctx)

	require.NoError(t, admin.Exec(`
		CREATE ROLE onboarding_fixture_app LOGIN PASSWORD 'onboarding_fixture_app' NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
		GRANT USAGE ON SCHEMA public TO onboarding_fixture_app;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO onboarding_fixture_app;
		GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO onboarding_fixture_app;
		GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID, UUID) TO onboarding_fixture_app;
	`).Error)
	dsn, err := url.Parse(admin.Dialector.(*gormpostgres.Dialector).Config.DSN)
	require.NoError(t, err)
	dsn.User = url.UserPassword("onboarding_fixture_app", "onboarding_fixture_app")
	db, err := gorm.Open(gormpostgres.Open(dsn.String()), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	var role string
	var elevated bool
	require.NoError(t, db.Raw("SELECT current_user, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Row().Scan(&role, &elevated))
	require.Equal(t, "onboarding_fixture_app", role)
	require.False(t, elevated)

	adminCredentials := accesspostgres.NewCredentialRepository(admin, rls, nil)
	keyReader, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	hash, err := crypto.HashKey(keyReader)
	require.NoError(t, err)
	reader := &domain.Credential{
		TeamID: teamA, Name: "onboarding read grant fixture", Role: access.CredentialRoleMember,
		Scopes: []string{access.CredentialScopeRead}, KeyHash: hash,
		KeyPrefix: crypto.GetKeyPrefix(keyReader), KeySuffix: crypto.GetKeySuffix(keyReader),
	}
	require.NoError(t, adminCredentials.CreateCredential(ctx, reader))

	credentials := accesspostgres.NewCredentialRepository(db, rls, nil)
	lookupWriter := func(team uuid.UUID) *domain.Credential {
		t.Helper()
		keys, err := credentials.ListByTeam(ctx, team, 20, 0)
		require.NoError(t, err)
		for _, key := range keys {
			if key.Name == "oauth integration key" {
				return key
			}
		}
		t.Fatal("fixture writer was not visible in its team")
		return nil
	}
	writer := lookupWriter(teamA)
	otherTeam := lookupWriter(teamB)
	require.Equal(t, writer.TeamID, reader.TeamID)
	require.NotEqual(t, writer.TeamID, otherTeam.TeamID)
	require.Equal(t, writer.TeamSharedSpaceID, reader.TeamSharedSpaceID)
	require.NotEqual(t, writer.TeamSharedSpaceID, otherTeam.TeamSharedSpaceID)
	owners, spaces := make(map[uuid.UUID]struct{}), make(map[uuid.UUID]struct{})
	privateRows := make(map[uuid.UUID]uuid.UUID)
	var submissions []uuid.UUID
	for _, key := range []*domain.Credential{writer, reader, otherTeam} {
		require.NotEqual(t, uuid.Nil, key.OwnerID)
		require.NotEqual(t, uuid.Nil, key.MemorySpaceID)
		require.NotEqual(t, uuid.Nil, key.TeamSharedSpaceID)
		require.Positive(t, key.MemorySpaceGeneration)
		owners[key.OwnerID], spaces[key.MemorySpaceID] = struct{}{}, struct{}{}
		row := seedOnboardingPrivateSubmission(t, ctx, admin, rls, key)
		submissions = append(submissions, row)
		privateRows[key.OwnerID] = row
	}
	require.Len(t, owners, 3)
	require.Len(t, spaces, 3)

	var unscoped int
	require.NoError(t, db.Raw("SELECT count(*) FROM credentials WHERE team_id IN ?", []uuid.UUID{teamA, teamB}).Row().Scan(&unscoped))
	require.Zero(t, unscoped)
	require.NoError(t, db.Raw("SELECT count(*) FROM session_submissions WHERE submission_id IN ?", submissions).Row().Scan(&unscoped))
	require.Zero(t, unscoped)

	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE credentials SET expires_at = ? WHERE team_id = ?", time.Now().Add(-time.Hour), teamWithExpiry).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE credentials SET status = 'revoked', revoked_at = now() WHERE team_id = ?", revokedTeam).Error
	}))
	teams := accesspostgres.NewTeamRepository(db, rls)
	for id, want := range map[uuid.UUID]int64{teamA: 2, teamB: 1, teamWithExpiry: 0, revokedTeam: 0} {
		count, err := teams.CountActiveKeys(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}

	const publicBase = "https://onboarding.example.test/lab"
	configRepo := settingspostgres.NewAppConfigRepository(db, rls)
	now := time.Now().UTC()
	changed, err := configRepo.UpdateValues(ctx, map[string]string{domain.AppConfigPublicBaseURL: publicBase}, now.Format(time.RFC3339Nano), now)
	require.NoError(t, err)
	require.True(t, changed)
	liveConfig := settings.NewAppConfigService(configRepo, nil)
	status := &access.OnboardingService{
		Teams: access.NewTeamService(teams, nil, nil), Keys: teams, Settings: liveConfig, PortalMount: "/lab",
		EmployeeSSO: access.NewSSOService(accesspostgres.NewSSORepository(db, rls), access.SSOConfig{RuntimeConfig: liveConfig}),
	}

	// Capture what the actual request actor can read under the same PostgreSQL
	// app role; the assertions and fixture IDs are not added to an HTTP route.
	var observedOwner uuid.UUID
	var visible []struct{ ID uuid.UUID }
	var scopeErr error
	resetObservation := func() { observedOwner, visible, scopeErr = uuid.Nil, nil, nil }
	observeActor := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			rctx := c.Request().Context()
			if actor, ok := requestctx.ActorFromContext(rctx); ok && c.Request().URL.RawQuery == "" {
				observedOwner = actor.OwnerID
				scopeErr = rls.WithTeamProfileReadOnlyRepeatableTx(rctx, db, actor.TeamID.String(), actor.OwnerID.String(), func(tx *gorm.DB) error {
					return tx.Raw("SELECT submission_id AS id FROM session_submissions WHERE submission_id IN ?", submissions).Scan(&visible).Error
				})
			}
			return next(c)
		}
	}
	cfg := &config.Config{RateLimitPerMinute: 300}
	e := NewServer(*cfg, nil, HealthConfig{})
	RegisterUserPortal(e, UserPortalDeps{
		Onboarding: status, CredentialRepo: credentials, CredentialVerifier: crypto.NewArgon2Verifier(4),
		CredentialLookupPrefixes: crypto.GetLookupPrefixes, Config: cfg,
		RateLimitSvc: access.NewRateLimitService(inmem.NewInMemoryRateLimitStore()), UserStaticDir: t.TempDir(),
		ExtraMiddleware: []echo.MiddlewareFunc{observeActor},
	})

	const controlToken = "fixture-control-onboarding-isolation"
	control, err := NewControlPortalServerWithServices(&config.Config{ControlPortalToken: controlToken}, nil, nil, nil,
		ControlPortalServices{Onboarding: status, ProviderTest: &onboarding.Probe{StructuredTimeout: time.Second, EmbeddingTimeout: time.Second}}, HealthConfig{}, nil)
	require.NoError(t, err)
	request := func(server *echo.Echo, method, path, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		out := httptest.NewRecorder()
		server.ServeHTTP(out, r)
		return out
	}
	const userPath = "/ui/api/onboarding"
	read := func(key string) (access.UserOnboarding, string) {
		t.Helper()
		resetObservation()
		res := request(e, nethttp.MethodGet, userPath, key, "")
		require.Equal(t, nethttp.StatusOK, res.Code)
		require.Equal(t, "no-store", res.Header().Get("Cache-Control"))
		var wrapped struct{ Data access.UserOnboarding }
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wrapped))
		return wrapped.Data, res.Body.String()
	}
	checkCurrent := func(rawKey string, key *domain.Credential, sharedWrite bool) {
		t.Helper()
		view, body := read(rawKey)
		require.NoError(t, scopeErr)
		require.Equal(t, key.OwnerID, observedOwner)
		require.Len(t, visible, 1)
		require.Equal(t, privateRows[key.OwnerID], visible[0].ID)
		require.Equal(t, "key", view.Viewer)
		require.Equal(t, domain.MemoryAccess{
			Private: domain.MemoryPermission{Read: true, Write: true}, TeamShared: domain.MemoryPermission{Read: true, Write: sharedWrite},
		}, view.MemoryAccess)
		require.False(t, view.CanManagePersonal)
		require.Equal(t, sharedWrite, view.CanRotateKey)
		require.Equal(t, publicBase+"/mcp", view.Connection.Resource)
		require.Equal(t, publicBase+"/mcp/c/dense-mem-setup", view.Connection.NamedResource)
		require.True(t, view.Connection.AllowOAuth)
		require.Equal(t, domain.OAuthAuthorityBuiltin, view.Connection.OAuthMode)
		require.False(t, view.Connection.AllowBrowserKeyFallback)
		require.False(t, strings.Contains(body, rawKey), "returned a fixture bearer")
		for _, id := range []uuid.UUID{teamA, teamB, key.ID, key.OwnerID, key.MemorySpaceID, key.TeamSharedSpaceID, visible[0].ID} {
			require.NotContains(t, body, id.String())
		}
	}

	fixtureTeams := []uuid.UUID{teamA, teamB, teamWithExpiry, revokedTeam}
	durable := func() string { return onboardingDurableFixtureState(t, ctx, admin, rls, fixtureTeams) }
	before := durable()
	checkCurrent(keyA, writer, true)
	checkCurrent(keyReader, reader, false)
	checkCurrent(keyB, otherTeam, true)
	for _, selection := range []uuid.UUID{teamA, teamB} {
		for _, key := range []string{keyA, keyReader, keyB} {
			require.Equal(t, nethttp.StatusUnprocessableEntity,
				request(e, nethttp.MethodGet, userPath+"?team_id="+selection.String(), key, "").Code)
		}
	}
	require.Equal(t, nethttp.StatusUnauthorized, request(e, nethttp.MethodGet, userPath, "", "").Code)
	require.Equal(t, nethttp.StatusUnauthorized, request(e, nethttp.MethodGet, userPath, revokedKey, "").Code)

	const controlPath = "/control/api/onboarding"
	controlStatus := request(control, nethttp.MethodGet, controlPath+"?team_id="+teamA.String(), controlToken, "")
	require.Equal(t, nethttp.StatusOK, controlStatus.Code)
	require.Equal(t, "no-store", controlStatus.Header().Get("Cache-Control"))
	var inventory struct{ Data access.ControlOnboarding }
	require.NoError(t, json.Unmarshal(controlStatus.Body.Bytes(), &inventory))
	require.Equal(t, "active", inventory.Data.Selection)
	require.Contains(t, inventory.Data.Steps, access.OnboardingStep{
		ID: "credential", Required: true, State: "configured", Reason: "active_key_present",
		NextAction: "Check expiry, rotation, scopes, current grants and rate limits. Try a real connection to verify access.",
	})
	require.Equal(t, nethttp.StatusUnauthorized, request(control, nethttp.MethodGet, controlPath, keyA, "").Code)
	require.Equal(t, nethttp.StatusUnauthorized, request(control, nethttp.MethodPost, controlPath+"/provider-test", keyA, "{}").Code)
	require.Equal(t, nethttp.StatusUnprocessableEntity, request(control, nethttp.MethodPost, controlPath+"/provider-test", controlToken, `{"model":"fixture"}`).Code)
	failedProbe := request(control, nethttp.MethodPost, controlPath+"/provider-test", controlToken, "{}")
	require.Equal(t, nethttp.StatusOK, failedProbe.Code)
	var probe struct{ Data onboarding.ProbeResult }
	require.NoError(t, json.Unmarshal(failedProbe.Body.Bytes(), &probe))
	require.Len(t, probe.Data.Steps, 3)
	require.Equal(t, "configuration_mismatch", probe.Data.Steps[0].Reason)
	require.Equal(t, "failed", probe.Data.Steps[0].State)
	require.Zero(t, probe.Data.Steps[0].Attempts)
	for _, step := range probe.Data.Steps[1:] {
		require.Equal(t, "untested", step.State)
		require.Zero(t, step.Attempts)
	}
	require.True(t, before == durable(), "onboarding must not write or partially mutate durable domain state")

	// A later request must use actual current membership grants, not the
	// earlier writer response. The owner and private space stay the same.
	rows, err := credentials.UpdateScopesForTeam(ctx, teamA, writer.ID, []string{access.CredentialScopeRead})
	require.NoError(t, err)
	require.EqualValues(t, 1, rows)
	afterGrantChange := durable()
	checkCurrent(keyA, writer, false)
	checkCurrent(keyReader, reader, false)
	checkCurrent(keyB, otherTeam, true)
	require.True(t, afterGrantChange == durable(), "checking current grants must remain read-only")

	// Warmed settings must not be reused by onboarding if the checked
	// revision cannot be read. Only this disposable fixture loses the row.
	entries, err := configRepo.SelectEntries(ctx, domain.AppConfigUpdateTimeKey)
	require.NoError(t, err)
	revision, found := entries[domain.AppConfigUpdateTimeKey]
	require.True(t, found)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec("DELETE FROM app_config WHERE key = ?", revision.Key).Error
	}))
	withoutRevision := durable()
	_, err = configRepo.GetUpdateTime(ctx)
	require.ErrorIs(t, err, sql.ErrNoRows)
	stale, body := read(keyA)
	require.Empty(t, stale.Connection.Resource)
	require.Empty(t, stale.Connection.NamedResource)
	require.False(t, stale.Connection.AllowOAuth)
	require.False(t, stale.Connection.AllowBrowserKeyFallback)
	require.Equal(t, domain.OAuthAuthorityUnavailable, stale.Connection.OAuthMode)
	require.NotContains(t, body, publicBase)
	require.Contains(t, stale.Steps, access.OnboardingStep{
		ID: "ingress", Required: true, State: "unavailable", Reason: "settings_unavailable",
		NextAction: "Cannot verify current public settings. Ask the Control operator to check configuration and retry.",
	})
	require.True(t, withoutRevision == durable(), "failed settings check must not mutate durable state")
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO app_config (key, value, updated_at) VALUES (?, ?, ?)", revision.Key, revision.Value, revision.UpdatedAt).Error
	}))
	checkCurrent(keyA, writer, false)
	require.True(t, afterGrantChange == durable(), "recovery must not leave partial onboarding writes")
}

func seedOnboardingPrivateSubmission(t *testing.T, ctx context.Context, db *gorm.DB, rls storage.RLSHelper, key *domain.Credential) uuid.UUID {
	t.Helper()
	id := uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO session_submissions (
				team_id, owner_profile_id, space_id, space_generation, submission_id, idempotency_key,
				request_hash, intake, prior_context, new_event_indices, accepted_event_count, duplicate_event_count
			) VALUES (?, ?, ?, ?, ?, ?, 'sha256:' || repeat('a', 64), '{}'::jsonb, '[]'::jsonb, '[0]'::jsonb, 1, 0)
		`, key.TeamID, key.OwnerID, key.MemorySpaceID, key.MemorySpaceGeneration, id, id.String()).Error
	}))
	return id
}

// Only stable business-state metadata and counts are read from this disposable
// fixture. No hashes, provider payloads, request text or credentials are read.
func onboardingDurableFixtureState(t *testing.T, ctx context.Context, db *gorm.DB, rls storage.RLSHelper, teams []uuid.UUID) string {
	t.Helper()
	var snapshot string
	require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`
			WITH fixture_teams AS (SELECT id FROM teams WHERE id IN ?),
			fixture_members AS (SELECT id, status, maximum_grants, team_admin, updated_at
			                    FROM team_memberships WHERE team_id IN (SELECT id FROM fixture_teams))
			SELECT jsonb_build_object(
				'teams', (SELECT jsonb_agg(jsonb_build_array(id, status, deleted_at, updated_at) ORDER BY id) FROM teams WHERE id IN (SELECT id FROM fixture_teams)),
				'credentials', (SELECT jsonb_agg(jsonb_build_array(id, status, scopes, expires_at, revoked_at, updated_at) ORDER BY id)
				                FROM credentials WHERE team_id IN (SELECT id FROM fixture_teams)),
				'members', (SELECT jsonb_agg(to_jsonb(fixture_members) ORDER BY id) FROM fixture_members),
				'grants', (SELECT jsonb_agg(jsonb_build_array(membership_id, grant_name, source) ORDER BY membership_id, grant_name)
				           FROM membership_grants WHERE membership_id IN (SELECT id FROM fixture_members)),
				'spaces', (SELECT jsonb_agg(jsonb_build_array(id, kind, owner_membership_id, updated_at) ORDER BY id)
				           FROM memory_spaces WHERE team_id IN (SELECT id FROM fixture_teams)),
				'intake', (SELECT jsonb_agg(jsonb_build_array(submission_id, space_id, space_generation, result IS NULL) ORDER BY submission_id, space_id)
				           FROM session_submissions WHERE team_id IN (SELECT id FROM fixture_teams)),
				'session_events', (SELECT count(*) FROM session_events WHERE team_id IN (SELECT id FROM fixture_teams)),
				'session_receipts', (SELECT count(*) FROM session_submission_receipts WHERE team_id IN (SELECT id FROM fixture_teams)),
				'remember_attempts', (SELECT count(*) FROM remember_attempts WHERE team_id IN (SELECT id FROM fixture_teams)),
				'remember_ingests', (SELECT count(*) FROM knowledge_ingests WHERE team_id IN (SELECT id FROM fixture_teams)),
				'evidence', (SELECT count(*) FROM evidence_fragments WHERE team_id IN (SELECT id FROM fixture_teams)),
				'public_settings', (SELECT jsonb_agg(jsonb_build_array(key, value, updated_at) ORDER BY key) FROM app_config WHERE key IN (?, ?))
			)::text
		`, teams, domain.AppConfigPublicBaseURL, domain.AppConfigUpdateTimeKey).Row().Scan(&snapshot)
	}))
	return snapshot
}
