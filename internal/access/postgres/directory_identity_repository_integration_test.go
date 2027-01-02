//go:build integration

package postgres

import (
	"bytes"
	"context"
	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/audit"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestDirectoryReconcileCreatesAndArchivesOnlyDirectoryManagedTeam(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "directory integration provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "directory-client",
		GroupsScopes: []string{},
		Enabled:      true,
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))

	directoryRepo := NewDirectoryIdentityRepository(appDB, rls)
	connector := &domain.DirectoryConnector{
		ProviderID:        provider.ID,
		Status:            domain.DirectoryConnectorActive,
		GroupPattern:      "^(?P<team>.+?)(?P<role>Manager)$",
		RoleEntitlements:  map[string]domain.DirectoryRoleEntitlement{"Manager": {Role: "manager", Scopes: []string{"read", "write"}}},
		MaxAutoTeams:      5,
		CredentialVersion: 1,
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, connector))

	user, err := directoryRepo.UpsertDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  "entra-user-id",
		UserName:    "directory.manager@example.test",
		Email:       "directory.manager@example.test",
		DisplayName: "Directory Manager",
		Active:      true,
	})
	require.NoError(t, err)
	group, err := directoryRepo.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "entra-group-id",
		DisplayName: "ResearchManager",
		Active:      true,
	})
	require.NoError(t, err)
	require.NoError(t, directoryRepo.ReplaceDirectoryGroupMembers(ctx, connector.ID, group.ID, []uuid.UUID{user.ID}))

	t.Run("manual_assignment_without_binding", func(t *testing.T) {
		team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "manual-scim"))
		credential := createLedgerProfile(t, adminDB, rls, team.String(), "protected")
		mapping := &domain.SSOGroupMapping{TeamID: team, ProviderID: provider.ID, GroupID: group.ExternalID, GroupName: group.DisplayName, Enabled: true, Scopes: []string{"read"}, Role: "member"}
		require.NoError(t, ssoRepo.CreateMapping(ctx, mapping))
		repo := NewTeamRepository(appDB, rls)
		require.ErrorIs(t, deleteFixtureTeam(ctx, repo, team), accesscontract.ErrTeamProvisioned)
		require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
			var intact bool
			err := tx.Raw(`SELECT EXISTS(SELECT FROM teams WHERE id=$1 AND deleted_at IS NULL)
 AND EXISTS(SELECT FROM credentials WHERE team_id=$1 AND id=$2)
 AND EXISTS(SELECT FROM sso_group_mappings WHERE team_id=$1 AND id=$3 AND enabled AND retired_at IS NULL)
 AND NOT EXISTS(SELECT FROM sso_directory_group_bindings WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM team_deletions WHERE team_id=$1)`, team, credential, mapping.ID).Row().Scan(&intact)
			require.NoError(t, err)
			require.True(t, intact)
			return nil
		}))
		identity, err := ssoRepo.GetIdentity(ctx, user.IdentityID)
		require.NoError(t, err)
		original, err := ssoRepo.UpsertTeamMembershipForMapping(ctx, *identity, *mapping, "manual assignment")
		require.NoError(t, err)
		key := createOwnedCredential(t, NewCredentialRepository(appDB, rls, nil), team, user.IdentityID, "manual-key")
		require.NoError(t, ssoRepo.DeleteMapping(ctx, provider.ID, mapping.ID))
		// No directory event or restart separates the DELETE and the re-add.
		mapping.ID = uuid.New()
		require.NoError(t, ssoRepo.CreateMapping(ctx, mapping))
		fresh, err := ssoRepo.UpsertTeamMembershipForMapping(ctx, *identity, *mapping, "replacement")
		require.NoError(t, err)
		require.NotEqual(t, original.ID, fresh.ID)
		require.NotEqual(t, original.OwnerID, fresh.OwnerID)
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			var stopped bool
			err := tx.Raw(`SELECT m.ended_at IS NOT NULL AND m.end_reason='mapping_deleted' AND k.status='disabled'
 AND EXISTS(SELECT FROM private_retirement_intents WHERE membership_id=m.id)
 FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id WHERE m.id=? AND k.id=?`, original.ID, key.ID).Row().Scan(&stopped)
			require.NoError(t, err)
			require.True(t, stopped)
			return nil
		}))
		require.NoError(t, ssoRepo.DeleteMapping(ctx, provider.ID, mapping.ID))
		mapping.ID = uuid.New()
		mapping.GroupID = "unmanaged-group"
		require.NoError(t, ssoRepo.CreateMapping(ctx, mapping))
		require.NoError(t, deleteFixtureTeam(ctx, repo, team))
	})
	teamID := uuid.New()
	createPlan := domain.DirectoryReconcilePlan{
		ConnectorID:          connector.ID,
		ProviderID:           provider.ID,
		DirectoryIdentityIDs: []uuid.UUID{user.IdentityID},
		Bindings: []domain.DirectoryBindingAction{{
			GroupID:         group.ID,
			GroupExternalID: group.ExternalID,
			TeamID:          teamID,
			TeamName:        "Research",
			CreateTeam:      true,
			Origin:          domain.DirectoryBindingCreated,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
		ProfileGrants: []domain.DirectoryProfileGrant{{
			IdentityID:      user.IdentityID,
			TeamID:          teamID,
			Subject:         user.ExternalID,
			Email:           user.Email,
			DisplayName:     user.DisplayName,
			GroupExternalID: group.ExternalID,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
	}
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, createPlan))

	var captured bytes.Buffer
	teams := NewTeamRepository(appDB, rls).WithTeamMemoryPurger(privacy.NewPrivateMemoryRepository(appDB, rls))
	service := accessservice.NewTeamServiceWithLogger(teams, audit.New(auditpg.NewStore(appDB, rls)), nil, slog.New(slog.NewJSONHandler(&captured, nil)))
	correlation := uuid.NewString()
	_, deleteErr := service.Delete(requestctx.WithAuthenticationVerified(ctx), teamID, nil, "control", "127.0.0.1", correlation)
	require.Error(t, deleteErr)
	for _, field := range []string{"team_deletion", teamID.String(), correlation, "actor_role", "control", "eligibility", "blocked", "directory_provisioned", "duration_ms", "next_action", "Remove the directory assignment"} {
		require.Contains(t, captured.String(), field)
	}
	require.NotContains(t, captured.String(), user.DisplayName)
	require.NotContains(t, captured.String(), group.ExternalID)
	directoryAuthority, err := ssoRepo.DirectoryAuthorityActive(ctx, provider.ID)
	require.NoError(t, err)
	require.True(t, directoryAuthority)
	profiles, err := ssoRepo.ListTeamMembershipsForIdentity(ctx, user.IdentityID)
	require.NoError(t, err)
	require.Len(t, profiles, 1)
	require.Equal(t, user.DisplayName+" ("+user.IdentityID.String()+")", profiles[0].Membership.Name)
	entitled, err := ssoRepo.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, teamID, group.ExternalID)
	require.NoError(t, err)
	require.True(t, entitled)
	entitled, err = ssoRepo.DirectoryMembershipEntitled(ctx, provider.ID, uuid.New(), teamID, group.ExternalID)
	require.NoError(t, err)
	require.False(t, entitled)
	require.NoError(t, directoryRepo.ReplaceDirectoryGroupMembers(ctx, connector.ID, group.ID, nil))
	entitled, err = ssoRepo.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, teamID, group.ExternalID)
	require.NoError(t, err)
	require.False(t, entitled)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var managed, profileActive bool
		if err := tx.Raw(`SELECT directory_managed FROM teams WHERE id = $1`, teamID).Row().Scan(&managed); err != nil {
			return err
		}
		if err := tx.Raw(`
			SELECT membership.status = 'active' AND actor.active
			FROM team_memberships AS membership
			JOIN actor_identities AS actor ON actor.id = membership.actor_identity_id
			WHERE membership.team_id = $1 AND membership.actor_identity_id = $2
		`, teamID, user.IdentityID).Row().Scan(&profileActive); err != nil {
			return err
		}
		require.True(t, managed)
		require.True(t, profileActive)
		return nil
	}))

	removePlan := domain.DirectoryReconcilePlan{
		ConnectorID:              connector.ID,
		ProviderID:               provider.ID,
		DirectoryIdentityIDs:     []uuid.UUID{user.IdentityID},
		DisableDirectoryGroupIDs: []string{group.ExternalID},
		ArchiveDirectoryTeamIDs:  []uuid.UUID{teamID},
	}
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, removePlan))

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var status string
		var profileRevoked bool
		if err := tx.Raw(`SELECT status FROM teams WHERE id = $1`, teamID).Row().Scan(&status); err != nil {
			return err
		}
		if err := tx.Raw(`
			SELECT status = 'revoked'
			FROM team_memberships
			WHERE team_id = $1 AND actor_identity_id = $2
		`, teamID, user.IdentityID).Row().Scan(&profileRevoked); err != nil {
			return err
		}
		require.Equal(t, "archived", status)
		require.True(t, profileRevoked)
		return nil
	}))

	// A terminal group removal can archive the team in the same commit.
	// Its worker must finish the retirement without reopening the directory.
	store := privacy.NewStore(appDB, rls)
	require.NoError(t, store.Prepare(ctx))
	op, err := store.ClaimNext(ctx, "archived-team", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, teamID, op.TeamID)
	require.Equal(t, domain.PrivateMemoryRetireMembership, op.Action)
	_, err = store.ExecuteClaim(ctx, op.ID, op.WorkerID, op.Fence, nil)
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var complete bool
		err := tx.Raw(`SELECT t.status='archived' AND s.lifecycle_state='retired'
 FROM teams t JOIN memory_spaces s ON s.team_id=t.id WHERE t.id=? AND s.id=?`, teamID, op.SpaceID).Row().Scan(&complete)
		require.NoError(t, err)
		require.True(t, complete)
		return nil
	}))
	restorePlan := domain.DirectoryReconcilePlan{
		ConnectorID:             connector.ID,
		ProviderID:              provider.ID,
		RestoreDirectoryTeamIDs: []uuid.UUID{teamID},
		Bindings: []domain.DirectoryBindingAction{{
			GroupID:         group.ID,
			GroupExternalID: group.ExternalID,
			TeamID:          teamID,
			TeamName:        "Research",
			Origin:          domain.DirectoryBindingCreated,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
	}
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, restorePlan))
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var status string
		if err := tx.Raw(`SELECT status FROM teams WHERE id = $1`, teamID).Row().Scan(&status); err != nil {
			return err
		}
		require.Equal(t, "active", status)
		return nil
	}))

	adoptGroup, err := directoryRepo.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "entra-adopt-group-id",
		DisplayName: "OperationsManager",
		Active:      true,
	})
	require.NoError(t, err)
	adoptTeamID := uuid.New()
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, domain.DirectoryReconcilePlan{
		ConnectorID: connector.ID,
		ProviderID:  provider.ID,
		Bindings: []domain.DirectoryBindingAction{{
			GroupID:         adoptGroup.ID,
			GroupExternalID: adoptGroup.ExternalID,
			TeamID:          adoptTeamID,
			TeamName:        "Operations",
			CreateTeam:      true,
			Origin:          domain.DirectoryBindingCreated,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
	}))
	require.NoError(t, directoryRepo.AdoptDirectoryTeam(ctx, connector.ID, adoptGroup.ID, adoptTeamID))
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, domain.DirectoryReconcilePlan{
		ConnectorID:              connector.ID,
		ProviderID:               provider.ID,
		DisableDirectoryGroupIDs: []string{adoptGroup.ExternalID},
		ArchiveDirectoryTeamIDs:  []uuid.UUID{adoptTeamID},
	}))

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var status, origin string
		var managed bool
		if err := tx.Raw(`SELECT status, directory_managed FROM teams WHERE id = $1`, adoptTeamID).Row().Scan(&status, &managed); err != nil {
			return err
		}
		if err := tx.Raw(`
			SELECT origin
			FROM sso_directory_group_bindings
			WHERE connector_id = $1 AND group_id = $2
		`, connector.ID, adoptGroup.ID).Row().Scan(&origin); err != nil {
			return err
		}
		require.Equal(t, "active", status)
		require.False(t, managed)
		require.Equal(t, string(domain.DirectoryBindingAdopted), origin)
		return nil
	}))

	t.Run("confirmed removal after directory archive", func(t *testing.T) {
		directory := accessservice.NewDirectoryIdentityService(directoryRepo, accessservice.DirectoryIdentityConfig{})
		service := accessservice.NewSSOService(ssoRepo, accessservice.SSOConfig{Directory: directory})
		verify := func(t *testing.T, query string, args ...any) {
			t.Helper()
			var valid bool
			require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, appDB, func(tx *gorm.DB) error {
				return tx.Raw(query, args...).Row().Scan(&valid)
			}))
			require.True(t, valid)
		}
		for _, cause := range []string{"User", "Group", "Edge", "Adopted"} {
			t.Run(cause, func(t *testing.T) {
				employee, err := directory.UpsertUser(ctx, connector.ID, domain.DirectoryUser{
					ExternalID: "archive-" + cause, UserName: cause + "@example.test", Active: true,
				})
				require.NoError(t, err)
				group, err := directory.UpsertGroupWithMembers(ctx, connector.ID, domain.DirectoryGroup{
					ExternalID: "created-" + cause, DisplayName: "Archive" + cause + "Manager", Active: true,
				}, []uuid.UUID{employee.ID})
				require.NoError(t, err)
				var team uuid.UUID
				require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, appDB, func(tx *gorm.DB) error {
					return tx.Raw("SELECT team_id FROM sso_directory_group_bindings WHERE connector_id=? AND group_id=?", connector.ID, group.ID).Row().Scan(&team)
				}))
				key := createOwnedCredential(t, NewCredentialRepository(appDB, rls, nil), team, employee.IdentityID, "private assistant")
				note := seedPrivateMemoryIngest(t, adminDB, rls, team, key.ID, key.MemorySpaceID, "private note before archive")

				// A paused manual grant keeps the membership reversible when
				// the group that created the team is removed.
				other, err := directory.UpsertGroupWithMembers(ctx, connector.ID, domain.DirectoryGroup{
					ExternalID: "paused-" + cause, DisplayName: "Alternate " + cause, Active: true,
				}, []uuid.UUID{employee.ID})
				require.NoError(t, err)
				_, err = service.CreateMapping(ctx, domain.SSOGroupMapping{TeamID: team, ProviderID: provider.ID,
					GroupID: other.ExternalID, Enabled: false, Scopes: []string{"read"}, Role: "member"})
				require.NoError(t, err)
				require.NoError(t, directory.DeactivateGroup(ctx, connector.ID, group.ID))
				checkPaused := func() {
					t.Helper()
					verify(t, `SELECT t.status='archived' AND m.status='suspended' AND m.ended_at IS NULL
 AND k.status='active' AND EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=?)
 AND NOT EXISTS(SELECT FROM private_retirement_intents WHERE team_id=t.id)
 FROM teams t JOIN team_memberships m ON m.team_id=t.id JOIN credentials k ON k.owner_membership_id=m.id
 WHERE t.id=? AND k.id=?`, note, team, key.ID)
				}
				checkPaused()
				switch cause {
				case "Adopted":
					require.NoError(t, directory.AdoptTeam(ctx, connector.ID, group.ID, team))
					require.NoError(t, directory.DeactivateUser(ctx, connector.ID, employee.ID))
					checkPaused()
					return
				case "User":
					require.NoError(t, directory.DeactivateUser(ctx, connector.ID, employee.ID))
				case "Group":
					require.NoError(t, directory.DeactivateGroup(ctx, connector.ID, other.ID))
				case "Edge":
					require.NoError(t, directory.ReplaceGroupMembers(ctx, connector.ID, other.ID, nil))
				}
				verify(t, `SELECT m.ended_at IS NOT NULL AND m.end_reason='directory_removal'
 AND k.status='disabled' AND k.revoked_at IS NOT NULL
 AND (SELECT count(*)=2 FROM private_retirement_intents WHERE team_id=m.team_id AND reason='directory_removal')
 FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id WHERE m.id=? AND k.id=?`, key.OwnerMembershipID, key.ID)
				for range 2 {
					op, err := store.ClaimNext(ctx, "archived-departure", time.Minute)
					require.NoError(t, err)
					require.NotNil(t, op)
					require.Equal(t, team, op.TeamID)
					_, err = store.ExecuteClaim(ctx, op.ID, op.WorkerID, op.Fence, nil)
					require.NoError(t, err)
				}
				verify(t, `SELECT status='archived' AND NOT EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=?)
 AND (SELECT count(*)=2 FROM memory_spaces WHERE team_id=t.id AND kind='private' AND lifecycle_state='retired')
 FROM teams t WHERE id=?`, note, team)
			})
		}
	})

	t.Run("reprovision_after_deletion", func(t *testing.T) {
		directory := accessservice.NewDirectoryIdentityService(directoryRepo, accessservice.DirectoryIdentityConfig{})
		finance := domain.DirectoryGroup{ExternalID: "finance-managers", DisplayName: "FinanceManager", Active: true}
		provision := func() (uuid.UUID, uuid.UUID) {
			t.Helper()
			g, err := directory.UpsertGroupWithMembers(ctx, connector.ID, finance, []uuid.UUID{user.ID})
			require.NoError(t, err)
			var team uuid.UUID
			require.NoError(t, adminDB.Raw(`SELECT b.team_id FROM sso_directory_group_bindings b JOIN teams t ON t.id=b.team_id
 WHERE b.connector_id=? AND b.group_id=? AND t.name='Finance' AND t.deleted_at IS NULL`, connector.ID, g.ID).Row().Scan(&team))
			ok, err := ssoRepo.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, team, finance.ExternalID)
			require.NoError(t, err)
			require.True(t, ok)
			return g.ID, team
		}
		groupID, old := provision()
		require.NoError(t, directory.DeactivateGroup(ctx, connector.ID, groupID))
		before, err := directoryRepo.DirectoryConnectorSnapshot(ctx, connector.ID)
		require.NoError(t, err)
		stale := domain.DirectoryReconcilePlan{ConnectorID: connector.ID, ProviderID: provider.ID,
			ReconcileVersion: before.Connector.ReconcileVersion, ArchiveDirectoryTeamIDs: []uuid.UUID{old},
			DisableDirectoryGroupIDs: []string{finance.ExternalID}}
		require.NoError(t, deleteFixtureTeam(ctx, teams, old))
		require.ErrorIs(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, stale), ErrDirectoryReconcileStale)
		after, err := directoryRepo.DirectoryConnectorSnapshot(ctx, connector.ID)
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, after.RetiredIDs[old])
		_, fresh := provision()
		require.NotEqual(t, old, fresh)
		ok, err := ssoRepo.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, old, finance.ExternalID)
		require.NoError(t, err)
		require.False(t, ok)
	})
	t.Run("manual pause and final deletion use each members grants", func(t *testing.T) {
		directory := accessservice.NewDirectoryIdentityService(directoryRepo, accessservice.DirectoryIdentityConfig{})
		service := accessservice.NewSSOService(ssoRepo, accessservice.SSOConfig{Directory: directory})
		team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "manual-survivor"))
		bob, err := directoryRepo.UpsertDirectoryUser(ctx, domain.DirectoryUser{ConnectorID: connector.ID, ExternalID: "bob", UserName: "bob@example.test", Active: true})
		require.NoError(t, err)
		grant := func(name, role string, members ...uuid.UUID) domain.SSOGroupMapping {
			_, err := directoryRepo.UpsertDirectoryGroupWithMembers(ctx, domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: name, DisplayName: name, Active: true}, members)
			require.NoError(t, err)
			m, err := service.CreateMapping(ctx, domain.SSOGroupMapping{ProviderID: provider.ID, TeamID: team, GroupID: name, Enabled: true, Role: role, Scopes: []string{"read"}})
			require.NoError(t, err)
			return *m
		}
		grant("alternate", "member")
		groups, err := directoryRepo.ListDirectoryGroups(ctx, connector.ID)
		require.NoError(t, err)
		var delayed domain.DirectoryGroup
		for _, item := range groups {
			if item.ExternalID == "alternate" {
				delayed = *item
			}
		}
		require.NotEqual(t, uuid.Nil, delayed.ID)
		delayed.DisplayName = "delayed rename"
		manager := grant("elevated", "manager", user.ID, bob.ID)
		keys := NewCredentialRepository(appDB, rls, nil)
		surviving := createOwnedCredential(t, keys, team, user.IdentityID, "surviving")
		ending := createOwnedCredential(t, keys, team, bob.IdentityID, "ending")
		check := func(admin, ended bool) {
			t.Helper()
			require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
				var current, removed bool
				err := tx.Raw(`SELECT EXISTS(SELECT FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id
 WHERE k.id=? AND k.status='active' AND m.ended_at IS NULL AND m.team_admin=? AND m.sso_entitlement_status='active'
 AND ('write'=ANY(m.maximum_grants))=?), EXISTS(SELECT FROM team_memberships m JOIN credentials k ON k.owner_membership_id=m.id
 WHERE k.id=? AND m.ended_at IS NOT NULL AND k.status='disabled')`, surviving.ID, admin, admin, ending.ID).Row().Scan(&current, &removed)
				require.NoError(t, err)
				require.True(t, current)
				require.Equal(t, ended, removed)
				return nil
			}))
		}
		check(true, false)
		require.NoError(t, directory.ReplaceGroupMembers(ctx, connector.ID, delayed.ID, []uuid.UUID{user.ID}))
		note := seedPrivateMemoryIngest(t, adminDB, rls, team, ending.ID, ending.MemorySpaceID, "retained across pause")
		for step, enabled := range []bool{false, true, false} {
			manager.Enabled = enabled
			_, err = service.UpdateMapping(ctx, manager)
			require.NoError(t, err)
			if step == 0 {
				pool, err := adminDB.DB()
				require.NoError(t, err)
				require.NoError(t, storage.ValidateStartupMigrationState(ctx, pool, storage.MigrationsDir()))
				directory = accessservice.NewDirectoryIdentityService(NewDirectoryIdentityRepository(appDB, rls), accessservice.DirectoryIdentityConfig{})
				require.NoError(t, directory.ResumeMembershipChecks(ctx))
				service = accessservice.NewSSOService(NewSSORepository(appDB, rls), accessservice.SSOConfig{Directory: directory})
				keys = NewCredentialRepository(appDB, rls, nil)
				// A full refresh while paused must still see the same employee.
				require.NoError(t, directory.ReplaceGroupMembers(ctx, connector.ID, delayed.ID, []uuid.UUID{user.ID}))
			}
			active, err := keys.GetActiveByID(ctx, ending.ID)
			require.NoError(t, err)
			if enabled {
				require.NotNil(t, active)
				require.Equal(t, ending.OwnerMembershipID, active.OwnerMembershipID)
				require.Equal(t, ending.MemorySpaceID, active.MemorySpaceID)
			} else {
				require.Nil(t, active)
			}
			require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
				var intact bool
				err := tx.Raw(`SELECT EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=? AND space_id=?)
 AND NOT EXISTS(SELECT FROM private_retirement_intents WHERE membership_id=? OR space_id=?)
 AND NOT EXISTS(SELECT FROM private_memory_erasure_operations WHERE space_id=?)`, note, ending.MemorySpaceID, ending.OwnerMembershipID, ending.MemorySpaceID, ending.MemorySpaceID).Row().Scan(&intact)
				require.NoError(t, err)
				require.True(t, intact)
				return nil
			}))
			check(enabled, false)
		}
		require.NoError(t, service.DeleteMapping(ctx, provider.ID, manager.ID))
		check(false, true)
		_, err = directory.UpsertGroupWithMembers(ctx, connector.ID, delayed, nil)
		require.ErrorIs(t, err, accesscontract.ErrDirectoryResourceConflict)
		check(false, true)
		for _, remove := range []bool{false, true} {
			old, err := directory.GetUser(ctx, connector.ID, bob.ID)
			require.NoError(t, err)
			stale := *old
			stale.DisplayName = "late rename"
			if remove {
				require.NoError(t, directory.DeactivateUser(ctx, connector.ID, bob.ID))
			} else {
				old.Active = false
				_, err = directory.UpsertUser(ctx, connector.ID, *old)
				require.NoError(t, err)
			}
			_, err = directory.UpsertUser(ctx, connector.ID, stale)
			require.ErrorIs(t, err, accesscontract.ErrDirectoryResourceConflict)
			current, err := directoryRepo.GetDirectoryUser(ctx, connector.ID, bob.ID)
			require.NoError(t, err)
			require.False(t, current.Active)
			if !remove {
				current.Active = true
				_, err = directory.UpsertUser(ctx, connector.ID, *current)
				require.NoError(t, err)
			}
		}
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			var transitions string
			err := tx.Raw(`SELECT string_agg(metadata->>'to',',' ORDER BY timestamp) FROM audit_log WHERE entity_type='sso_group_mapping' AND entity_id=?`, manager.ID).Row().Scan(&transitions)
			require.NoError(t, err)
			require.Equal(t, "enabled,paused,enabled,paused,deleted", transitions)
			return nil
		}))
	})

}

