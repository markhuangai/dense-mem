//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSSORenewalProviderLocksPermitDirectoryForeignKeys(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	for _, operation := range []string{"activation", "status", "provider disable"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			var workers sync.WaitGroup
			t.Cleanup(func() { cancel(); workers.Wait() })
			repo := NewSSORepository(app, rls)
			provider := &domain.SSOProvider{Name: operation, Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://locks.example.test", ClientID: "browser", GroupsScopes: []string{}, Enabled: true}
			require.NoError(t, repo.CreateProvider(ctx, provider))
			directory := NewDirectoryIdentityRepository(app, rls)
			connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorObserve, GroupPattern: "^(?P<team>.+)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{}, MaxAutoTeams: 5, CredentialVersion: 1}
			require.NoError(t, directory.CreateDirectoryConnector(ctx, connector))
			done := make(chan error, 1)
			err := rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
				if _, _, err := directoryConnectorProvisioningTx(tx, connector.ID, true); err != nil {
					return err
				}
				var blocker int64
				if err := tx.Raw(`SELECT pg_backend_pid()`).Row().Scan(&blocker); err != nil {
					return err
				}
				workers.Add(1)
				go func() {
					defer workers.Done()
					switch operation {
					case "activation":
						done <- directory.ActivateDirectoryConnector(ctx, domain.DirectoryReconcilePlan{ProviderID: provider.ID, ConnectorID: connector.ID})
					case "status":
						done <- directory.SetDirectoryConnectorStatus(ctx, connector.ID, domain.DirectoryConnectorDisabled, nil)
					case "provider disable":
						provider.Enabled = false
						done <- repo.UpdateProvider(ctx, provider)
					}
				}()
				waitForOAuthASBlockedBackend(t, ctx, admin, blocker, done, operation)
				_, err := upsertDirectoryIdentityTx(tx, provider.ID, "new-employee", "new-employee", "new@example.test", "New employee", true, false)
				return err
			})
			require.NoError(t, err, "SCIM identity creation must not wait on the provider foreign key")
			require.NoError(t, <-done)
		})
	}
}

func TestSSORenewalGuardUsesDirectoryLockOrder(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var workers sync.WaitGroup
	t.Cleanup(func() { cancel(); workers.Wait() })
	repo := NewSSORepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-lock-order")
	subject, provider, _ := renewalSSOFixture(t, ctx, repo, team)
	directory := NewDirectoryIdentityRepository(app, rls)
	connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorObserve, GroupPattern: "^(?P<team>.+)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{}, MaxAutoTeams: 5, CredentialVersion: 1}
	require.NoError(t, directory.CreateDirectoryConnector(ctx, connector))
	check := publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	check.IdentityID, check.TeamID, check.Scopes = subject.IdentityID, subject.TeamID, []string{"read", "write"}
	guardCtx := contract.WithSSOEntitlementCheck(ctx, check)
	done := make(chan error, 1)
	err := rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		if _, _, err := directoryConnectorProvisioningTx(tx, connector.ID, true); err != nil {
			return err
		}
		var blocker int64
		if err := tx.Raw(`SELECT pg_backend_pid()`).Row().Scan(&blocker); err != nil {
			return err
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			done <- rls.WithSystemTx(guardCtx, app, func(tx *gorm.DB) error { return guardSSOCheckTx(guardCtx, tx) })
		}()
		waitForOAuthASBlockedBackend(t, ctx, admin, blocker, done, "entitlement guard")
		_, err := upsertDirectoryIdentityTx(tx, provider.ID, "", "employee", "updated@example.test", "Updated employee", true, false)
		return err
	})
	require.NoError(t, err, "SCIM must update the identity while the guard waits on its connector")
	require.NoError(t, <-done)
}

