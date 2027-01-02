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
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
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
	t.Run("moving a grant never deletes employee memory", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		repo := NewSSORepository(app, rls)
		subject, provider, mapping := renewalSSOFixture(t, ctx, repo, createLedgerTeam(t, admin, rls, "finance"))
		publishRenewalFixture(t, ctx, repo, provider, "employee", []string{mapping.GroupID})
		keys := NewCredentialRepository(app, rls, nil)
		key := createOwnedCredential(t, keys, subject.TeamID, subject.IdentityID, "finance-key")
		seedPrivateMemoryIngest(t, admin, rls, subject.TeamID, key.ID, key.MemorySpaceID, "finance note")
		destination := uuid.MustParse(createLedgerTeam(t, admin, rls, "engineering"))
		for _, team := range []uuid.UUID{destination, subject.TeamID} {
			mapping.TeamID = team
			require.NoError(t, repo.UpdateMapping(ctx, &mapping))
			check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, AuthorityRevision: provider.AuthorityRevision, Subject: "employee"})
			require.NoError(t, err)
			check.CompleteGroups = true
			require.NoError(t, repo.SetEntitlementCache(ctx, domain.SSOEntitlementCache{Check: check, ProviderID: provider.ID, Subject: "employee", Groups: []string{mapping.GroupID}, Status: "active", CheckedAt: check.StartedAt, ExpiresAt: check.StartedAt.Add(time.Hour)}))
			var intact, allowed bool
			require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
				return tx.Raw(`SELECT m.ended_at IS NULL AND c.status='active' AND EXISTS(SELECT FROM knowledge_ingests WHERE space_id=$3)
 AND NOT EXISTS(SELECT FROM private_retirement_intents WHERE team_id=m.team_id),
 'read'=ANY(dense_mem_sso_memory_grants(m.team_id,m.actor_identity_id))
 FROM team_memberships m JOIN credentials c ON c.owner_membership_id=m.id WHERE m.id=$1 AND c.id=$2`,
					subject.MembershipID, key.ID, key.MemorySpaceID).Row().Scan(&intact, &allowed)
			}))
			require.True(t, intact)
			require.Equal(t, team == subject.TeamID, allowed)
		}
	})
	t.Run("old confirmation cannot delete a replacement", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		ctx := t.Context()
		repo := NewSSORepository(app, rls)
		_, provider, mapping := renewalSSOFixture(t, ctx, repo, createLedgerTeam(t, admin, rls, "replacement"))
		current, err := repo.ListMappings(ctx, provider.ID)
		require.NoError(t, err)
		require.Len(t, current, 1)
		reviewed := contract.WithMappingRevision(ctx, contract.MappingRevision{TeamID: mapping.TeamID, UpdatedAt: current[0].UpdatedAt})
		// An invalid text value fails the audit insert after updating the mapping.
		invalid := contract.WithMappingActor(reviewed, contract.MappingActor{CorrelationID: "invalid\x00audit"})
		require.Error(t, repo.DeleteMapping(invalid, provider.ID, mapping.ID))
		require.NoError(t, repo.DeleteMapping(reviewed, provider.ID, mapping.ID))
		replacement := mapping
		replacement.ID = uuid.New()
		require.NoError(t, repo.CreateMapping(ctx, &replacement))
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			var continuity bool
			err := tx.Raw(`SELECT count(*)=3 AND bool_or(metadata->>'from'='deleted' AND metadata->>'to'='enabled') FROM audit_log WHERE entity_type='sso_group_mapping' AND entity_id=?`, mapping.ID).Row().Scan(&continuity)
			require.NoError(t, err)
			require.True(t, continuity)
			return nil
		}))
		require.Equal(t, mapping.ID, replacement.ID)
		require.ErrorIs(t, repo.DeleteMapping(reviewed, provider.ID, mapping.ID), contract.ErrStaleMapping)
		active, err := repo.ListMappingsForGroups(ctx, provider.ID, []string{mapping.GroupID})
		require.NoError(t, err)
		require.Len(t, active, 1)
	})
	t.Run("last grant and rejoin", checkFinalGrant)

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
	require.Equal(t, []string{"read"}, loaded.EffectiveMemoryGrants)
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
	require.NoError(t, repo.UpdateProviderSettings(ctx, &second, false))
	require.NoError(t, repo.UpdateProviderSettings(ctx, first, true))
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
	t.Run("live manager grant required even when read and write survive", func(t *testing.T) {
		manager := mapping
		manager.ID, manager.GroupID, manager.Role = uuid.New(), "managers", "manager"
		require.NoError(t, repo.CreateMapping(ctx, &manager))
		alternate := manager
		alternate.ID, alternate.GroupID = uuid.New(), "other-managers"
		require.NoError(t, repo.CreateMapping(ctx, &alternate))
		identity, err := repo.GetIdentity(ctx, first.IdentityID)
		require.NoError(t, err)
		_, err = repo.UpsertTeamMembershipForMapping(ctx, *identity, manager, "employee")
		require.NoError(t, err)
		publishRenewalFixture(t, ctx, repo, provider, identity.Subject, []string{manager.GroupID, alternate.GroupID})
		keys := NewCredentialRepository(app, rls, privacy.NewCredentialDeletionRepository(app, rls))
		session := employeeTestContext(t, keys, first.TeamID, first.IdentityID)
		actor, _ := requestctx.ActorFromContext(session)
		actor.Role, actor.Grants = "manager", manager.Scopes
		session = requestctx.WithActor(session, actor)
		create := func(name string) (*domain.Credential, error) {
			key := &domain.Credential{TeamID: first.TeamID, Name: name, KeyHash: uuid.NewString(), KeyPrefix: uuid.NewString()[:20], Role: "member", Scopes: manager.Scopes}
			return key, keys.CreateCredential(session, key)
		}
		manager.Role = "member"
		require.NoError(t, repo.UpdateMapping(ctx, &manager))
		target, err := create("alternate manager")
		require.NoError(t, err)
		alternate.Role = "member"
		require.NoError(t, repo.UpdateMapping(ctx, &alternate))
		_, err = create("no longer manager")
		require.ErrorIs(t, err, contract.ErrSSOEntitlementSuperseded)
		svc := accessservice.NewCredentialService(keys, nil, nil, nil)
		conflict := func(err error) {
			t.Helper()
			var api *httperr.APIError
			require.ErrorAs(t, err, &api)
			require.Equal(t, 409, httperr.HTTPStatusCode(api.Code))
		}
		_, err = svc.UpdateNameForTeam(session, first.TeamID, target.ID, "changed", nil, "manager", "", "")
		conflict(err)
		_, err = svc.UpdateScopesForTeam(session, first.TeamID, target.ID, []string{"read"}, nil, "manager", "", "")
		conflict(err)
		conflict(svc.DeleteForTeam(session, first.TeamID, target.ID, nil, "manager", "", ""))
		intact, err := keys.GetActiveByID(ctx, target.ID)
		require.NoError(t, err)
		require.NotNil(t, intact)
		require.Equal(t, target.Name, intact.Name)
		require.Equal(t, target.Scopes, intact.Scopes)
		_, err = repo.UpsertTeamMembershipForMapping(ctx, *identity, mapping, "employee")
		require.NoError(t, err)
	})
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
	go func() { <-start; done <- repo.UpdateProviderSettings(ctx, &left, true) }()
	go func() { <-start; done <- repo.UpdateProviderSettings(ctx, &right, false) }()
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