func TestDirectoryCredentialsAndProviderRetirementRevokeOAuthAccess(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "directory retirement provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "directory-retirement-client",
		Enabled:      true,
		GroupClaims:  []string{"groups"},
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))

	directoryRepo := NewDirectoryIdentityRepository(appDB, rls)
	connector := &domain.DirectoryConnector{
		ProviderID:            provider.ID,
		Status:                domain.DirectoryConnectorActive,
		GroupPattern:          "^(?P<team>.+?)(?P<role>Member)$",
		RoleEntitlements:      map[string]domain.DirectoryRoleEntitlement{"Member": {Role: "member", Scopes: []string{"read"}}},
		MaxAutoTeams:          5,
		CredentialVersion:     1,
		BearerTokenHash:       "old-bearer-hash",
		OAuthClientID:         "old-client-id",
		OAuthClientSecretHash: "old-client-secret-hash",
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, connector))

	expiresAt := time.Now().UTC().Add(time.Hour)
	rotatedTokenHash := strings.Repeat("a", 64)
	retiredTokenHash := strings.Repeat("b", 64)
	require.NoError(t, directoryRepo.CreateDirectoryOAuthToken(ctx, connector.ID, rotatedTokenHash, expiresAt))
	require.NoError(t, directoryRepo.SetDirectoryCredentials(ctx, connector.ID, 2, "new-bearer-hash", "new-client-id", "new-client-secret-hash"))
	valid, err := directoryRepo.GetDirectoryOAuthToken(ctx, connector.ID, rotatedTokenHash)
	require.NoError(t, err)
	require.False(t, valid)

	require.NoError(t, directoryRepo.CreateDirectoryOAuthToken(ctx, connector.ID, retiredTokenHash, expiresAt))
	require.NoError(t, ssoRepo.DeleteProvider(ctx, provider.ID))
	stored, err := directoryRepo.GetDirectoryConnector(ctx, connector.ID)
	require.NoError(t, err)
	require.Equal(t, domain.DirectoryConnectorDisabled, stored.Status)
	valid, err = directoryRepo.GetDirectoryOAuthToken(ctx, connector.ID, retiredTokenHash)
	require.NoError(t, err)
	require.False(t, valid)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var enabled bool
		if err := tx.Raw(`SELECT enabled FROM sso_providers WHERE id = $1`, provider.ID).Row().Scan(&enabled); err != nil {
			return err
		}
		require.False(t, enabled)
		return nil
	}))
}

