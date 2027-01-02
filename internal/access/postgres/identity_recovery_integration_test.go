//go:build integration

package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestControlIdentityRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiry := now.Add(time.Hour)
	team := createLedgerTeam(t, admin, rls, "control")
	subject, provider, mapping := renewalSSOFixture(t, ctx, NewSSORepository(db, rls), team)
	control := NewControlIdentityRepository(db, rls)
	retry := func(call func(*controlIdentityRepository) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return call(NewControlIdentityRepository(d, rls)) })
	}

	group := domain.ControlAdminGroup{ID: uuid.New(), ProviderID: provider.ID, GroupID: "ops", GroupName: "Operators", Enabled: true}
	require.Error(t, control.CreateControlAdminGroup(ctx, nil))
	require.Error(t, control.UpdateControlAdminGroup(ctx, &domain.ControlAdminGroup{}))
	retry(func(r *controlIdentityRepository) error { g := group; return r.CreateControlAdminGroup(ctx, &g) })
	wrong := group
	wrong.ProviderID = uuid.New()
	require.ErrorIs(t, control.UpdateControlAdminGroup(ctx, &wrong), access.ErrControlIdentityNotFound)
	require.ErrorIs(t, control.RetireControlAdminGroup(ctx, wrong.ProviderID, group.ID), access.ErrControlIdentityNotFound)
	group.GroupName = "On call"
	retry(func(r *controlIdentityRepository) error { g := group; return r.UpdateControlAdminGroup(ctx, &g) })
	var groups []*domain.ControlAdminGroup
	retry(func(r *controlIdentityRepository) error {
		var err error
		groups, err = r.ListControlAdminGroups(ctx, provider.ID)
		return err
	})
	require.Len(t, groups, 1)
	require.Equal(t, group.GroupName, groups[0].GroupName)
	require.True(t, groups[0].Enabled)
	require.Nil(t, groups[0].RetiredAt)

	state := domain.ControlOAuthState{StateHash: oauthASTestHash(), ProviderID: provider.ID, PKCEVerifier: "proof", Nonce: "nonce", CreatedAt: now, ExpiresAt: expiry}
	retry(func(r *controlIdentityRepository) error { return r.CreateControlOAuthState(ctx, state) })
	retry(func(r *controlIdentityRepository) error { return r.DeleteExpiredControlOAuthStates(ctx, now) })
	var consumed *domain.ControlOAuthState
	retry(func(r *controlIdentityRepository) error {
		var err error
		consumed, err = r.ConsumeControlOAuthState(ctx, state.StateHash)
		return err
	})
	require.NotNil(t, consumed)
	consumed.CreatedAt, consumed.ExpiresAt = consumed.CreatedAt.UTC(), consumed.ExpiresAt.UTC()
	require.Equal(t, &state, consumed)
	replay, err := control.ConsumeControlOAuthState(ctx, state.StateHash)
	require.NoError(t, err)
	require.Nil(t, replay)

	session := domain.ControlSession{SessionHash: oauthASTestHash(), ProviderID: provider.ID, IdentityID: subject.IdentityID, GroupIDs: []string{group.GroupID}, CSRFHash: oauthASTestHash(), ExpiresAt: expiry, CreatedAt: now, LastSeenAt: now}
	retry(func(r *controlIdentityRepository) error { return r.CreateControlSession(ctx, session) })
	retry(func(r *controlIdentityRepository) error { return r.DeleteExpiredControlSessions(ctx, now) })
	var stored *domain.ControlSession
	retry(func(r *controlIdentityRepository) error {
		var err error
		stored, err = r.GetControlSession(ctx, session.SessionHash)
		return err
	})
	require.NotNil(t, stored)
	stored.CreatedAt, stored.LastSeenAt, stored.ExpiresAt = stored.CreatedAt.UTC(), stored.LastSeenAt.UTC(), stored.ExpiresAt.UTC()
	require.Equal(t, &session, stored)
	retry(func(r *controlIdentityRepository) error { return r.RetireControlAdminGroup(ctx, provider.ID, group.ID) })
	groups, err = control.ListControlAdminGroups(ctx, provider.ID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.False(t, groups[0].Enabled)
	require.NotNil(t, groups[0].RetiredAt)
	retry(func(r *controlIdentityRepository) error { return r.DeleteControlSession(ctx, session.SessionHash) })
	stored, err = control.GetControlSession(ctx, session.SessionHash)
	require.NoError(t, err)
	require.Nil(t, stored)

	token, csrf := oauthASTestHash(), oauthASTestHash()
	retry(func(r *controlIdentityRepository) error { return r.CreateControlTokenSession(ctx, token, csrf, expiry) })
	got, deadline, err := control.GetControlTokenSession(ctx, token)
	require.NoError(t, err)
	require.Equal(t, csrf, got)
	require.True(t, deadline.Equal(expiry))
	retry(func(r *controlIdentityRepository) error { return r.DeleteControlTokenSession(ctx, token) })
	got, _, err = control.GetControlTokenSession(ctx, token)
	require.NoError(t, err)
	require.Empty(t, got)

	sso := NewSSORepository(db, rls)
	require.ErrorIs(t, sso.DeleteMapping(ctx, wrong.ProviderID, mapping.ID), gorm.ErrRecordNotFound)
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return NewSSORepository(d, rls).DeleteMapping(ctx, provider.ID, mapping.ID) })
	matches, err := sso.ListMappingsForGroups(ctx, provider.ID, []string{mapping.GroupID})
	require.NoError(t, err)
	require.Empty(t, matches)
}

func TestDirectoryProvisioningRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "manual")
	sso := NewSSORepository(db, rls)
	_, provider, mapping := renewalSSOFixture(t, ctx, sso, team)
	dir := NewDirectoryIdentityRepository(db, rls)
	retry := func(call func(*directoryIdentityRepository) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return call(NewDirectoryIdentityRepository(d, rls)) })
	}
	id := uuid.New()
	ent := domain.DirectoryRoleEntitlement{Role: "member", Scopes: []string{"read"}}
	c := domain.DirectoryConnector{ID: id, ProviderID: provider.ID, Status: domain.DirectoryConnectorObserve, GroupPattern: "^(?P<team>.+)Member$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"Member": ent}, MaxAutoTeams: 3, CredentialVersion: 1}
	require.Error(t, dir.CreateDirectoryConnector(ctx, nil))
	retry(func(r *directoryIdentityRepository) error { v := c; return r.CreateDirectoryConnector(ctx, &v) })
	duplicate := c
	duplicate.ID = uuid.New()
	require.ErrorIs(t, dir.CreateDirectoryConnector(ctx, &duplicate), access.ErrDirectoryResourceConflict)
	c.MaxAutoTeams = 4
	retry(func(r *directoryIdentityRepository) error { v := c; return r.UpdateDirectoryConnector(ctx, &v) })
	require.ErrorIs(t, dir.UpdateDirectoryConnector(ctx, &duplicate), access.ErrDirectoryResourceNotFound)
	require.ErrorIs(t, dir.SetDirectoryConnectorStatus(ctx, duplicate.ID, domain.DirectoryConnectorObserve, nil), sql.ErrNoRows)
	require.ErrorIs(t, dir.SetDirectoryCredentials(ctx, duplicate.ID, 1, "", "", ""), access.ErrDirectoryResourceNotFound)
	retry(func(r *directoryIdentityRepository) error {
		return r.SetDirectoryCredentials(ctx, id, 2, oauthASTestHash(), "sync", oauthASTestHash())
	})
	linked, err := dir.GetDirectoryConnectorByOAuthClientID(ctx, " sync ")
	require.NoError(t, err)
	require.Equal(t, id, linked.ID)
	require.Equal(t, 4, linked.MaxAutoTeams)
	require.Equal(t, 2, linked.CredentialVersion)
	missing, err := dir.GetDirectoryConnectorByOAuthClientID(ctx, " ")
	require.NoError(t, err)
	require.Nil(t, missing)
	var connectors []*domain.DirectoryConnector
	retry(func(r *directoryIdentityRepository) error {
		var err error
		connectors, err = r.ListDirectoryConnectors(ctx)
		return err
	})
	require.Len(t, connectors, 1)
	token := oauthASTestHash()
	retry(func(r *directoryIdentityRepository) error {
		return r.CreateDirectoryOAuthToken(ctx, id, token, time.Now().Add(time.Hour))
	})
	retry(func(r *directoryIdentityRepository) error {
		return r.DeleteExpiredDirectoryOAuthTokens(ctx, time.Now())
	})
	var valid bool
	retry(func(r *directoryIdentityRepository) error {
		var err error
		valid, err = r.GetDirectoryOAuthToken(ctx, id, token)
		return err
	})
	require.True(t, valid)
	retry(func(r *directoryIdentityRepository) error {
		return r.SetDirectoryCredentials(ctx, id, 3, oauthASTestHash(), "sync", oauthASTestHash())
	})
	valid, err = dir.GetDirectoryOAuthToken(ctx, id, token)
	require.NoError(t, err)
	require.False(t, valid, "credential rotation must invalidate the issued token")

	u := domain.DirectoryUser{ConnectorID: id, ExternalID: "a", UserName: "member@example.test", Email: "member@example.test", Active: true}
	var user *domain.DirectoryUser
	retry(func(r *directoryIdentityRepository) error {
		var err error
		user, err = r.CreateDirectoryUser(ctx, u)
		return err
	})
	_, err = dir.CreateDirectoryUser(ctx, u)
	require.ErrorIs(t, err, access.ErrDirectoryResourceConflict)
	g := domain.DirectoryGroup{ConnectorID: id, ExternalID: "engineering", DisplayName: "EngineeringMember", Active: true}
	var group *domain.DirectoryGroup
	retry(func(r *directoryIdentityRepository) error {
		var err error
		group, err = r.CreateDirectoryGroupWithMembers(ctx, g, []uuid.UUID{user.ID})
		return err
	})
	require.Error(t, dir.ReplaceDirectoryGroupMembers(ctx, id, group.ID, []uuid.UUID{uuid.New()}))
	var snapshot *domain.DirectoryConnectorSnapshot
	read := func(r *directoryIdentityRepository) error {
		var err error
		snapshot, err = r.DirectoryConnectorSnapshot(ctx, id)
		return err
	}
	retry(read)
	require.Len(t, snapshot.Users, 1)
	require.Len(t, snapshot.Groups, 1)
	require.Len(t, snapshot.Groups[0].Members, 1)
	require.Equal(t, user.ID, snapshot.Groups[0].Members[0].ID)
	require.Len(t, snapshot.ManualMappings, 1)
	require.Equal(t, mapping.ID, snapshot.ManualMappings[0].ID)
	_, err = dir.DirectoryConnectorSnapshot(ctx, duplicate.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	updated := *user
	updated.DisplayName = "Member A"
	conflict := updated
	conflict.ExternalID = "different"
	_, err = dir.UpsertDirectoryUser(ctx, conflict)
	require.ErrorIs(t, err, access.ErrDirectoryResourceConflict)
	retry(func(r *directoryIdentityRepository) error { _, err := r.UpsertDirectoryUser(ctx, updated); return err })
	retry(func(r *directoryIdentityRepository) error {
		user, err = r.GetDirectoryUser(ctx, id, updated.ID)
		return err
	})
	require.Equal(t, updated.DisplayName, user.DisplayName)
	var users []*domain.DirectoryUser
	retry(func(r *directoryIdentityRepository) error { users, err = r.ListDirectoryUsers(ctx, id); return err })
	require.Len(t, users, 1)
	require.Equal(t, user.ID, users[0].ID)
	var total int
	retry(func(r *directoryIdentityRepository) error {
		users, total, err = r.ListDirectoryUsersPage(ctx, id, domain.DirectoryPageRequest{FilterField: "userName", FilterValue: user.UserName, Limit: 1})
		return err
	})
	require.Equal(t, 1, total)
	require.Len(t, users, 1)
	foreign, err := dir.GetDirectoryUser(ctx, duplicate.ID, user.ID)
	require.NoError(t, err)
	require.Nil(t, foreign)
	groupUpdate := *group
	retry(func(r *directoryIdentityRepository) error {
		_, err := r.UpsertDirectoryGroupWithMembers(ctx, groupUpdate, []uuid.UUID{user.ID})
		return err
	})
	retry(func(r *directoryIdentityRepository) error {
		group, err = r.GetDirectoryGroup(ctx, id, groupUpdate.ID)
		return err
	})
	require.Len(t, group.Members, 1)
	var groups []*domain.DirectoryGroup
	retry(func(r *directoryIdentityRepository) error { groups, err = r.ListDirectoryGroups(ctx, id); return err })
	require.Len(t, groups, 1)
	retry(func(r *directoryIdentityRepository) error {
		groups, total, err = r.ListDirectoryGroupsPage(ctx, id, domain.DirectoryPageRequest{FilterField: "displayName", FilterValue: group.DisplayName, Limit: 1})
		return err
	})
	require.Equal(t, 1, total)
	require.Len(t, groups, 1)
	require.Equal(t, group.ID, groups[0].ID)
	require.NoError(t, read(dir))

	assigned := uuid.New()
	plan := domain.DirectoryReconcilePlan{ConnectorID: id, ProviderID: provider.ID, ReconcileVersion: snapshot.Connector.ReconcileVersion,
		DirectoryIdentityIDs: []uuid.UUID{user.IdentityID},
		Bindings:             []domain.DirectoryBindingAction{{GroupID: group.ID, GroupExternalID: g.ExternalID, TeamID: assigned, TeamName: "Engineering", CreateTeam: true, Origin: domain.DirectoryBindingCreated, Entitlement: ent}},
		ProfileGrants:        []domain.DirectoryProfileGrant{{IdentityID: user.IdentityID, TeamID: assigned, Subject: user.ExternalID, Email: user.Email, GroupExternalID: g.ExternalID, Entitlement: ent}}}
	retry(func(r *directoryIdentityRepository) error { return r.ActivateDirectoryConnector(ctx, plan) })
	require.NoError(t, read(dir))
	require.Equal(t, domain.DirectoryConnectorActive, snapshot.Connector.Status)
	require.Len(t, snapshot.Bindings, 1)
	require.Equal(t, assigned, snapshot.Bindings[0].TeamID)
	enabled, err := sso.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, assigned, g.ExternalID)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Error(t, dir.ActivateDirectoryConnector(ctx, plan))
	retry(func(r *directoryIdentityRepository) error {
		return r.SetDirectoryConnectorStatus(ctx, id, domain.DirectoryConnectorDisabled, nil)
	})
	require.NoError(t, read(dir))
	require.Equal(t, domain.DirectoryConnectorDisabled, snapshot.Connector.Status)
	require.Len(t, snapshot.ManualMappings, 1)
}

func TestTeamKeyRevocationRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := domain.Team{ID: uuid.New(), Name: "revocation"}
	teams := NewTeamRepository(db, rls)
	retry := func(op func(*teamRepository) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return op(NewTeamRepository(d, rls)) })
	}
	retry(func(r *teamRepository) error { v := team; return r.Create(ctx, &v) })
	var exists bool
	var err error
	retry(func(r *teamRepository) error { exists, err = r.NameExists(ctx, "REVOCATION"); return err })
	require.True(t, exists)
	var list []*domain.Team
	retry(func(r *teamRepository) error { list, err = r.List(ctx, 10, 0); return err })
	require.Len(t, list, 1)
	require.Equal(t, team.ID, list[0].ID)
	var count int64
	retry(func(r *teamRepository) error { count, err = r.Count(ctx); return err })
	require.EqualValues(t, 1, count)
	key := domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: "service", KeyHash: oauthASTestHash(), KeyPrefix: "dm_" + oauthASTestHash()[:20], KeySuffix: "suffix", Scopes: []string{"read", "write"}, RateLimit: 60}
	credentials := func(d *gorm.DB) *credentialRepository { return NewCredentialRepository(d, rls, nil) }
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { v := key; return credentials(d).CreateCredential(ctx, &v) })
	keys := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.Credential, error) { return credentials(d).ListByTeam(ctx, team.ID, 10, 0) })
	require.Len(t, keys, 1)
	require.Equal(t, key.ID, keys[0].ID)
	require.EqualValues(t, 1, testfixture.RetriedResult(t, db, func(d *gorm.DB) (int64, error) { return credentials(d).CountByTeam(ctx, team.ID) }))
	retry(func(r *teamRepository) error { count, err = r.CountActiveKeys(ctx, team.ID); return err })
	require.EqualValues(t, 1, count)
	require.EqualValues(t, 1, testfixture.RetriedResult(t, db, func(d *gorm.DB) (int64, error) {
		return credentials(d).UpdateNameForTeam(ctx, team.ID, key.ID, "renamed")
	}))
	active := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.Credential, error) { return credentials(d).GetActiveByID(ctx, key.ID) })
	require.Equal(t, "renamed", active.Name)

	shared := testfixture.RetriedResult(t, db, func(d *gorm.DB) (uuid.UUID, error) { return credentials(d).GetTeamSharedSpaceID(ctx, team.ID) })
	require.NotEqual(t, uuid.Nil, shared)
	require.Equal(t, active.TeamSharedSpaceID, shared)
	require.EqualValues(t, 1, testfixture.RetriedResult(t, db, func(d *gorm.DB) (int64, error) {
		return credentials(d).UpdateRoleForTeam(ctx, team.ID, key.ID, "manager", key.Scopes)
	}))
	require.EqualValues(t, 1, testfixture.RetriedResult(t, db, func(d *gorm.DB) (int64, error) {
		return credentials(d).UpdateScopesForTeam(ctx, team.ID, key.ID, []string{"read"})
	}))
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return credentials(d).TouchLastUsed(ctx, key.ID) })
	changed := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.Credential, error) {
		return credentials(d).GetByIDForTeam(ctx, team.ID, key.ID)
	})
	require.Equal(t, []string{"read"}, changed.Scopes)
	require.Equal(t, "manager", changed.Role)
	require.NotNil(t, changed.LastUsedAt)
	oauth := NewOAuthASRepository(db, rls)
	client := createOAuthASTestClient(t, ctx, oauth)
	subject := oauthASTeamKeySubject(t, ctx, admin, rls, team.ID.String(), key.ID.String())
	previous, _ := issueOAuthASTestGrant(t, ctx, oauth, client, subject)
	hash, prefix := oauthASTestHash(), "dm_"+oauthASTestHash()[:20]
	rotation := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.Credential, error) {
		return credentials(d).RotateForTeam(ctx, team.ID, key.ID, hash, prefix, "rotate", nil, access.Rotation{Revision: changed.KeyRevision})
	})
	require.Equal(t, active.OwnerID, rotation.OwnerID)
	require.Nil(t, rotation.LastUsedAt)
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, previous.ID, domain.OAuthRevokedKeyRotated)
	old, err := credentials(db).GetActiveByPrefix(ctx, key.KeyPrefix)
	require.NoError(t, err)
	require.Nil(t, old)
	fresh := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.Credential, error) { return credentials(d).GetActiveByPrefix(ctx, prefix) })
	require.Equal(t, key.ID, fresh.ID)
	require.Equal(t, changed.Scopes, fresh.Scopes)
	grant, issue := issueOAuthASTestGrant(t, ctx, oauth, client, subject)
	now := time.Now().UTC()
	next := newOAuthASTestIssue(uuid.Nil, now.Add(time.Minute))
	next.Scopes = []string{"read"}
	rotated := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.OAuthGrant, error) {
		return NewOAuthASRepository(d, rls).RotateRefreshToken(ctx, issue.RefreshToken.TokenHash, now.Add(time.Minute), acceptOAuthASRefresh, next)
	})
	require.Equal(t, grant.ID, rotated.ID)
	require.Equal(t, next.Scopes, rotated.Scopes)
	family := readOAuthASFamily(t, ctx, admin, rls, grant.ID)
	require.False(t, family.Revoked)
	// Consumed tokens remain unrevoked for replay detection.
	require.EqualValues(t, 1, countOAuthASRows(t, ctx, admin, rls, "SELECT count(*) FROM oauth_refresh_tokens WHERE grant_id=$1 AND revoked_at IS NULL AND used_at IS NULL", grant.ID))
	require.EqualValues(t, 2, family.Refresh)
	// Revocation and cross-team actor reconciliation commit separately.
	revoked, err := credentials(db).RevokeForTeam(ctx, team.ID, key.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, revoked)
	family = readOAuthASFamily(t, ctx, admin, rls, grant.ID)
	require.True(t, family.Revoked)
	require.Zero(t, family.ActiveAccess)
	require.Zero(t, family.ActiveRefresh)
	other := createLedgerTeam(t, admin, rls, "surviving-team")
	archived := uuid.MustParse(createLedgerTeam(t, admin, rls, "temporary-team"))
	retry(func(r *teamRepository) error { return deleteFixtureTeam(ctx, r, archived) })
	require.ErrorIs(t, deleteFixtureTeam(ctx, teams, archived), access.ErrTeamNotFound)
	retry(func(r *teamRepository) error { return deleteFixtureTeam(ctx, r, team.ID) })
	require.ErrorIs(t, deleteFixtureTeam(ctx, teams, team.ID), access.ErrTeamNotFound)
	require.Zero(t, countOAuthASRows(t, ctx, admin, rls, "SELECT count(*) FROM oauth_grants WHERE id=$1", grant.ID))
	survivor, err := teams.GetByID(ctx, uuid.MustParse(other))
	require.NoError(t, err)
	require.Equal(t, "surviving-team", survivor.Name)
}
