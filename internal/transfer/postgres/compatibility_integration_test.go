//go:build integration

package postgres

import (
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setTransferRetention(t *testing.T, f *transferDatabaseFixture, days int) {
	t.Helper()
	value, err := f.Settings.UpdatePrivateMemorySettings(t.Context(), map[string]string{domain.AppConfigPrivateMemoryRetentionDays: strconv.Itoa(days)}, "control", "", "")
	require.NoError(t, err)
	require.Equal(t, days, value.Effective.RetentionDays)
}

func transferReviewConfirmation(review *transfer.Review) transfer.Confirmation {
	warnings := []string{}
	for _, finding := range review.Findings {
		if finding.Level == "warning" {
			warnings = append(warnings, finding.Code)
		}
	}
	return transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true, Warnings: warnings}
}

func hasTransferFinding(review *transfer.Review, code string) bool {
	for _, finding := range review.Findings {
		if finding.Code == code {
			return true
		}
	}
	return false
}

func assertTransferNotPublished(t *testing.T, f *transferDatabaseFixture, job *transfer.Job) {
	t.Helper()
	current, err := f.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.False(t, current.Activated)
	require.NoError(t, f.RLS.WithSystemTx(t.Context(), f.App, func(tx *gorm.DB) error {
		var present bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM teams WHERE id=?) OR EXISTS(SELECT 1 FROM evidence_fragments WHERE team_id=?)", job.Review.Inventory.TeamID, job.Review.Inventory.TeamID).Row().Scan(&present); err != nil {
			return err
		}
		require.False(t, present)
		return nil
	}))
}

func claimTransferWhenDue(t *testing.T, f *transferDatabaseFixture, worker string) *transfer.Job {
	t.Helper()
	var claim *transfer.Job
	require.Eventually(t, func() bool {
		var err error
		claim, err = f.Store.Claim(t.Context(), worker, time.Minute)
		require.NoError(t, err)
		return claim != nil
	}, 5*time.Second, 20*time.Millisecond)
	return claim
}