func TestDirectoryGroupAndMembershipUpsertIsAtomic(t *testing.T) {
	_, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "directory atomic group provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "directory-atomic-client",
		Enabled:      true,
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))

	directoryRepo := NewDirectoryIdentityRepository(appDB, rls)
	connector := &domain.DirectoryConnector{
		ProviderID:        provider.ID,
		Status:            domain.DirectoryConnectorObserve,
		GroupPattern:      "^(?P<team>.+?)(?P<role>Member)$",
		RoleEntitlements:  map[string]domain.DirectoryRoleEntitlement{"Member": {Role: "member", Scopes: []string{"read"}}},
		MaxAutoTeams:      5,
		CredentialVersion: 1,
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, connector))
	user, err := directoryRepo.UpsertDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  "atomic-user",
		UserName:    "atomic@example.test",
		Active:      true,
	})
	require.NoError(t, err)

	_, err = directoryRepo.UpsertDirectoryGroupWithMembers(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "atomic-group",
		DisplayName: "ResearchMember",
		Active:      true,
	}, []uuid.UUID{uuid.New()})
	require.ErrorContains(t, err, "members must belong")
	groups, err := directoryRepo.ListDirectoryGroups(ctx, connector.ID)
	require.NoError(t, err)
	require.Empty(t, groups)

	group, err := directoryRepo.UpsertDirectoryGroupWithMembers(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "atomic-group",
		DisplayName: "ResearchMember",
		Active:      true,
	}, []uuid.UUID{user.ID})
	require.NoError(t, err)
	stored, err := directoryRepo.GetDirectoryGroup(ctx, connector.ID, group.ID)
	require.NoError(t, err)
	require.Len(t, stored.Members, 1)
	require.Equal(t, user.ID, stored.Members[0].ID)
}