func checkFinalGrant(t *testing.T) {
	for _, mode := range []string{"complete", "partial", "expired"} {
		t.Run("first login "+mode, func(t *testing.T) {
			admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
			defer cleanup()
			ctx := t.Context()
			repo := NewSSORepository(app, rls)
			other, provider, b := renewalSSOFixture(t, ctx, repo, createLedgerTeam(t, admin, rls, "login-order"))
			a := b
			a.ID, a.GroupID = uuid.New(), "first-login"
			require.NoError(t, repo.CreateMapping(ctx, &a))
			identity := domain.SSOIdentity{ProviderID: provider.ID, Subject: "new-employee", Active: true}
			check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: identity.Subject, AuthorityRevision: provider.AuthorityRevision})
			require.NoError(t, err)
			check.CompleteGroups = mode != "partial"
			check.ExpiresAt = check.StartedAt.Add(time.Hour)
			require.NoError(t, repo.SetEntitlementCache(ctx, domain.SSOEntitlementCache{Check: check, ProviderID: provider.ID, Subject: identity.Subject, Groups: []string{a.GroupID}, Status: "active", CheckedAt: check.StartedAt, ExpiresAt: check.ExpiresAt}))
			login := contract.WithSSOEntitlementCheck(ctx, check)
			require.NoError(t, repo.UpsertIdentity(login, &identity))
			person, err := repo.UpsertTeamMembershipForMapping(login, identity, a, "new employee")
			require.NoError(t, err)
			key := createOwnedCredential(t, NewCredentialRepository(app, rls, nil), a.TeamID, identity.ID, "first-login-key")
			if mode == "expired" {
				require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
					return tx.Exec("UPDATE sso_entitlement_cache SET expires_at=clock_timestamp() WHERE provider_id=? AND subject=?", provider.ID, identity.Subject).Error
				}))
			}
			require.NoError(t, repo.DeleteMapping(ctx, provider.ID, a.ID))
			require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
				var ended, disabled, otherActive bool
				err := tx.Raw(`SELECT m.ended_at IS NOT NULL,k.status='disabled',EXISTS(SELECT FROM team_memberships WHERE id=? AND ended_at IS NULL)
 FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id WHERE m.id=? AND k.id=? AND m.created_at>m.sso_last_entitlement_checked_at`, other.MembershipID, person.ID, key.ID).Row().Scan(&ended, &disabled, &otherActive)
				require.NoError(t, err)
				require.Equal(t, mode == "complete", ended)
				require.Equal(t, ended, disabled)
				require.True(t, otherActive)
				return nil
			}))
		})
	}
	for _, scenario := range []string{"move with no cache", "ambiguous group name", "move unrelated group", "two mappings", "independent loss during pause", "partial observation"} {
		t.Run(scenario, func(t *testing.T) {
			admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
			defer cleanup()
			ctx := t.Context()
			repo := NewSSORepository(app, rls)
			team := createLedgerTeam(t, admin, rls, "grant-loss")
			subject, provider, a := renewalSSOFixture(t, ctx, repo, team)
			b := a
			b.ID, b.GroupID = uuid.New(), "other"
			require.NoError(t, repo.CreateMapping(ctx, &b))
			identity := domain.SSOIdentity{ID: subject.IdentityID, ProviderID: provider.ID, Subject: "employee", Active: true}
			both := a
			both.GroupID = a.GroupID + "," + b.GroupID
			original, err := repo.UpsertTeamMembershipForMapping(ctx, identity, both, "employee")
			require.NoError(t, err)
			observe := func(complete bool, groups ...string) {
				current, err := repo.GetProvider(ctx, provider.ID)
				require.NoError(t, err)
				check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: "employee", AuthorityRevision: current.AuthorityRevision})
				require.NoError(t, err)
				check.CompleteGroups = complete
				require.NoError(t, repo.SetEntitlementCache(ctx, domain.SSOEntitlementCache{ProviderID: provider.ID, Subject: "employee", Groups: groups, Status: "active", Check: check, CheckedAt: check.StartedAt, ExpiresAt: check.StartedAt.Add(time.Hour)}))
			}
			observe(true, a.GroupID, b.GroupID)
			if scenario == "move unrelated group" {
				c := a
				c.ID, c.GroupID = uuid.New(), "unrelated"
				require.NoError(t, repo.CreateMapping(ctx, &c))
				c.TeamID = uuid.MustParse(createLedgerTeam(t, admin, rls, "other-team"))
				require.NoError(t, repo.UpdateMapping(ctx, &c))
			}
			keys := NewCredentialRepository(app, rls, nil)
			key := createOwnedCredential(t, keys, subject.TeamID, subject.IdentityID, "personal")
			checkState := func(ended bool) {
				var terminal, disabled bool
				require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
					return tx.Raw(`SELECT m.ended_at IS NOT NULL,k.status='disabled' FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id WHERE m.id=? AND k.id=?`, original.ID, key.ID).Row().Scan(&terminal, &disabled)
				}))
				require.Equal(t, ended, terminal)
				require.Equal(t, ended, disabled)
			}
			switch scenario {
			case "move with no cache":
				// The prior writer stored the joined IDs as one display string. Missing
				// cache evidence cannot make moving one of them an explicit removal.
				require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
					return tx.Exec("DELETE FROM sso_entitlement_cache WHERE provider_id=?", provider.ID).Error
				}))
				a.TeamID = uuid.MustParse(createLedgerTeam(t, admin, rls, "moved-grant"))
				require.NoError(t, repo.UpdateMapping(ctx, &a))
				observe(true, a.GroupID)
				checkState(false)
				observe(true)
				checkState(true)
				return
			case "ambiguous group name":
				// The same text can describe a single opaque group. Neither a partial
				// check nor an unexplained gap can resolve a historically uncertain grant.
				opaque := both
				opaque.ID = uuid.New()
				require.NoError(t, repo.CreateMapping(ctx, &opaque))
				require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
					return tx.Exec("UPDATE team_memberships SET departure_evidence='legacy_uncertain' WHERE id=?", original.ID).Error
				}))
				observe(false, a.GroupID)
				observe(true)
				checkState(false)
				observe(true, opaque.GroupID)
				checkState(false)
				observe(true)
				checkState(true)
				return
			}
			if scenario == "partial observation" {
				observe(false, a.GroupID)
			}
			require.NoError(t, repo.DeleteMapping(ctx, provider.ID, a.ID))
			checkState(false)
			if scenario == "independent loss during pause" {
				b.Enabled = false
				require.NoError(t, repo.UpdateMapping(ctx, &b))
				observe(true, b.GroupID)
				checkState(false)
				observe(true)
			} else {
				require.NoError(t, repo.DeleteMapping(ctx, provider.ID, b.ID))
			}
			checkState(true)
			b.ID, b.Enabled = uuid.New(), true
			require.NoError(t, repo.CreateMapping(ctx, &b))
			observe(true, b.GroupID)
			fresh, err := repo.UpsertTeamMembershipForMapping(ctx, identity, b, "employee")
			require.NoError(t, err)
			require.NotEqual(t, original.ID, fresh.ID)
			require.NotEqual(t, original.OwnerID, fresh.OwnerID)
			checkState(true)
		})
	}
}