func TestTeamTransferRetentionAndPublicationDrift(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	ctx := t.Context()
	team, key := a.team(t, "retention-drift")
	a.remember(t, key, domain.MemorySpacePrivate, "Retention must remain safe until activation.")
	setTransferRetention(t, a, 30)
	setTransferRetention(t, b, 7)
	choice, pairing := pairedTransfer(t, a, b, team)
	selection := transfer.Selection{Choice: choice.Reference, DestinationName: "retention-drift-incoming"}
	unsafe, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
	require.NoError(t, err)
	require.Equal(t, "blocked", unsafe.Status)
	require.True(t, hasTransferFinding(unsafe, "unsafe_retention"))
	_, err = b.Service.Confirm(ctx, b.Actor, transferReviewConfirmation(unsafe))
	require.ErrorIs(t, err, transfer.ErrBlocked)
	setTransferRetention(t, b, 60)
	safe, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
	require.NoError(t, err)
	require.True(t, hasTransferFinding(safe, "retention_difference"))
	confirmation := transferReviewConfirmation(safe)
	confirmation.Warnings = nil
	_, err = b.Service.Confirm(ctx, b.Actor, confirmation)
	require.ErrorIs(t, err, transfer.ErrDenied)
	confirmation = transferReviewConfirmation(safe)
	job, err := b.Service.Confirm(ctx, b.Actor, confirmation)
	require.NoError(t, err)
	require.Nil(t, job.Review.Inventory.MaintenanceConcurrency)
	staged := downloadTransferManually(t, a, b, job)
	require.Equal(t, transfer.Preparing, staged.Phase)
	claim, err := b.Store.Claim(ctx, "policy-preparation", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	setTransferRetention(t, b, 7)
	fingerprint, err := b.Store.PrepareDestination(ctx, *claim)
	require.ErrorIs(t, err, transfer.ErrStale)
	require.Empty(t, fingerprint)
	current, err := b.Store.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Empty(t, current.PreparedReceipt)
	assertTransferNotPublished(t, b, job)
	setTransferRetention(t, b, 60)
	require.NoError(t, b.Admin.Exec("ALTER TABLE knowledge_ingests ADD COLUMN transfer_schema_probe text").Error)
	fingerprint, err = b.Store.PrepareDestination(ctx, *claim)
	require.ErrorIs(t, err, transfer.ErrStale)
	require.Empty(t, fingerprint)
	require.NoError(t, b.Admin.Exec("ALTER TABLE knowledge_ingests DROP COLUMN transfer_schema_probe").Error)
	require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "", false))
	stop := startTransferWorker(t, b.Service)
	waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
	stop()
	released, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	awaiting := claimTransferWhenDue(t, b, "policy-release-recovery")
	require.NoError(t, b.Store.SavePeerState(ctx, *awaiting, *released))
	require.NoError(t, b.Store.FinishAttempt(ctx, *awaiting, nil, "", false))
	activation := claimTransferWhenDue(t, b, "policy-activation")
	setTransferRetention(t, b, 7)
	require.ErrorIs(t, b.Store.Activate(ctx, *activation, released.Decision), transfer.ErrStale)
	assertTransferNotPublished(t, b, job)
	setTransferRetention(t, b, 60)
	require.NoError(t, b.Admin.Exec("ALTER TABLE knowledge_ingests ADD COLUMN transfer_schema_probe text").Error)
	require.ErrorIs(t, b.Store.Activate(ctx, *activation, released.Decision), transfer.ErrStale)
	assertTransferNotPublished(t, b, job)
	require.NoError(t, b.Admin.Exec("ALTER TABLE knowledge_ingests DROP COLUMN transfer_schema_probe").Error)
	require.NoError(t, b.Store.Activate(ctx, *activation, released.Decision))
	require.NoError(t, b.Store.FinishAttempt(ctx, *activation, nil, "", false))
	startTransferWorker(t, b.Service)
	require.True(t, waitTransferPhase(t, b, job.ID, transfer.Completed).Activated)
	waitTransferPhase(t, a, job.ID, transfer.Completed)
}