func TestDirectoryPageQueriesAreScopedAndRejectDuplicateCreates(t *testing.T) {
	_, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "directory page provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "directory-page-client",
		Enabled:      true,
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))
	directoryRepo := NewDirectoryIdentityRepository(appDB, rls)
	connector := &domain.DirectoryConnector{
		ProviderID:        provider.ID,
		Status:            domain.DirectoryConnectorObserve,
		GroupPattern:      "^(?P<team>.+?)(?P<role>Member)$",
		RoleEntitlements:  map[string]domain.DirectoryRoleEntitlement{"Member": {Role: "member", Scopes: []string{"read"}}},
		MaxAutoTeams:      5,
		CredentialVersion: 1,
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, connector))

	alpha, err := directoryRepo.CreateDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  "entra-alpha",
		UserName:    "alpha@example.test",
		DisplayName: "Alpha",
		Active:      true,
	})
	require.NoError(t, err)
	beta, err := directoryRepo.CreateDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  "entra-beta",
		UserName:    "beta@example.test",
		DisplayName: "Beta",
		Active:      true,
	})
	require.NoError(t, err)
	group, err := directoryRepo.CreateDirectoryGroupWithMembers(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "entra-research",
		DisplayName: "ResearchMember",
		Active:      true,
	}, []uuid.UUID{alpha.ID})
	require.NoError(t, err)

	otherProvider := &domain.SSOProvider{
		Name:         "other directory page provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://other-idp.example.test",
		ClientID:     "other-directory-page-client",
		Enabled:      true,
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, otherProvider))
	otherConnector := &domain.DirectoryConnector{
		ProviderID:        otherProvider.ID,
		Status:            domain.DirectoryConnectorObserve,
		GroupPattern:      "^(?P<team>.+?)(?P<role>Member)$",
		RoleEntitlements:  map[string]domain.DirectoryRoleEntitlement{"Member": {Role: "member", Scopes: []string{"read"}}},
		MaxAutoTeams:      5,
		CredentialVersion: 1,
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, otherConnector))
	_, err = directoryRepo.CreateDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: otherConnector.ID,
		ExternalID:  "entra-other",
		UserName:    "other@example.test",
		DisplayName: "Other",
		Active:      true,
	})
	require.NoError(t, err)

	users, total, err := directoryRepo.ListDirectoryUsersPage(ctx, connector.ID, domain.DirectoryPageRequest{
		FilterField: "userName",
		FilterValue: "ALPHA@example.test",
		Limit:       1,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, users, 1)
	require.Equal(t, alpha.ID, users[0].ID)

	users, total, err = directoryRepo.ListDirectoryUsersPage(ctx, connector.ID, domain.DirectoryPageRequest{Offset: 1, Limit: 1})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, users, 1)
	require.Equal(t, beta.ID, users[0].ID)

	groups, total, err := directoryRepo.ListDirectoryGroupsPage(ctx, connector.ID, domain.DirectoryPageRequest{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, groups, 1)
	require.Equal(t, group.ID, groups[0].ID)
	require.Equal(t, []domain.DirectoryUser{*alpha}, groups[0].Members)

	groups, total, err = directoryRepo.ListDirectoryGroupsPage(ctx, connector.ID, domain.DirectoryPageRequest{
		FilterField: "displayName",
		FilterValue: "researchmember",
		Limit:       1,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, groups, 1)
	require.Equal(t, group.ID, groups[0].ID)

	_, _, err = directoryRepo.ListDirectoryUsersPage(ctx, connector.ID, domain.DirectoryPageRequest{FilterField: "id", FilterValue: "not-a-uuid", Limit: 1})
	require.ErrorIs(t, err, ErrDirectoryInvalidValue)
	_, err = directoryRepo.CreateDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  alpha.ExternalID,
		UserName:    alpha.UserName,
		Active:      true,
	})
	require.ErrorIs(t, err, ErrDirectoryResourceConflict)
	_, err = directoryRepo.CreateDirectoryGroupWithMembers(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  group.ExternalID,
		DisplayName: group.DisplayName,
		Active:      true,
	}, nil)
	require.ErrorIs(t, err, ErrDirectoryResourceConflict)
}