func TestSSOEntitlementCheckOrderingAndAuthorityIsolation(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewSSORepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-order")
	subject, created := oauthASSSOSubject(t, ctx, repo, team, "order")
	provider, err := repo.GetProvider(ctx, created.ID)
	require.NoError(t, err)
	identity, err := repo.GetIdentity(ctx, subject.IdentityID)
	require.NoError(t, err)
	mappings, err := repo.ListMappings(ctx, provider.ID)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	start := func() domain.SSOEntitlementCheck {
		c, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, AuthorityRevision: provider.AuthorityRevision, Subject: identity.Subject})
		require.NoError(t, err)
		return c
	}
	cache := func(check domain.SSOEntitlementCheck, status string) domain.SSOEntitlementCache {
		return domain.SSOEntitlementCache{Check: check, ProviderID: provider.ID, Subject: identity.Subject, Groups: []string{mappings[0].GroupID}, Status: status, CheckedAt: check.StartedAt, ExpiresAt: check.StartedAt.Add(time.Minute)}
	}
	grants := func() []string {
		var result pq.StringArray
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT dense_mem_sso_memory_grants(?,?)`, subject.TeamID, identity.ID).Row().Scan(&result)
		}))
		return result
	}
	old, newer := start(), start()
	require.Greater(t, newer.Order, old.Order)
	require.NoError(t, repo.SetEntitlementCache(ctx, cache(newer, "denied")))
	require.ErrorIs(t, repo.SetEntitlementCache(ctx, cache(old, "active")), contract.ErrSSOEntitlementSuperseded)
	require.Empty(t, grants())
	for _, status := range []string{"error", "denied"} {
		empty := cache(start(), status)
		empty.Groups = nil
		require.NoError(t, repo.SetEntitlementCache(ctx, empty))
		stored, err := repo.GetEntitlementCache(ctx, provider.ID, identity.Subject)
		require.NoError(t, err)
		require.Equal(t, status, stored.Status)
		require.Empty(t, stored.Groups)
		require.Empty(t, grants())
	}
	current := start()
	require.NoError(t, repo.SetEntitlementCache(ctx, cache(current, "active")))
	require.ErrorIs(t, repo.SetEntitlementCache(ctx, cache(newer, "denied")), contract.ErrSSOEntitlementSuperseded)
	require.Contains(t, grants(), "write")
	credentials := NewCredentialRepository(app, rls, nil)
	owned := createOwnedCredential(t, credentials, subject.TeamID, identity.ID, "renewal-owner")
	loaded, err := credentials.GetActiveByID(ctx, owned.ID)
	require.NoError(t, err)
	require.Contains(t, loaded.EffectiveMemoryGrants, "write")
	space, err := credentials.GetTeamSharedSpaceID(ctx, subject.TeamID)
	require.NoError(t, err)
	var generation int64
	require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT generation FROM memory_spaces WHERE id=?`, space).Row().Scan(&generation)
	}))
	actorCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: subject.TeamID, IdentityID: subject.IdentityID, MembershipID: subject.MembershipID, OwnerID: subject.OwnerID, Grants: []string{"read", "write"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: space, Kind: domain.MemorySpaceTeamShared, Generation: generation}}})
	mutation := func() error {
		return rls.WithTeamTx(actorCtx, app, subject.TeamID.String(), func(tx *gorm.DB) error {
			return storagepostgres.AuthorizeMemoryMutationTx(actorCtx, tx, subject.TeamID.String(), subject.OwnerID.String(), space.String(), generation)
		})
	}
	require.NoError(t, mutation())
	// The blocked result models provider I/O completing after a committed edit.
	delayed := start()
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() { <-release; done <- repo.SetEntitlementCache(ctx, cache(delayed, "active")) }()
	provider.GroupsEndpoint = "https://idp.example.test/users/{subject}/groups"
	require.NoError(t, repo.UpdateProvider(ctx, provider))
	close(release)
	require.ErrorIs(t, <-done, contract.ErrSSOEntitlementSuperseded)
	require.Empty(t, grants())
	loaded, err = credentials.GetActiveByID(ctx, owned.ID)
	require.NoError(t, err)
	require.Empty(t, loaded.EffectiveMemoryGrants)
	require.ErrorIs(t, mutation(), domain.ErrMemoryWriteDenied)
	winner, err := repo.GetEntitlementCache(ctx, provider.ID, identity.Subject)
	require.NoError(t, err)
	require.Equal(t, current.Order, winner.Check.Order)
	require.ErrorIs(t, repo.UpsertIdentity(contract.WithSSOEntitlementCheck(ctx, current), identity), contract.ErrSSOEntitlementSuperseded)
	_, err = repo.UpsertTeamMembershipForMapping(contract.WithSSOEntitlementCheck(ctx, current), *identity, *mappings[0], "stale")
	require.ErrorIs(t, err, contract.ErrSSOEntitlementSuperseded)
	// A different provider with the same external subject keeps its own decision.
	other := &domain.SSOProvider{ID: uuid.New(), Name: "other renewal", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://other.example.test", ClientID: "other", GroupsScopes: []string{}, Enabled: true}
	require.NoError(t, repo.CreateProvider(ctx, other))
	other, err = repo.GetProvider(ctx, other.ID)
	require.NoError(t, err)
	otherCheck, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: other.ID, Subject: identity.Subject, AuthorityRevision: other.AuthorityRevision})
	require.NoError(t, err)
	otherCache := domain.SSOEntitlementCache{Check: otherCheck, ProviderID: other.ID, Subject: identity.Subject, Groups: []string{"other"}, Status: "active", CheckedAt: otherCheck.StartedAt, ExpiresAt: otherCheck.StartedAt.Add(time.Minute)}
	require.NoError(t, repo.SetEntitlementCache(ctx, otherCache))
	provider.Enabled = false
	require.NoError(t, repo.UpdateProvider(ctx, provider))
	kept, err := repo.GetEntitlementCache(ctx, other.ID, identity.Subject)
	require.NoError(t, err)
	require.True(t, kept.ExpiresAt.After(time.Now()))
	require.Equal(t, []string{"other"}, kept.Groups)
}

