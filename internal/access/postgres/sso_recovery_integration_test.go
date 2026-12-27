//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

// A retry must preserve the subject binding, single-use login state and the
// revocation boundary when the authority changes after credentials are issued.
func TestSSOAuthorityRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "authority-recovery"))
	repo := func(d *gorm.DB) *sSORepository { return NewSSORepository(d, rls) }
	write := func(op func(*sSORepository) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return op(repo(d)) })
	}
	providerID := uuid.New()
	write(func(r *sSORepository) error {
		return r.CreateProvider(ctx, &domain.SSOProvider{ID: providerID, Name: "recovery", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://recovery.example.test", IdentityClaim: "sub", ClientID: "browser", GroupsScopes: []string{}, Enabled: true, EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "project", OrganizationID: "org", CredentialAlias: "FIRST"}})
	})
	p := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOProvider, error) { return repo(d).GetProvider(ctx, providerID) })
	require.True(t, p.Enabled)
	m := domain.SSOGroupMapping{ID: uuid.New(), ProviderID: p.ID, TeamID: team, GroupID: "operators", Scopes: []string{"read"}, Role: "member", Enabled: true}
	write(func(r *sSORepository) error { copy := m; return r.CreateMapping(ctx, &copy) })
	m.Scopes = []string{"read", "write"}
	write(func(r *sSORepository) error { copy := m; return r.UpdateMapping(ctx, &copy) })
	mappings := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.SSOGroupMapping, error) {
		return repo(d).ListMappingsForGroups(ctx, p.ID, []string{m.GroupID})
	})
	require.Len(t, mappings, 1)
	require.ElementsMatch(t, m.Scopes, mappings[0].Scopes)

	identity := domain.SSOIdentity{ProviderID: p.ID, Subject: "employee", ExternalID: "account-a", Active: true}
	write(func(r *sSORepository) error { copy := identity; return r.UpsertIdentity(ctx, &copy) })
	employee := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOIdentity, error) {
		return repo(d).GetIdentityByProviderSubject(ctx, p.ID, identity.Subject)
	})
	require.Equal(t, identity.ExternalID, employee.ExternalID)
	require.NoError(t, repo(db).UpsertIdentity(ctx, &domain.SSOIdentity{ProviderID: p.ID, Subject: "other", ExternalID: "account-b"}))
	require.ErrorIs(t, repo(db).UpsertIdentity(ctx, &domain.SSOIdentity{ProviderID: p.ID, Subject: identity.Subject, ExternalID: "account-b"}), ErrSSOIdentityConflict)
	member := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.Membership, error) {
		return repo(d).UpsertTeamMembershipForMapping(ctx, *employee, m, "employee")
	})
	teams := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.SSOTeamMembership, error) {
		return repo(d).ListTeamMembershipsForIdentity(ctx, employee.ID)
	})
	require.Len(t, teams, 1)
	require.Equal(t, member.ID, teams[0].Membership.ID)
	require.Equal(t, team, member.TeamID)
	owner := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOTeamMembership, error) {
		return repo(d).GetTeamMembershipByOwnerID(ctx, member.OwnerID)
	})
	require.Equal(t, member.ID, owner.Membership.ID)
	now := time.Now().UTC()
	state := domain.SSOOAuthState{StateHash: oauthASTestHash(), ProviderID: p.ID, PKCEVerifier: oauthASTestHash(), Nonce: oauthASTestHash(), RedirectPath: "/", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	write(func(r *sSORepository) error { return r.CreateOAuthState(ctx, state) })
	used := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOOAuthState, error) {
		return repo(d).ConsumeOAuthState(ctx, state.StateHash)
	})
	require.Equal(t, state.Nonce, used.Nonce)
	replay, err := repo(db).ConsumeOAuthState(ctx, state.StateHash)
	require.NoError(t, err)
	require.Nil(t, replay)
	check := testfixture.RetriedResult(t, db, func(d *gorm.DB) (domain.SSOEntitlementCheck, error) {
		return repo(d).StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: p.ID, Subject: employee.Subject, AuthorityRevision: p.AuthorityRevision})
	})
	check.Source = "zitadel_project_roles"
	check.ExpiresAt = check.StartedAt.Add(time.Minute)
	cache := domain.SSOEntitlementCache{Check: check, ProviderID: p.ID, Subject: employee.Subject, Groups: []string{m.GroupID}, Status: "active", CheckedAt: check.StartedAt, ExpiresAt: check.ExpiresAt}
	write(func(r *sSORepository) error { return r.SetEntitlementCache(ctx, cache) })
	current := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOEntitlementCache, error) {
		return repo(d).GetEntitlementCache(ctx, p.ID, employee.Subject)
	})
	require.Equal(t, cache.Groups, current.Groups)

	oauth := NewOAuthASRepository(db, rls)
	subject := domain.OAuthGrantSubject{AuthSource: domain.OAuthAuthSourceSSO, TeamID: team, IdentityID: employee.ID, MembershipID: member.ID, OwnerID: member.OwnerID, SSOProviderID: &p.ID}
	grant, _ := issueOAuthASTestGrant(t, ctx, oauth, createOAuthASTestClient(t, ctx, oauth), subject)
	session := domain.SSOSession{SessionHash: oauthASTestHash(), ProviderID: p.ID, IdentityID: employee.ID, MembershipID: member.ID, OwnerID: member.OwnerID, TeamID: team, CSRFHash: oauthASTestHash(), CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now}
	write(func(r *sSORepository) error { return r.CreateSession(ctx, session) })
	// Expiry and explicit logout must affect only the selected sessions.
	expiring, loggedOut := session, session
	expiring.SessionHash, expiring.ExpiresAt = oauthASTestHash(), now.Add(time.Minute)
	loggedOut.SessionHash = oauthASTestHash()
	require.NoError(t, repo(db).CreateSession(ctx, expiring))
	require.NoError(t, repo(db).CreateSession(ctx, loggedOut))
	write(func(r *sSORepository) error { return r.DeleteExpiredSessions(ctx, now.Add(2*time.Minute)) })
	remaining, err := repo(db).GetSession(ctx, loggedOut.SessionHash)
	require.NoError(t, err)
	require.NotNil(t, remaining)
	write(func(r *sSORepository) error { return r.DeleteSession(ctx, loggedOut.SessionHash) })
	for _, hash := range []string{expiring.SessionHash, loggedOut.SessionHash} {
		got, err := repo(db).GetSession(ctx, hash)
		require.NoError(t, err)
		require.Nil(t, got)
	}
	require.ErrorIs(t, repo(db).UpdateSessionTeam(ctx, session.SessionHash, uuid.New()), gorm.ErrRecordNotFound)
	write(func(r *sSORepository) error { return r.UpdateSessionTeam(ctx, session.SessionHash, team) })
	before := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.SSOSession, error) { return repo(d).GetSession(ctx, session.SessionHash) })
	require.Equal(t, member.ID, before.MembershipID)
	write(func(r *sSORepository) error {
		copy, lookup := *p, *p.EntitlementLookup
		lookup.ProjectID = "new-project"
		copy.EntitlementLookup = &lookup
		return r.UpdateProviderSettings(ctx, &copy, true, false)
	})
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, grant.ID, domain.OAuthRevokedUnderlyingAuth)
	require.ErrorIs(t, repo(db).SetEntitlementCache(ctx, cache), access.ErrSSOEntitlementSuperseded)
	after, err := repo(db).GetSession(ctx, session.SessionHash)
	require.NoError(t, err)
	require.Nil(t, after)
	write(func(r *sSORepository) error { return r.DeleteMapping(ctx, p.ID, m.ID) })
	visible := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.SSOGroupMapping, error) { return repo(d).ListMappings(ctx, p.ID) })
	require.Empty(t, visible)
	write(func(r *sSORepository) error { return r.DeleteProvider(ctx, p.ID) })
	enabled := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.SSOProvider, error) { return repo(d).ListEnabledProviders(ctx) })
	for _, provider := range enabled {
		require.NotEqual(t, p.ID, provider.ID)
	}
}