func TestSSOListMappingsExcludesRetiredMappings(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "mapping list provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "mapping-list-client",
		Enabled:      true,
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))

	activeTeamID := uuid.New()
	retiredTeamID := uuid.New()
	activeMappingID := uuid.New()
	retiredMappingID := uuid.New()
	now := time.Now().UTC()
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config, status, created_at, updated_at)
			VALUES ($1, 'Active mapping team', '', '{}'::jsonb, '{}'::jsonb, 'active', $2, $2),
			       ($3, 'Retired mapping team', '', '{}'::jsonb, '{}'::jsonb, 'active', $2, $2)
		`, activeTeamID, now, retiredTeamID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO sso_group_mappings (
				id, provider_id, team_id, group_id, group_name, scopes, role, enabled, origin, retired_at, created_at, updated_at
			) VALUES
				($1, $2, $3, 'active-group', 'Active group', ARRAY['read']::text[], 'member', true, 'manual', NULL, $5, $5),
				($4, $2, $6, 'retired-group', 'Retired group', ARRAY['read']::text[], 'member', false, 'manual', $5, $5, $5)
		`, activeMappingID, provider.ID, activeTeamID, retiredMappingID, now, retiredTeamID).Error
	}))

	mappings, err := ssoRepo.ListMappings(ctx, provider.ID)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	require.Equal(t, activeMappingID, mappings[0].ID)
}