func TestSSOProviderLookupPatchPreservesIndependentSettings(t *testing.T) {
	_, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewSSORepository(app, rls)
	provider := &domain.SSOProvider{Name: "lookup patch", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://id.example.test", IdentityClaim: "sub", ClientID: "browser", GroupsScopes: []string{}, Enabled: true, EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "p", OrganizationID: "o", CredentialAlias: "TEST"}}
	require.NoError(t, repo.CreateProvider(ctx, provider))
	first, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	revision := first.AuthorityRevision
	second := *first
	first.Name = "renamed"
	second.EntitlementLookup = &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "p2", OrganizationID: "o", CredentialAlias: "TEST"}
	require.NoError(t, repo.UpdateProviderSettings(ctx, &second, true, false))
	require.NoError(t, repo.UpdateProviderSettings(ctx, first, true, true))
	stored, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	require.Equal(t, "p2", stored.EntitlementLookup.ProjectID)
	require.Greater(t, stored.AuthorityRevision, revision)
}

func renewalSSOFixture(t *testing.T, ctx context.Context, repo *sSORepository, teamID string) (domain.OAuthGrantSubject, *domain.SSOProvider, domain.SSOGroupMapping) {
	t.Helper()
	provider := &domain.SSOProvider{Name: "renewal lifecycle", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://renewal.example.test", IdentityClaim: "sub", ClientID: "browser", GroupsScopes: []string{}, Enabled: true, EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "p", OrganizationID: "o", CredentialAlias: "FIRST"}}
	require.NoError(t, repo.CreateProvider(ctx, provider))
	stored, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	mapping := domain.SSOGroupMapping{ID: uuid.New(), ProviderID: provider.ID, TeamID: uuid.MustParse(teamID), GroupID: "reader", Scopes: []string{"read", "write"}, Role: "member", Enabled: true}
	require.NoError(t, repo.CreateMapping(ctx, &mapping))
	identity := domain.SSOIdentity{ProviderID: provider.ID, Subject: "employee", Active: true}
	require.NoError(t, repo.UpsertIdentity(ctx, &identity))
	membership, err := repo.UpsertTeamMembershipForMapping(ctx, identity, mapping, "employee")
	require.NoError(t, err)
	return domain.OAuthGrantSubject{AuthSource: domain.OAuthAuthSourceSSO, TeamID: membership.TeamID, IdentityID: identity.ID, MembershipID: membership.ID, OwnerID: membership.OwnerID, SSOProviderID: &stored.ID}, stored, mapping
}
func publishRenewalFixture(t *testing.T, ctx context.Context, repo *sSORepository, provider *domain.SSOProvider, subject string, groups []string) domain.SSOEntitlementCheck {
	t.Helper()
	check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, AuthorityRevision: provider.AuthorityRevision, Subject: subject})
	require.NoError(t, err)
	check.Source = "zitadel_project_roles"
	check.ExpiresAt = check.StartedAt.Add(time.Minute)
	require.NoError(t, repo.SetEntitlementCache(ctx, domain.SSOEntitlementCache{Check: check, ProviderID: provider.ID, Subject: subject, Groups: groups, Status: "active", CheckedAt: check.StartedAt, ExpiresAt: check.ExpiresAt}))
	return check
}