func TestTeamTransferPreservesExistingPrivacyHistory(t *testing.T) {
	ctx := t.Context()
	source := newTransferDatabaseWithInstaller(t, "transfer-fixture-model", 3, storage.StopBeforeDeletionForTest(t))
	team, historical := source.legacyTeam(t, "existing-privacy-history")
	hold := uuid.New()
	require.NoError(t, source.RLS.WithSystemTx(ctx, source.Admin, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO private_memory_legal_holds(id,team_id,space_id,reason_code,actor_class)
 VALUES(?,?,?,'historical','control')`, hold, team, historical.MemorySpaceID).Error
	}))
	require.NoError(t, storage.RunUp(ctx, source.Admin))
	retained, err := accesspg.NewCredentialRepository(source.App, source.RLS, nil).GetByIDForTeam(ctx, team, historical.ID)
	require.NoError(t, err)
	require.NotNil(t, retained)
	require.Equal(t, historical.MemorySpaceID, retained.MemorySpaceID)
	a, b := privacyHostFor(t, source), newPrivacyHost(t)
	erased := a.credential(t, team, "erased-before-transfer")
	old := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Microsecond)
	ingest, evidence := uuid.New(), uuid.New()
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,status,idempotency_key,request_hash,created_at,updated_at,completed_at,space_id,space_generation) VALUES(?,?,?,'completed','aged-private-intake','aged-request',?,?,?,?,?)", team, ingest, retained.OwnerID, old, old, old, retained.MemorySpaceID, retained.MemorySpaceGeneration).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,evidence_index,content,content_hash,created_at,space_id,space_generation) VALUES(?,?,?,?,0,?,?,?,?,?)", team, evidence, ingest, retained.OwnerID, "Aged retained private Evidence.", transfer.Digest([]byte("Aged retained private Evidence.")), old, retained.MemorySpaceID, retained.MemorySpaceGeneration).Error
	}))
	configuration, err := a.Config(ctx)
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		documents, err := a.Knowledge.TransferSearchPlanTx(ctx, tx, team.String(), configuration.ActiveContract)
		if err != nil {
			return err
		}
		for _, document := range documents {
			if err := a.Knowledge.PublishTransferSearchTx(ctx, tx, configuration.ActiveContract, document, []float32{1, 0, 0}); err != nil {
				return err
			}
		}
		return nil
	}))
	erasedEvidence := a.remember(t, erased, domain.MemorySpacePrivate, "Erased material must never return.")
	operation, created, err := a.owner.RequestControlErasure(ctx, erased.MemorySpaceID, privacycontract.Hash("scope", "pre-transfer-erasure"), privacycontract.Hash("request", "pre-transfer-erasure"), "history_test")
	require.NoError(t, err)
	require.True(t, created)
	claim, err := a.owner.ClaimNext(ctx, "pre-transfer-erasure", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, operation.ID, claim.ID)
	completed, err := a.owner.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	snapshots := map[string]string{}
	for _, name := range []string{"private_memory_erasure_operations", "private_memory_erased_operations", "memory_spaces"} {
		snapshots[name] = transferRelationSnapshot(t, a.transferDatabaseFixture, team, name)
	}
	jobID := publishPrivacyMove(t, a, b, team)
	job, err := a.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	category := job.Review.Inventory.Categories[sectionFor("private_memory_legal_holds")]
	require.Equal(t, "private_memory_legal_holds", category.Name)
	require.Zero(t, category.Rows)
	var recorded bool
	require.NoError(t, a.Admin.Raw(`SELECT EXISTS(SELECT FROM private_memory_legal_holds
 WHERE id=? AND team_id=? AND space_id=? AND retired_at IS NOT NULL)`, hold, team, retained.MemorySpaceID).Row().Scan(&recorded))
	require.True(t, recorded)
	for _, host := range []*privacyHost{a, b} {
		slot := inventory[sectionFor("private_memory_legal_holds")]
		var empty bool
		require.NoError(t, host.RLS.WithSystemTx(ctx, host.App, func(tx *gorm.DB) error {
			return tx.Raw("SELECT NOT EXISTS(SELECT FROM private_memory_legal_holds t WHERE "+slot.Scope+")", team).Row().Scan(&empty)
		}))
		require.True(t, empty)
	}
	for name, before := range snapshots {
		require.JSONEq(t, before, transferRelationSnapshot(t, b.transferDatabaseFixture, team, name), name)
	}
	b.evidence(t, team, erasedEvidence, false)
	b.evidence(t, team, evidence.String(), true)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		var age time.Time
		var active, released int
		if err := tx.Raw("SELECT private_content_at FROM memory_spaces WHERE id=?", retained.MemorySpaceID).Row().Scan(&age); err != nil {
			return err
		}
		require.True(t, old.Equal(age))
		if err := tx.Raw("SELECT count(*) FILTER (WHERE released_at IS NULL),count(*) FILTER (WHERE released_at IS NOT NULL) FROM private_memory_legal_holds WHERE space_id=?", retained.MemorySpaceID).Row().Scan(&active, &released); err != nil {
			return err
		}
		require.Zero(t, active)
		require.Zero(t, released)
		return nil
	}))
}

func transferPersonalCredential(t *testing.T, f *transferDatabaseFixture, team, identity uuid.UUID) (*domain.Credential, string) {
	t.Helper()
	raw, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	hash, err := crypto.HashKey(raw)
	require.NoError(t, err)
	ctx := testfixture.EmployeeSession(t, t.Context(), f.App, f.RLS, team, identity)
	actor, _ := requestctx.ActorFromContext(ctx)
	member := actor.MembershipID
	key := &domain.Credential{ID: uuid.New(), TeamID: team, Name: "SSO personal transfer key " + uuid.NewString(), OwnerIdentityID: &identity, OwnerMembershipID: member, Class: domain.PersonalCredential, KeyHash: hash, KeyPrefix: crypto.GetKeyPrefix(raw), KeySuffix: crypto.GetKeySuffix(raw), Scopes: []string{"read"}}
	owner := accesspg.NewCredentialRepository(f.App, f.RLS, nil)
	require.NoError(t, owner.CreateCredential(ctx, key))
	loaded, err := owner.GetActiveByPrefix(t.Context(), key.KeyPrefix)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	return loaded, raw
}

func testDirectoryMappingOrder(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, _ := a.team(t, "legacy-group-order")
	existing, _ := b.team(t, "local-group-order")
	// Both mappings used to have two scopes. The first group wins the tie.
	// Only the selected group contributes to the SQL check for shared writes.
	setup := func(host *privacyHost, local uuid.UUID) (uuid.UUID, func(bool, string)) {
		provider, identity, mapping := host.sso(t, local, "mapping-owner")
		sso := accesspg.NewSSORepository(host.App, host.RLS)
		mapping.Role = "member"
		mapping.Scopes = []string{"read", "feedback:read"}
		require.NoError(t, sso.UpdateMapping(ctx, mapping))
		writer := &domain.SSOGroupMapping{ProviderID: provider.ID, TeamID: local, GroupID: "writers", GroupName: "Writers", Scopes: []string{"read", "write"}, Role: "member", Enabled: true}
		require.NoError(t, sso.CreateMapping(ctx, writer))
		directory := accesspg.NewDirectoryIdentityRepository(host.App, host.RLS)
		connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+?)(?P<role>Reader)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"Reader": {Role: "member", Scopes: []string{"read", "feedback:read"}}}, MaxAutoTeams: 5, CredentialVersion: 1}
		require.NoError(t, directory.CreateDirectoryConnector(ctx, connector))
		syncer := accessservice.NewDirectoryIdentityService(directory, accessservice.DirectoryIdentityConfig{})
		connector.RoleEntitlements["Reader"] = domain.DirectoryRoleEntitlement{Role: "member", Scopes: []string{"read"}}
		saved, err := syncer.UpdateConnector(ctx, *connector)
		require.NoError(t, err)
		require.Contains(t, saved.RoleEntitlements["Reader"].Scopes, "feedback:read")
		user, err := directory.UpsertDirectoryUser(ctx, domain.DirectoryUser{ConnectorID: connector.ID, ExternalID: identity.Subject, UserName: "owner@example.test", DisplayName: "Mapping Owner", Active: true})
		require.NoError(t, err)
		require.Equal(t, identity.ID, user.IdentityID)
		reader, err := directory.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: mapping.GroupID, DisplayName: "Middle", Active: true})
		require.NoError(t, err)
		write, err := directory.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: writer.GroupID, DisplayName: "First", Active: true})
		require.NoError(t, err)
		for _, id := range []uuid.UUID{reader.ID, write.ID} {
			require.NoError(t, syncer.ReplaceGroupMembers(ctx, connector.ID, id, []uuid.UUID{user.ID}))
		}
		validator := accessservice.NewSSOService(sso, accessservice.SSOConfig{})
		credentials := accesspg.NewCredentialRepository(host.App, host.RLS, nil)
		return identity.ID, func(writerFirst bool, prefix string) {
			// Replacing members also advances the group's edit version.
			current, err := syncer.GetGroup(ctx, connector.ID, write.ID)
			require.NoError(t, err)
			if writerFirst {
				current.DisplayName = "First"
			} else {
				current.DisplayName = "Third"
			}
			_, err = directory.UpsertDirectoryGroup(ctx, *current)
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, syncer.ReplaceGroupMembers(ctx, connector.ID, write.ID, []uuid.UUID{user.ID}))
				loaded, err := credentials.GetActiveByPrefix(ctx, prefix)
				require.NoError(t, err)
				require.NotNil(t, loaded)
				valid, err := validator.ValidateCredential(ctx, loaded)
				require.NoError(t, err)
				require.NotContains(t, valid.Scopes, "feedback:read")
				require.False(t, valid.MemoryCapabilities().TeamShared.Write)
				require.Equal(t, []string{"read"}, valid.Scopes)
				if writerFirst {
					require.Equal(t, writer.GroupID, valid.SSOGroupID)
					host.remember(t, valid, domain.MemorySpacePrivate, "Private directory note "+uuid.NewString())
				} else {
					require.Equal(t, mapping.GroupID, valid.SSOGroupID)
					require.Equal(t, []string{"read"}, valid.Scopes)
				}
			}
		}
	}
	owner, local := setup(a, team)
	_, destination := setup(b, existing)
	key, _ := transferPersonalCredential(t, a.transferDatabaseFixture, team, owner)
	local(false, key.KeyPrefix)
	local(true, key.KeyPrefix)
	publishPrivacyMove(t, a, b, team)
	destination(false, key.KeyPrefix)
	destination(true, key.KeyPrefix)
}

func TestTeamTransferSSOIdentityAndPersonalCredentials(t *testing.T) {
	t.Run("legacy directory group order", testDirectoryMappingOrder)
	t.Run("conflicting links and shared email", func(t *testing.T) {
		a, b := newPrivacyHost(t), newPrivacyHost(t)
		ctx := t.Context()
		team, _ := a.team(t, "identity-link-source")
		existing, _ := b.team(t, "identity-link-existing")
		sourceProvider, sourceIdentity, _ := a.sso(t, team, "source-subject")
		_, destinationIdentity, _ := b.sso(t, existing, "source-subject")
		sourceIdentity.Email = "shared@example.test"
		sourceIdentity.DisplayName = "Same display name"
		sourceOwner := accesspg.NewSSORepository(a.App, a.RLS)
		destinationOwner := accesspg.NewSSORepository(b.App, b.RLS)
		require.NoError(t, sourceOwner.UpsertIdentity(ctx, sourceIdentity))
		destinationIdentity.ExternalID = "different-external"
		require.NoError(t, destinationOwner.UpsertIdentity(ctx, destinationIdentity))
		choice, pairing := pairedTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
		selection := transfer.Selection{Choice: choice.Reference, DestinationName: "identity-link-incoming"}
		conflicted, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
		require.NoError(t, err)
		require.Equal(t, "blocked", conflicted.Status)
		require.True(t, hasTransferFinding(conflicted, "identity_conflict"))
		_, err = b.Service.Confirm(ctx, b.Actor, transferReviewConfirmation(conflicted))
		require.ErrorIs(t, err, transfer.ErrBlocked)
		destinationIdentity.Subject = "different-subject"
		destinationIdentity.Email = sourceIdentity.Email
		destinationIdentity.DisplayName = sourceIdentity.DisplayName
		require.NoError(t, destinationOwner.UpsertIdentity(ctx, destinationIdentity))
		safe, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
		require.NoError(t, err)
		require.NotEqual(t, "blocked", safe.Status)
		require.True(t, hasTransferFinding(safe, "sso_secret_setup_"+sourceProvider.ID.String()))
		publishPrivacyMove(t, a, b, team)
		require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			var identities, spaces int
			if err := tx.Raw("SELECT count(*) FROM sso_identities WHERE email=? AND id IN (?,?)", sourceIdentity.Email, sourceIdentity.ID, destinationIdentity.ID).Row().Scan(&identities); err != nil {
				return err
			}
			require.Equal(t, 2, identities)
			if err := tx.Raw("SELECT count(DISTINCT space.id) FROM team_memberships membership JOIN memory_spaces space ON space.owner_membership_id=membership.id WHERE membership.actor_identity_id IN (?,?) AND space.kind='private'", sourceIdentity.ID, destinationIdentity.ID).Row().Scan(&spaces); err != nil {
				return err
			}
			require.Equal(t, 2, spaces)
			return nil
		}))
	})
	t.Run("personal keys require current entitlement", func(t *testing.T) {
		a, b := newPrivacyHost(t), newPrivacyHost(t)
		ctx := t.Context()
		setCache := func(repo accessservice.SSOStore, cache domain.SSOEntitlementCache) {
			provider, err := repo.GetProvider(ctx, cache.ProviderID)
			require.NoError(t, err)
			require.NotNil(t, provider)
			check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: cache.Subject, AuthorityRevision: provider.AuthorityRevision})
			require.NoError(t, err)
			cache.Check = check
			cache.CheckedAt = check.StartedAt
			cache.ExpiresAt = check.StartedAt.Add(time.Hour)
			require.NoError(t, repo.SetEntitlementCache(ctx, cache))
		}
		team, _ := a.team(t, "personal-source")
		existing, _ := b.team(t, "personal-existing")
		sourceProvider, sourceIdentity, sourceMapping := a.sso(t, team, "personal-key-owner")
		destinationProvider, destinationIdentity, _ := b.sso(t, existing, "personal-key-owner")
		sourceOwner := accesspg.NewSSORepository(a.App, a.RLS)
		deniedIdentity := &domain.SSOIdentity{ID: uuid.New(), ProviderID: sourceProvider.ID, Subject: "source-denied-owner", ExternalID: "source-denied-owner", Active: true}
		require.NoError(t, sourceOwner.UpsertIdentity(ctx, deniedIdentity))
		_, err := sourceOwner.UpsertTeamMembershipForMapping(ctx, *deniedIdentity, *sourceMapping, "Initially entitled owner")
		require.NoError(t, err)
		for _, identity := range []*domain.SSOIdentity{sourceIdentity, deniedIdentity} {
			setCache(sourceOwner, domain.SSOEntitlementCache{ProviderID: sourceProvider.ID, Subject: identity.Subject, Groups: []string{sourceMapping.GroupID}, Status: "active", CheckedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		}
		personal, raw := transferPersonalCredential(t, a.transferDatabaseFixture, team, sourceIdentity.ID)
		denied, _ := transferPersonalCredential(t, a.transferDatabaseFixture, team, deniedIdentity.ID)
		private := a.remember(t, personal, domain.MemorySpacePrivate, "Personal key keeps its own credential-private space.")
		require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE team_memberships SET status='suspended' WHERE team_id=? AND actor_identity_id=?", team, deniedIdentity.ID).Error
		}))
		publishPrivacyMove(t, a, b, team)
		credentials := accesspg.NewCredentialRepository(b.App, b.RLS, nil)
		ssoOwner := accesspg.NewSSORepository(b.App, b.RLS)
		validator := accessservice.NewSSOService(ssoOwner, accessservice.SSOConfig{})
		setCache(ssoOwner, domain.SSOEntitlementCache{ProviderID: destinationProvider.ID, Subject: destinationIdentity.Subject, Status: "denied", Groups: []string{}, CheckedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		loaded, err := credentials.GetActiveByPrefix(ctx, personal.KeyPrefix)
		require.NoError(t, err)
		require.NotNil(t, loaded)
		require.Equal(t, &destinationIdentity.ID, loaded.OwnerIdentityID)
		valid, err := validator.ValidateCredential(ctx, loaded)
		require.ErrorIs(t, err, accessservice.ErrSSOAccessDenied)
		require.Nil(t, valid)
		groups, err := ssoOwner.ListMappingsForGroups(ctx, destinationProvider.ID, []string{sourceMapping.GroupID})
		require.NoError(t, err)
		var incoming domain.SSOGroupMapping
		for _, mapping := range groups {
			if mapping.TeamID == team {
				incoming = *mapping
			}
		}
		require.Equal(t, team, incoming.TeamID)
		_, err = ssoOwner.UpsertTeamMembershipForMapping(ctx, *destinationIdentity, incoming, "Fresh destination entitlement")
		require.NoError(t, err)
		setCache(ssoOwner, domain.SSOEntitlementCache{ProviderID: destinationProvider.ID, Subject: destinationIdentity.Subject, Status: "active", Groups: []string{sourceMapping.GroupID}, CheckedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		loaded, err = credentials.GetActiveByPrefix(ctx, personal.KeyPrefix)
		require.NoError(t, err)
		require.NotNil(t, loaded)
		require.True(t, crypto.VerifyKey(raw, loaded.KeyHash))
		valid, err = validator.ValidateCredential(ctx, loaded)
		require.NoError(t, err)
		require.NotNil(t, valid)
		require.Equal(t, personal.MemorySpaceID, valid.MemorySpaceID)
		require.ElementsMatch(t, personal.Scopes, valid.Scopes)
		b.evidence(t, team, private, true)
		require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			var humanSpace uuid.UUID
			if err := tx.Raw("SELECT space.id FROM memory_spaces space JOIN team_memberships membership ON membership.id=space.owner_membership_id WHERE membership.team_id=? AND membership.actor_identity_id=? AND space.kind='private'", team, destinationIdentity.ID).Row().Scan(&humanSpace); err != nil {
				return err
			}
			require.NotEqual(t, humanSpace, valid.MemorySpaceID)
			return nil
		}))
		deniedIdentity.ProviderID = destinationProvider.ID
		setCache(ssoOwner, domain.SSOEntitlementCache{ProviderID: destinationProvider.ID, Subject: deniedIdentity.Subject, Status: "active", Groups: []string{sourceMapping.GroupID}, CheckedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		_, err = ssoOwner.UpsertTeamMembershipForMapping(ctx, *deniedIdentity, incoming, "Cannot revive source-denied owner")
		require.ErrorIs(t, err, accesscontract.ErrImportedMembershipDenied)
		loadedDenied, err := credentials.GetActiveByPrefix(ctx, denied.KeyPrefix)
		require.NoError(t, err)
		require.Nil(t, loadedDenied)
		// The key transfers with its owner, but authentication excludes it.
		storedDenied, err := credentials.GetByIDForTeam(ctx, team, denied.ID)
		require.NoError(t, err)
		require.NotNil(t, storedDenied)
		require.Equal(t, domain.PersonalCredential, storedDenied.Class)
		require.Equal(t, &deniedIdentity.ID, storedDenied.OwnerIdentityID)
		require.Equal(t, denied.OwnerMembershipID, storedDenied.OwnerMembershipID)
		require.Equal(t, &destinationProvider.ID, storedDenied.SSOProviderID)
		require.Equal(t, deniedIdentity.Subject, storedDenied.SSOSubject)
		require.Empty(t, storedDenied.EffectiveMemoryGrants)
		valid, err = validator.ValidateCredential(ctx, storedDenied)
		require.ErrorIs(t, err, accessservice.ErrSSOAccessDenied)
		require.Nil(t, valid)
		require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			var allowed bool
			if err := tx.Raw("SELECT dense_mem_sso_memory_grants(?,?) @> ARRAY['read','write']::text[]", team, destinationIdentity.ID).Row().Scan(&allowed); err != nil {
				return err
			}
			require.True(t, allowed)
			if err := tx.Exec("UPDATE team_memberships SET transfer_access_denied=true WHERE team_id=? AND actor_identity_id=?", team, destinationIdentity.ID).Error; err != nil {
				return err
			}
			var grants int
			if err := tx.Raw("SELECT cardinality(dense_mem_sso_memory_grants(?,?))", team, destinationIdentity.ID).Row().Scan(&grants); err != nil {
				return err
			}
			require.Zero(t, grants)
			return nil
		}))
	})
}