func TestDirectoryReconcileFenceAndDisableRetireOnlyDirectoryGrants(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	ssoRepo := NewSSORepository(appDB, rls)
	provider := &domain.SSOProvider{
		Name:         "directory fence provider",
		Kind:         domain.SSOProviderKindGenericOIDC,
		IssuerURL:    "https://idp.example.test",
		ClientID:     "directory-fence-client",
		Enabled:      true,
		GroupsScopes: []string{},
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))
	directoryRepo := NewDirectoryIdentityRepository(appDB, rls)
	connector := &domain.DirectoryConnector{
		ProviderID:        provider.ID,
		Status:            domain.DirectoryConnectorActive,
		GroupPattern:      "^(?P<team>.+?)(?P<role>Manager)$",
		RoleEntitlements:  map[string]domain.DirectoryRoleEntitlement{"Manager": {Role: "manager", Scopes: []string{"read", "write"}}},
		MaxAutoTeams:      5,
		CredentialVersion: 1,
	}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, connector))
	staleVersion := connector.ReconcileVersion
	user, err := directoryRepo.UpsertDirectoryUser(ctx, domain.DirectoryUser{
		ConnectorID: connector.ID,
		ExternalID:  "entra-fence-user",
		UserName:    "fence@example.test",
		DisplayName: "Fence User",
		Active:      true,
	})
	require.NoError(t, err)
	require.ErrorIs(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, domain.DirectoryReconcilePlan{
		ConnectorID:      connector.ID,
		ProviderID:       provider.ID,
		ReconcileVersion: staleVersion,
	}), ErrDirectoryReconcileStale)

	group, err := directoryRepo.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{
		ConnectorID: connector.ID,
		ExternalID:  "entra-fence-group",
		DisplayName: "ResearchManager",
		Active:      true,
	})
	require.NoError(t, err)
	require.NoError(t, directoryRepo.ReplaceDirectoryGroupMembers(ctx, connector.ID, group.ID, []uuid.UUID{user.ID}))
	current, err := directoryRepo.GetDirectoryConnector(ctx, connector.ID)
	require.NoError(t, err)
	directoryTeamID := uuid.New()
	require.NoError(t, directoryRepo.ApplyDirectoryReconcilePlan(ctx, domain.DirectoryReconcilePlan{
		ConnectorID:          connector.ID,
		ProviderID:           provider.ID,
		ReconcileVersion:     current.ReconcileVersion,
		DirectoryIdentityIDs: []uuid.UUID{user.IdentityID},
		Bindings: []domain.DirectoryBindingAction{{
			GroupID:         group.ID,
			GroupExternalID: group.ExternalID,
			TeamID:          directoryTeamID,
			TeamName:        "Directory Research",
			CreateTeam:      true,
			Origin:          domain.DirectoryBindingCreated,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
		ProfileGrants: []domain.DirectoryProfileGrant{{
			IdentityID:      user.IdentityID,
			TeamID:          directoryTeamID,
			Subject:         user.ExternalID,
			DisplayName:     user.DisplayName,
			GroupExternalID: group.ExternalID,
			Entitlement:     domain.DirectoryRoleEntitlement{Role: "manager", Scopes: []string{"read", "write"}},
		}},
	}))

	manualTeamID := uuid.New()
	manualMappingID := uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if err := tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config, status, created_at, updated_at)
			VALUES ($1, 'Manual directory exception', '', '{}'::jsonb, '{}'::jsonb, 'active', $2, $2)
		`, manualTeamID, now).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO sso_group_mappings (
				id, provider_id, team_id, group_id, group_name, scopes, role, enabled, origin, retired_at, created_at, updated_at
			) VALUES ($1, $2, $3, 'manual-exception', 'Manual exception', ARRAY['read']::text[], 'member', true, 'manual', NULL, $4, $4)
		`, manualMappingID, provider.ID, manualTeamID, now).Error
	}))

	require.NoError(t, directoryRepo.SetDirectoryConnectorStatus(ctx, connector.ID, domain.DirectoryConnectorDisabled, nil))
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var directoryEnabled, directoryRetired, directoryDeleted, manualEnabled, manualRetired, suspended bool
		if err := tx.Raw(`
			SELECT enabled, retired_at IS NOT NULL, explicitly_deleted
			FROM sso_group_mappings
			WHERE provider_id = $1 AND team_id = $2 AND group_id = $3
		`, provider.ID, directoryTeamID, group.ExternalID).Row().Scan(&directoryEnabled, &directoryRetired, &directoryDeleted); err != nil {
			return err
		}
		if err := tx.Raw(`
			SELECT enabled, retired_at IS NOT NULL
			FROM sso_group_mappings
			WHERE id = $1
		`, manualMappingID).Row().Scan(&manualEnabled, &manualRetired); err != nil {
			return err
		}
		if err := tx.Raw(`
			SELECT status = 'suspended' AND sso_entitlement_status = 'denied' AND ended_at IS NULL
			       AND NOT EXISTS (SELECT FROM private_retirement_intents WHERE team_id = $1)
			FROM team_memberships
			WHERE team_id = $1 AND actor_identity_id = $2
		`, directoryTeamID, user.IdentityID).Row().Scan(&suspended); err != nil {
			return err
		}
		require.False(t, directoryEnabled)
		require.True(t, directoryRetired)
		require.False(t, directoryDeleted)
		require.True(t, manualEnabled)
		require.False(t, manualRetired)
		require.True(t, suspended)
		return nil
	}))

	stored, err := directoryRepo.GetDirectoryConnector(ctx, connector.ID)
	require.NoError(t, err)
	require.Equal(t, domain.DirectoryConnectorDisabled, stored.Status)
	require.Greater(t, stored.ReconcileVersion, current.ReconcileVersion)
}