func TestSSORenewalTrustChangeRevokesButCredentialRotationPreserves(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	repo := NewSSORepository(app, rls)
	oauth := NewOAuthASRepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-trust")
	subject, provider, _ := renewalSSOFixture(t, ctx, repo, team)
	publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	client := createOAuthASTestClient(t, ctx, oauth)
	grant, _ := issueOAuthASTestGrant(t, ctx, oauth, client, subject)
	pending := createOAuthASTestCode(t, ctx, oauth, client, subject, time.Now().UTC())
	session := domain.SSOSession{SessionHash: oauthASTestHash(), ProviderID: provider.ID, IdentityID: subject.IdentityID, MembershipID: subject.MembershipID, OwnerID: subject.OwnerID, TeamID: subject.TeamID, CSRFHash: oauthASTestHash(), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: time.Now()}
	require.NoError(t, repo.CreateSession(ctx, session))
	provider.EntitlementLookup.CredentialAlias = "SECOND"
	require.NoError(t, repo.UpdateProvider(ctx, provider))
	requireOAuthASFamilyActive(t, ctx, admin, rls, grant.ID)
	kept, err := repo.GetSession(ctx, session.SessionHash)
	require.NoError(t, err)
	require.NotNil(t, kept)
	provider.EntitlementLookup.ProjectID = "another-project"
	require.NoError(t, repo.UpdateProvider(ctx, provider))
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, grant.ID, domain.OAuthRevokedUnderlyingAuth)
	kept, err = repo.GetSession(ctx, session.SessionHash)
	require.NoError(t, err)
	require.Nil(t, kept)
	require.Zero(t, countOAuthASRows(t, ctx, admin, rls, `SELECT count(*) FROM oauth_authorization_codes WHERE code_hash=?`, pending.CodeHash))
	provider.IssuerURL = "https://other-authority.example.test"
	err = repo.UpdateProvider(ctx, provider)
	var invalid *domain.SSOConfigurationError
	require.ErrorAs(t, err, &invalid)
}

func TestSSORenewalDirectoryTransitionsDiscardOldResults(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	repo := NewSSORepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-directory")
	subject, provider, _ := renewalSSOFixture(t, ctx, repo, team)
	old := publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{}, MaxAutoTeams: 5, CredentialVersion: 1}
	directory := NewDirectoryIdentityRepository(app, rls)
	require.NoError(t, directory.CreateDirectoryConnector(ctx, connector))
	var grants pq.StringArray
	require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT dense_mem_sso_memory_grants(?,?)`, subject.TeamID, subject.IdentityID).Row().Scan(&grants)
	}))
	require.Empty(t, grants)
	stale := domain.SSOEntitlementCache{Check: old, ProviderID: provider.ID, Subject: "employee", Groups: []string{"reader"}, Status: "active", CheckedAt: old.StartedAt, ExpiresAt: time.Now().Add(time.Minute)}
	require.ErrorIs(t, repo.SetEntitlementCache(ctx, stale), contract.ErrSSOEntitlementSuperseded)
	after, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	require.Greater(t, after.AuthorityRevision, old.AuthorityRevision)
	require.NoError(t, directory.SetDirectoryConnectorStatus(ctx, connector.ID, domain.DirectoryConnectorObserve, nil))
	disabled, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	require.Greater(t, disabled.AuthorityRevision, after.AuthorityRevision)
	cache, err := repo.GetEntitlementCache(ctx, provider.ID, "employee")
	require.NoError(t, err)
	require.False(t, cache.ExpiresAt.After(time.Now()))
	require.ErrorIs(t, repo.SetEntitlementCache(ctx, stale), contract.ErrSSOEntitlementSuperseded)
}

func TestSSORenewalOwnersScopesAndConcurrentPatch(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	repo := NewSSORepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-owners")
	first, provider, mapping := renewalSSOFixture(t, ctx, repo, team)
	second := domain.SSOIdentity{ProviderID: provider.ID, Subject: "other-employee", Active: true}
	require.NoError(t, repo.UpsertIdentity(ctx, &second))
	member, err := repo.UpsertTeamMembershipForMapping(ctx, second, mapping, "other employee")
	require.NoError(t, err)
	require.NotEqual(t, first.OwnerID, member.OwnerID)
	publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	publishRenewalFixture(t, ctx, repo, provider, second.Subject, []string{"reader"})
	credentials := NewCredentialRepository(app, rls, nil)
	one := createOwnedCredential(t, credentials, first.TeamID, first.IdentityID, "first owner")
	two := createOwnedCredential(t, credentials, first.TeamID, second.ID, "second owner")
	a, err := credentials.GetActiveByID(ctx, one.ID)
	require.NoError(t, err)
	b, err := credentials.GetActiveByID(ctx, two.ID)
	require.NoError(t, err)
	require.NotEqual(t, a.MemorySpaceID, b.MemorySpaceID)
	hidden, err := repo.GetSSOOwnedCredentialByID(ctx, first.TeamID, second.ID, one.ID)
	require.NoError(t, err)
	require.Nil(t, hidden)
	mapping.Scopes = []string{"read"}
	require.NoError(t, repo.UpdateMapping(ctx, &mapping))
	a, err = credentials.GetActiveByID(ctx, one.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, a.EffectiveMemoryGrants)
	left, right := *provider, *provider
	lookup := *provider.EntitlementLookup
	lookup.CredentialAlias = "ROTATED"
	right.EntitlementLookup = &lookup
	left.Name = "renamed"
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() { <-start; done <- repo.UpdateProviderSettings(ctx, &left, true, true) }()
	go func() { <-start; done <- repo.UpdateProviderSettings(ctx, &right, true, false) }()
	close(start)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	stored, err := repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	require.Equal(t, "ROTATED", stored.EntitlementLookup.CredentialAlias)
}

func TestSSORenewalIssuanceAndReplayKeepDatabaseFences(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	repo := NewSSORepository(app, rls)
	oauth := NewOAuthASRepository(app, rls)
	team := createLedgerTeam(t, admin, rls, "renewal-tokens")
	subject, provider, _ := renewalSSOFixture(t, ctx, repo, team)
	check := publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	check.IdentityID = subject.IdentityID
	check.TeamID = subject.TeamID
	check.Scopes = []string{"read", "write"}
	client := createOAuthASTestClient(t, ctx, oauth)
	grant, issued := issueOAuthASTestGrant(t, ctx, oauth, client, subject)
	provider.EntitlementLookup.CredentialAlias = "ROTATED"
	require.NoError(t, repo.UpdateProvider(ctx, provider))
	attempt := newOAuthASTestIssue(uuid.Nil, time.Now().UTC())
	attempt.SSOCheck = &check
	_, err := oauth.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, time.Now().UTC(), acceptOAuthASRefresh, attempt)
	require.ErrorIs(t, err, contract.ErrSSOEntitlementSuperseded)
	require.EqualValues(t, 1, countOAuthASRows(t, ctx, admin, rls, `SELECT count(*) FROM oauth_refresh_tokens WHERE token_hash=? AND used_at IS NULL`, issued.RefreshToken.TokenHash))
	provider, err = repo.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	fresh := publishRenewalFixture(t, ctx, repo, provider, "employee", []string{"reader"})
	fresh.IdentityID = subject.IdentityID
	fresh.TeamID = subject.TeamID
	fresh.Scopes = []string{"read", "write"}
	attempt.SSOCheck = &fresh
	_, err = oauth.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, time.Now().UTC(), acceptOAuthASRefresh, attempt)
	require.NoError(t, err)
	attempt.SSOCheck = &check
	_, err = oauth.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, time.Now().UTC(), acceptOAuthASRefresh, attempt)
	require.ErrorIs(t, err, domain.ErrOAuthRefreshReplayed)
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, grant.ID, domain.OAuthRevokedRefreshReplay)
	code := createOAuthASTestCode(t, ctx, oauth, client, subject, time.Now().UTC())
	type outcome struct {
		grant *domain.OAuthGrant
		err   error
	}
	results := make(chan outcome, 2)
	release := make(chan struct{})
	for range 2 {
		go func() {
			<-release
			issue := newOAuthASTestIssue(uuid.New(), time.Now().UTC())
			issue.SSOCheck = &fresh
			g, err := oauth.RedeemAuthorizationCode(ctx, code.CodeHash, time.Now().UTC(), acceptOAuthASCode, issue)
			results <- outcome{g, err}
		}()
	}
	close(release)
	successes, replays := 0, 0
	for range 2 {
		result := <-results
		if result.err == nil {
			successes++
		} else {
			require.ErrorIs(t, result.err, domain.ErrOAuthCodeReplayed)
			replays++
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, replays)
}

// Pause real repository calls so the test controls publication without replacing any decisions.
type sessionRaceStore struct {
	accessservice.SSOStore
	onValidation func() error
	beforeWrite  func(domain.SSOGroupMapping) error
	reads        int
}

func (r *sessionRaceStore) GetEntitlementCache(ctx context.Context, id uuid.UUID, subject string) (*domain.SSOEntitlementCache, error) {
	r.reads++
	if r.reads == 2 && r.onValidation != nil {
		if err := r.onValidation(); err != nil {
			return nil, err
		}
	}
	return r.SSOStore.GetEntitlementCache(ctx, id, subject)
}

func (r *sessionRaceStore) UpsertTeamMembershipForMapping(ctx context.Context, identity domain.SSOIdentity, mapping domain.SSOGroupMapping, name string) (*domain.Membership, error) {
	if err := r.beforeWrite(mapping); err != nil {
		return nil, err
	}
	return r.SSOStore.UpsertTeamMembershipForMapping(ctx, identity, mapping, name)
}

type sessionRaceSink struct {
	reasons     []any
	correlation string
}

func (sink *sessionRaceSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	if record.Message == "sso_session_reconciliation" && record.CorrelationID == sink.correlation {
		sink.reasons = append(sink.reasons, record.Attrs["reason_code"])
	}
	return nil
}

func TestSSOCurrentSessionSupersededReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pass   int
		reason string
		want   error
	}{
		{"replacement", 1, "revalidated", nil},
		{"no new rows", 2, "revalidated", nil},
		{"withdraw selected", 2, "denied", accessservice.ErrSSOAccessDenied},
		{"prior insert", 1, "revalidated", nil},
		{"switch", 1, "selection_changed", accessservice.ErrSSOSessionInvalid},
		{"outage", 1, "unavailable", accessservice.ErrSSOEntitlementRefreshStale},
		{"directory", 1, "denied", accessservice.ErrSSOAccessDenied},
		{"exhausted", 1, "exhausted", contract.ErrSSOEntitlementSuperseded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
			defer cleanup()
			cid := uuid.NewString()
			ctx, cancel := context.WithTimeout(correlation.WithID(t.Context(), cid), 30*time.Second)
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			repo := NewSSORepository(app, rls)
			selected, provider, base := renewalSSOFixture(t, ctx, repo, createLedgerTeam(t, admin, rls, "selected"))
			token := uuid.NewString()
			session := domain.SSOSession{SessionHash: accessservice.HashSSOToken(token), IdentityID: selected.IdentityID, ProviderID: provider.ID, TeamID: selected.TeamID, MembershipID: selected.MembershipID, OwnerID: selected.OwnerID, CSRFHash: accessservice.HashSSOToken(uuid.NewString()), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, repo.CreateSession(ctx, session))
			mapping := func(name string) domain.SSOGroupMapping {
				m := base
				m.ID = uuid.New()
				m.TeamID = uuid.MustParse(createLedgerTeam(t, admin, rls, name))
				m.GroupID = name
				return m
			}
			prior, stale, fresh := mapping("a-prior"), mapping("b-stale"), mapping("c-replacement")
			require.NoError(t, repo.CreateMapping(ctx, &fresh))
			other := domain.SSOIdentity{ProviderID: provider.ID, Subject: "other-employee", Active: true}
			require.NoError(t, repo.UpsertIdentity(ctx, &other))
			foreign, err := repo.UpsertTeamMembershipForMapping(ctx, other, fresh, "other")
			require.NoError(t, err)
			groups := []string{"reader", stale.GroupID}
			replacement := []string{"reader", fresh.GroupID}
			if tc.name == "prior insert" || tc.name == "switch" {
				require.NoError(t, repo.CreateMapping(ctx, &prior))
				groups = append(groups, prior.GroupID)
				replacement = append(replacement, prior.GroupID)
			}
			if tc.name == "withdraw selected" {
				replacement = []string{}
			}
			if tc.name == "no new rows" {
				replacement = []string{"reader"}
			}
			a := publishRenewalFixture(t, ctx, repo, provider, "employee", groups)
			store := &sessionRaceStore{SSOStore: repo}
			if tc.pass == 2 {
				store.onValidation = func() error { return repo.CreateMapping(ctx, &stale) }
			} else {
				require.NoError(t, repo.CreateMapping(ctx, &stale))
			}
			writing := make(chan string)
			resume := make(chan struct{}, 1)
			store.beforeWrite = func(m domain.SSOGroupMapping) error {
				if m.GroupID != stale.GroupID && !(tc.name == "exhausted" && m.GroupID == fresh.GroupID) {
					return nil
				}
				select {
				case writing <- m.GroupID:
				case <-ctx.Done():
					return ctx.Err()
				}
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			var logs bytes.Buffer
			logger := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector(token), &logs)
			sink := &sessionRaceSink{correlation: cid}
			require.NoError(t, logger.AttachSink(sink))
			svc := accessservice.NewSSOService(store, accessservice.SSOConfig{Logger: logger})
			var info *accessservice.SSOSessionInfo
			done := make(chan error, 1)
			workers.Go(func() { result, err := svc.CurrentSession(ctx, token); info = result; done <- err })
			publish := func(group string) int64 {
				t.Helper()
				select {
				case actual := <-writing:
					require.Equal(t, group, actual)
				case err := <-done:
					t.Fatalf("ended before guarded write: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if tc.name == "switch" {
					require.NoError(t, repo.UpdateSessionTeam(ctx, session.SessionHash, prior.TeamID))
				}
				tx := app.WithContext(ctx).Begin()
				require.NoError(t, tx.Error)
				defer tx.Rollback()
				var pid int64
				require.NoError(t, tx.Raw("SELECT pg_backend_pid()").Row().Scan(&pid))
				var order int64
				if tc.name == "directory" {
					connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{}, MaxAutoTeams: 5, CredentialVersion: 1}
					require.NoError(t, NewDirectoryIdentityRepository(tx, rls).CreateDirectoryConnector(ctx, connector))
				} else {
					check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, AuthorityRevision: provider.AuthorityRevision, Subject: "employee"})
					require.NoError(t, err)
					order = check.Order
					cache := domain.SSOEntitlementCache{ProviderID: provider.ID, Subject: "employee", Check: check, Groups: replacement, Status: "active", CheckedAt: check.StartedAt, ExpiresAt: check.StartedAt.Add(time.Minute)}
					if tc.name == "outage" {
						cache.Status = "error"
						cache.Error = "lookup_timeout"
						cache.Groups = nil
					}
					require.NoError(t, NewSSORepository(tx, rls).SetEntitlementCache(ctx, cache))
				}
				resume <- struct{}{}
				waitForOAuthASBlockedBackend(t, ctx, admin, pid, done, "guarded reconciliation")
				require.NoError(t, tx.Commit().Error)
				return order
			}
			b := publish(stale.GroupID)
			if tc.name == "exhausted" {
				publish(fresh.GroupID)
			}
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Nil(t, info)
			} else {
				require.NoError(t, err)
				require.Equal(t, selected.OwnerID, info.Selected.Membership.OwnerID)
				want := []uuid.UUID{selected.TeamID}
				if tc.name != "no new rows" {
					want = append(want, fresh.TeamID)
				}
				if tc.name == "prior insert" {
					want = append(want, prior.TeamID)
				}
				var got []uuid.UUID
				for _, team := range info.Teams {
					require.NotEqual(t, foreign.OwnerID, team.Membership.OwnerID)
					got = append(got, team.Membership.TeamID)
				}
				require.ElementsMatch(t, want, got)
			}
			rows, err := repo.ListTeamMembershipsForIdentity(ctx, selected.IdentityID)
			require.NoError(t, err)
			for _, row := range rows {
				require.NotEqual(t, stale.TeamID, row.Membership.TeamID)
			}
			require.Less(t, logs.Len(), 1<<20)
			require.NotContains(t, logs.String(), token)
			var events []map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var event map[string]any
				require.NoError(t, json.Unmarshal(line, &event))
				if event["correlation_id"] == cid && event["msg"] == "sso_session_reconciliation" {
					events = append(events, event)
				}
			}
			require.Equal(t, []any{"superseded", tc.reason}, sink.reasons)
			require.Len(t, events, 2)
			require.Equal(t, "superseded", events[0]["reason_code"])
			require.EqualValues(t, tc.pass, events[0]["pass"])
			require.EqualValues(t, a.Order, events[0]["check_order"])
			require.Equal(t, tc.reason, events[1]["reason_code"])
			require.EqualValues(t, 2, events[1]["attempt"])
			if tc.name != "switch" && tc.name != "directory" {
				require.EqualValues(t, b, events[1]["check_order"])
			}
		})
	}
}
