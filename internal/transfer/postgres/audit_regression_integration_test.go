//go:build integration

package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	pgdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func transferUpgradeDatabase(t *testing.T, f *transferDatabaseFixture) *gorm.DB {
	t.Helper()
	var role string
	require.NoError(t, f.App.Raw("SELECT current_user").Row().Scan(&role))
	require.NoError(t, f.Admin.Exec("CREATE DATABASE transfer_upgrade").Error)
	require.NoError(t, f.Admin.Exec("GRANT CONNECT, CREATE, TEMPORARY ON DATABASE transfer_upgrade TO "+pq.QuoteIdentifier(role)).Error)
	connect := func(original *gorm.DB) *gorm.DB {
		dsn, err := url.Parse(original.Dialector.(*pgdriver.Dialector).DSN)
		require.NoError(t, err)
		dsn.Path = "/transfer_upgrade"
		db, err := gorm.Open(pgdriver.Open(dsn.String()), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		return db
	}
	admin := connect(f.Admin)
	require.NoError(t, admin.Exec("CREATE EXTENSION IF NOT EXISTS pgcrypto").Error)
	require.NoError(t, admin.Exec("CREATE EXTENSION IF NOT EXISTS vector").Error)
	require.NoError(t, admin.Exec("GRANT USAGE, CREATE ON SCHEMA public TO "+pq.QuoteIdentifier(role)).Error)
	return connect(f.App)
}

func assertTransferPolicies(t *testing.T, app *gorm.DB, rls *storage.RLS, team uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	var bypass bool
	require.NoError(t, app.Raw("SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Row().Scan(&bypass))
	require.False(t, bypass)
	_, err := NewStore(app, rls).Identity(ctx)
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		// Let PostgreSQL normalize the expected policy expression alongside the installed policies.
		if err := tx.Exec("CREATE TEMP TABLE transfer_policy_reference(id uuid) ON COMMIT DROP").Error; err != nil {
			return err
		}
		if err := tx.Exec(`CREATE POLICY expected ON transfer_policy_reference
			USING (current_setting('app.tx_mode',true) IN ('system','migration'))`).Error; err != nil {
			return err
		}
		var total, valid int
		if err := tx.Raw(`WITH expected AS (
				SELECT pg_get_expr(polqual,polrelid) AS predicate
				FROM pg_policy WHERE polrelid='pg_temp.transfer_policy_reference'::regclass
			)
			SELECT count(*), count(*) FILTER (WHERE c.relrowsecurity AND c.relforcerowsecurity
				AND (SELECT count(*) FROM pg_policy WHERE polrelid=c.oid)=1
				AND EXISTS (SELECT 1 FROM pg_policies p CROSS JOIN expected e
					WHERE p.schemaname='public' AND p.tablename=c.relname AND p.cmd='ALL'
					AND p.policyname='transfer_internal' AND p.qual=e.predicate AND p.with_check=e.predicate))
			FROM pg_class c WHERE c.relnamespace='public'::regnamespace
			AND c.relkind IN ('r','p') AND starts_with(c.relname,'team_transfer_')`).Row().Scan(&total, &valid); err != nil {
			return err
		}
		require.GreaterOrEqual(t, total, 28)
		require.Equal(t, total, valid)
		var identities int
		if err := tx.Raw("SELECT count(*) FROM team_transfer_identity").Row().Scan(&identities); err != nil {
			return err
		}
		require.Equal(t, 1, identities)
		return nil
	}))
	require.NoError(t, rls.WithTeamTx(ctx, app, team.String(), func(tx *gorm.DB) error {
		var identities int
		if err := tx.Raw("SELECT count(*) FROM team_transfer_identity").Row().Scan(&identities); err != nil {
			return err
		}
		require.Zero(t, identities)
		return nil
	}))
	require.ErrorContains(t, rls.WithTeamTx(ctx, app, team.String(), func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO team_transfer_pairings(id,direction,body,expires_at)
			VALUES (?,'source','{}',clock_timestamp()+interval '1 hour')`, uuid.New()).Error
	}), "row-level security")
}

func TestTeamTransferMigrationAndManifestDrift(t *testing.T) {
	f := newTransferDatabase(t)
	ctx := t.Context()
	freshTeam, _ := f.team(t, "fresh-install")
	assertTransferPolicies(t, f.App, f.RLS, freshTeam)
	require.NoError(t, f.RLS.WithSystemTx(ctx, f.App, func(tx *gorm.DB) error {
		order, err := transferInsertOrderTx(tx)
		if err != nil {
			return err
		}
		positions := make(map[string]int, len(order))
		for index, name := range order {
			positions[name] = index
		}
		space, exists := positions["memory_spaces"]
		require.True(t, exists)
		for _, name := range []string{"remember_item_partitions", "remember_submitted_items", "semantic_assessments"} {
			position, exists := positions[name]
			require.True(t, exists, name)
			require.Less(t, space, position, "%s requires its space during INSERT policy and trigger checks", name)
		}
		require.Less(t, positions["knowledge_ingests"], positions["semantic_assessments"], "assessment scope is inherited from its original ingest during INSERT")
		return nil
	}))

	app := transferUpgradeDatabase(t, f)
	migrator, err := storage.NewLegacyMigrator(app)
	require.NoError(t, err)
	require.NoError(t, migrator.RunUpTo(ctx, 20261211010000))
	team, identity, membership := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, f.RLS.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		var previous bool
		if err := tx.Raw(`SELECT to_regclass('public.team_transfer_jobs') IS NULL
			AND NOT EXISTS(SELECT 1 FROM information_schema.columns
			WHERE table_schema='public' AND table_name='team_memberships' AND column_name='transfer_access_denied')`).Row().Scan(&previous); err != nil {
			return err
		}
		require.True(t, previous)
		if err := tx.Exec("INSERT INTO teams(id,name,status) VALUES (?,'prior team','active')", team).Error; err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO actor_identities(id,kind,team_id,display_name) VALUES (?,'api_client',?,'prior owner')", identity, team).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO team_memberships(id,actor_identity_id,team_id,maximum_grants)
			VALUES (?,?,?,ARRAY['read'])`, membership, identity, team).Error
	}))
	require.NoError(t, migrator.RunUpTo(ctx, 20261213030000))
	require.NoError(t, f.RLS.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		var preserved int
		if err := tx.Raw(`SELECT count(*) FROM teams t JOIN team_memberships m ON m.team_id=t.id
			WHERE t.id=? AND t.name='prior team' AND t.status='active' AND m.id=? AND m.actor_identity_id=?
			AND m.maximum_grants=ARRAY['read']::text[] AND NOT m.transfer_access_denied`,
			team, membership, identity).Row().Scan(&preserved); err != nil {
			return err
		}
		require.Equal(t, 1, preserved)
		return tx.Exec("UPDATE actor_identities SET active=false WHERE id=?", identity).Error
	}))
	assertTransferPolicies(t, app, f.RLS, team)
	// The current manifests require all migrations after the transfer upgrade.
	require.NoError(t, migrator.RunUp(ctx))
	require.NoError(t, storage.RunUp(ctx, app))
	repository := NewStore(app, f.RLS)
	privacy := privacypg.NewPrivateMemoryRepository(app, f.RLS)
	_, err = repository.Schema(ctx)
	require.NoError(t, err)
	require.NoError(t, privacy.Prepare(ctx))
	require.NoError(t, app.Exec("ALTER TABLE team_transfer_fragments NO FORCE ROW LEVEL SECURITY").Error)
	require.ErrorIs(t, privacy.Prepare(ctx), privacypg.ErrPrivateMemoryManifest)
	require.NoError(t, app.Exec("ALTER TABLE team_transfer_fragments FORCE ROW LEVEL SECURITY").Error)
	require.NoError(t, privacy.Prepare(ctx))
	require.NoError(t, app.Exec("CREATE TABLE team_transfer_unclassified_copy(id uuid PRIMARY KEY, space_id uuid)").Error)
	_, err = repository.Schema(ctx)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	require.ErrorIs(t, privacy.Prepare(ctx), privacypg.ErrPrivateMemoryManifest)
}

func TestTeamTransferCredentialVerifierAdmission(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "verifier")
	job := confirmTransfer(t, a, b, team)
	identity, err := b.Store.Identity(t.Context())
	require.NoError(t, err)
	section := sectionFor("credentials")
	require.GreaterOrEqual(t, section, 0)
	require.True(t, key.KeyHash != "")
	for _, test := range []struct {
		name     string
		verifier string
		valid    bool
	}{
		{"canonical", key.KeyHash, true},
		{"malformed", key.KeyHash[:len(key.KeyHash)-1], false},
		{"unsupported_version", strings.Replace(key.KeyHash, "$v=19$", "$v=16$", 1), false},
		{"unsupported_parameters", strings.Replace(key.KeyHash, ",p=", ",p=9", 1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			if !test.valid {
				require.True(t, test.verifier != key.KeyHash)
				rotated, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).RotateForTeam(ctx, team, key.ID, test.verifier, key.KeyPrefix, key.KeySuffix, key.ExpiresAt, accesscontract.Rotation{Revision: key.KeyRevision})
				require.NoError(t, err)
				require.NotNil(t, rotated)
			}
			source, err := a.Store.InspectSource(ctx, team, "")
			require.NoError(t, err)
			blocked := false
			for _, finding := range source.Findings {
				if finding.Code == "credential_verifier_unsupported" && finding.Level == "blocked" {
					blocked = true
				}
			}
			require.Equal(t, !test.valid, blocked)
			require.Equal(t, !test.valid, transfer.ReviewStatus(source.Findings) == "blocked")
			var data []byte
			span := transfer.PartSpan{Section: section}
			require.NoError(t, a.RLS.WithSystemReadOnlyRepeatableTx(ctx, a.App, func(tx *gorm.DB) error {
				var unpaused bool
				if err := tx.Raw(`SELECT status='active' AND NOT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=?)
					FROM teams WHERE id=?`, team, team).Row().Scan(&unpaused); err != nil {
					return err
				}
				require.True(t, unpaused)
				row, size, _, copyID, space, owner, generation, err := readSnapshotFragment(tx, inventory[section], team, &snapshotCursor{})
				if err != nil {
					return err
				}
				require.EqualValues(t, size, len(row))
				require.True(t, bytes.Contains(row, []byte(test.verifier)))
				data = fmt.Appendf(nil, "{\"section\":%d,\"row\":%s}\n", section, row)
				span.CopyID, span.SpaceID, span.OwnerMembershipID, span.Generation = copyID, space, owner, generation
				span.Bytes, span.RowBytes = len(data), int64(len(data))
				return nil
			}))
			// Exercise B's independent verifier gate even when A refuses to start this snapshot.
			rollback := errors.New("discard isolated staged credential")
			err = b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
				part := &transfer.Part{SnapshotID: uuid.New()}
				if err := saveFragmentTx(tx, identity, *job, part, span, data); err != nil {
					return err
				}
				record, stored, err := readStagedRecordTx(tx, identity, job.ID, span.CopyID)
				if err != nil {
					return err
				}
				require.Equal(t, span, stored)
				require.True(t, bytes.Contains(record.Row, []byte(test.verifier)))
				err = validateStagedRecordTx(tx, identity, *job, *record, stored)
				if test.valid {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, transfer.ErrIntegrity)
				}
				var validated, published bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_validated_rows WHERE job_id=?),
					EXISTS(SELECT 1 FROM credentials WHERE team_id=?) OR EXISTS(SELECT 1 FROM teams WHERE id=?)
					OR EXISTS(SELECT 1 FROM evidence_fragments WHERE team_id=?)`, job.ID, team, team, team).Row().Scan(&validated, &published); err != nil {
					return err
				}
				require.Equal(t, test.valid, validated)
				require.False(t, published)
				return rollback
			})
			require.ErrorIs(t, err, rollback)
		})
	}
}

type lostHandoffReply struct {
	source      *transfer.Service
	destination *transfer.PrivateIdentity
	target      string
	dropped     bool
	decision    string
	retried     chan struct{}
	resume      chan struct{}
}

func (p *lostHandoffReply) Exchange(ctx context.Context, _ string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	reply, err := p.source.HandlePeer(ctx, wire)
	if err != nil || p.target == "" {
		return reply, 0, err
	}
	message, err := transfer.Open(p.destination, reply.Source, reply.Envelope, time.Now().UTC())
	if err != nil {
		return nil, 0, err
	}
	if p.target == "release" {
		if message.Purpose != "reply:status" {
			return reply, 0, nil
		}
		var status transfer.PeerStatus
		if err := transfer.DecodePayload(message, &status); err != nil {
			return nil, 0, err
		}
		if status.Job.Phase != transfer.Released {
			return reply, 0, nil
		}
		if status.Decision == "" || p.dropped && p.decision != status.Decision {
			return nil, 0, transfer.ErrIntegrity
		}
		p.decision = status.Decision
	} else if message.Purpose != "reply:"+p.target {
		return reply, 0, nil
	}
	if !p.dropped {
		p.dropped = true
		return nil, 0, &transfer.PeerFailure{Reason: "incomplete_response", Transient: true}
	}
	// Hold the authentic retry reply until the test inspects both committed checkpoints.
	p.target = ""
	close(p.retried)
	select {
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	case <-p.resume:
		return reply, 0, nil
	}
}

func assertTransferPublishedOnce(t *testing.T, b *transferDatabaseFixture, id, team uuid.UUID, evidence string) {
	t.Helper()
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var activations, receipts, fragments int
		if err := tx.Raw(`SELECT
			(SELECT count(*) FROM audit_log WHERE team_id=? AND operation='transfer_activated' AND entity_id=?),
			(SELECT count(*) FROM team_transfer_start_receipts WHERE job_id=?),
			(SELECT count(*) FROM evidence_fragments WHERE team_id=? AND fragment_id=?::uuid)`,
			team, id.String(), id, team, evidence).Row().Scan(&activations, &receipts, &fragments); err != nil {
			return err
		}
		require.Equal(t, 1, activations)
		require.Equal(t, 1, receipts)
		require.Equal(t, 1, fragments)
		return nil
	}))
}

func assertTransferRollbackRefused(t *testing.T, a *transferDatabaseFixture, job *transfer.Job) {
	t.Helper()
	copies := func() int {
		var count int
		require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT count(*) FROM team_transfer_copies
				WHERE job_id=? AND team_id=? AND state='retained'`, job.ID, job.Review.Inventory.TeamID).Row().Scan(&count)
		}))
		return count
	}
	before := copies()
	require.Positive(t, before)
	// Only the migration owner can remove the empty heading schema above transfer.
	owner, err := storage.NewLegacyMigrator(a.Admin)
	require.NoError(t, err)
	require.ErrorContains(t, owner.RunDown(t.Context()), "Restore the offline backup or repair forward")
	// Exercise the transfer guard directly without reversing later migrations.
	db, err := a.App.DB()
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(filepath.Join(storage.LegacyMigrationsDir(), "v2_8")), goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	_, err = provider.ApplyVersion(t.Context(), 20261213030000, false)
	require.ErrorContains(t, err, "team transfer requires forward recovery for state and copy lineage")
	require.Equal(t, before, copies())
	preserved, err := a.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Completed, preserved.Phase)
	require.True(t, preserved.Decision != "" && preserved.Decision == job.Decision)
}

// Staging disposal uses the signed transfer inventory. Preparing the live
// erasure manifest must wait until both hosts have the current schema.
func clearHandoffStaging(t *testing.T, source, destination *transferDatabaseFixture, jobID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	staging := func(f *transferDatabaseFixture) *privacyHost {
		owner := privacypg.NewPrivateMemoryRepository(f.App, f.RLS)
		f.Store.WithPrivacyOwner(owner)
		return &privacyHost{f, owner}
	}
	a, b := staging(source), staging(destination)
	job, err := a.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	require.NoError(t, a.Store.EnsureStagingDisposal(ctx, *job))
	ops, err := a.Service.ListPrivacy(ctx, a.Actor, jobID, 100, 0)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	id := ops[0].ID
	defer runPrivacyWorker(t, a.Service)()
	defer runPrivacyWorker(t, b.Service)()
	waitPrivacyReview(t, a, b, jobID, id, false, false)
	a.approve(t, id)
	b.approve(t, id)
	verifyPrivacyCompletion(t, a, b, jobID, id)
}

func verifyHandoffPrivacy(t *testing.T, source, destination *transferDatabaseFixture, job, team, space, id uuid.UUID, evidence string) {
	t.Helper()
	a, b := privacyHostFor(t, source), privacyHostFor(t, destination)
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		var state string
		if err := tx.Raw("SELECT state FROM team_transfer_fences WHERE team_id=? AND job_id=?", team, job).Row().Scan(&state); err != nil {
			return err
		}
		require.Equal(t, "released", state)
		return nil
	}))
	if id == uuid.Nil {
		id, _ = b.request(t, job, space)
	}
	defer runPrivacyWorker(t, a.Service)()
	defer runPrivacyWorker(t, b.Service)()
	left, right := approveErasure(t, a, b, job, id)
	a.execute(t, a.claim(t, left))
	b.execute(t, b.claim(t, right))
	verifyPrivacyCompletion(t, a, b, job, id)
	for _, host := range []*privacyHost{a, b} {
		host.evidence(t, team, evidence, false)
	}
}

// v2 read the space and generation of outcome rows from their parent.
// Recreate that historical metadata in the stopped fixture after the real
// staging purge. The current snapshotter has no feedback-specific lookups.
func restoreLegacyOutcomeSpaces(t *testing.T, host *transferDatabaseFixture, job uuid.UUID) {
	t.Helper()
	require.NoError(t, host.RLS.WithSystemTx(t.Context(), host.Admin, func(tx *gorm.DB) error {
		result := tx.Exec(`UPDATE team_transfer_record_copies c SET space_id=e.space_id,space_generation=e.space_generation
 FROM team_transfer_jobs j,recall_feedback_events e
 WHERE j.id=? AND c.job_id=j.id AND c.state='staged'
 AND j.body#>'{review,inventory,categories}'->c.section->>'name' IN ('recall_outcomes','recall_rerank_outcomes')
 AND c.copy_id=dense_mem_transfer_copy_key(j.body#>'{review,inventory,categories}'->c.section->>'name',jsonb_build_array(e.recall_id))`, job)
		require.NoError(t, result.Error)
		require.EqualValues(t, 4, result.RowsAffected)
		return nil
	}))
}

func assertFrozenGrantProjection(t *testing.T, source *transferDatabaseFixture, key *domain.Credential, id uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	service := accessservice.NewOAuthASService(accessservice.OAuthASDeps{Store: accesspg.NewOAuthASRepository(source.App, source.RLS)})
	listed, total, err := service.ListGrants(ctx, &key.TeamID, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	owned, err := service.ListOwnedGrants(ctx, domain.OAuthGrantOwnerFilter{TeamID: key.TeamID, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &key.ID})
	require.NoError(t, err)
	for _, grants := range [][]*domain.OAuthGrant{listed, owned} {
		require.Len(t, grants, 1)
		require.Equal(t, id, grants[0].ID)
		require.Equal(t, []string{"read"}, grants[0].Scopes)
	}
	var stored []string
	require.NoError(t, source.RLS.WithSystemReadOnlyRepeatableTx(ctx, source.App, func(tx *gorm.DB) error {
		return tx.Raw("SELECT scopes FROM oauth_grants WHERE id=? AND revoked_at IS NULL AND expires_at>now()", id).Row().Scan(pq.Array(&stored))
	}))
	require.Equal(t, []string{"read", "feedback:read"}, stored)
}

func seedTransferOAuthGrants(t *testing.T, source *transferDatabaseFixture, keys ...*domain.Credential) {
	t.Helper()
	require.NoError(t, source.RLS.WithSystemTx(t.Context(), source.App, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO oauth_clients(client_id,registration_kind,redirect_uris)
            VALUES('transfer-client','dcr',ARRAY['http://127.0.0.1/callback'])`).Error; err != nil {
			return err
		}
		for _, key := range keys {
			if err := tx.Exec(`INSERT INTO oauth_grants(id,client_id,auth_source,team_id,identity_id,membership_id,
                owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at)
                VALUES(gen_random_uuid(),'transfer-client','team_key',?,?,?,?,?,?,'https://memory.example.test/mcp',ARRAY['read'],now()+interval '1 hour')`,
				key.TeamID, key.ActorIdentityID, key.MembershipID, key.OwnerID, key.ID, accessservice.HashSSOToken(key.KeyHash)).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`INSERT INTO oauth_authorization_codes(code_hash,client_id,redirect_uri,code_challenge,code_challenge_method,
                auth_source,team_id,identity_id,membership_id,owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at)
            SELECT id::text,client_id,'http://127.0.0.1/callback','challenge','S256',auth_source,team_id,identity_id,membership_id,
                owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at FROM oauth_grants WHERE client_id='transfer-client';
            INSERT INTO oauth_access_tokens(token_hash,grant_id,expires_at)
                SELECT id::text,id,expires_at FROM oauth_grants WHERE client_id='transfer-client';
            INSERT INTO oauth_refresh_tokens(id,token_hash,grant_id,expires_at)
                SELECT gen_random_uuid(),id::text,id,expires_at FROM oauth_grants WHERE client_id='transfer-client'`).Error
	}))
}

// Seed two grants hidden by the old installation-wide provider. Only the
// team still served here can have its rows changed after the handoff.
func seedTransferOAuthHistory(t *testing.T, source *transferDatabaseFixture, moving, staying *domain.Credential) func() {
	t.Helper()
	ctx := t.Context()
	keys := []*domain.Credential{moving, staying}
	seedTransferOAuthGrants(t, source, keys...)
	require.NoError(t, source.RLS.WithSystemTx(ctx, source.App, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO sso_providers(name,kind,issuer_url,client_id,enabled,protected_resource_config)
                VALUES('legacy','generic_oidc','https://issuer.example.test','browser',true,'{"enabled":true}')`).Error
	}))
	return func() {
		t.Helper()
		require.NoError(t, source.RLS.WithSystemReadOnlyRepeatableTx(ctx, source.App, func(tx *gorm.DB) error {
			for _, key := range keys {
				var released, revoked, accessRevoked, refreshRevoked, expired bool
				var reason string
				err := tx.Raw(`SELECT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=g.team_id AND f.direction='source' AND f.state='released'),
                    g.revoked_at IS NOT NULL, a.revoked_at IS NOT NULL, r.revoked_at IS NOT NULL, c.expires_at<=now(), g.revoked_reason
                    FROM oauth_grants g JOIN oauth_access_tokens a ON a.grant_id=g.id JOIN oauth_refresh_tokens r ON r.grant_id=g.id
                    JOIN oauth_authorization_codes c ON c.code_hash=g.id::text AND c.used_at IS NULL
                    WHERE g.team_id=? AND g.client_id='transfer-client'`, key.TeamID).Row().Scan(&released, &revoked, &accessRevoked, &refreshRevoked, &expired, &reason)
				if err != nil {
					return err
				}
				require.Equal(t, key == moving, released)
				for _, changed := range []bool{revoked, accessRevoked, refreshRevoked, expired} {
					require.Equal(t, key == staying, changed)
				}
				if key == staying {
					require.Equal(t, "external_authority_retired", reason)
				} else {
					require.Empty(t, reason)
				}
			}
			return nil
		}))
	}
}

func TestTeamTransferLostHandoffReplies(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	run := func(scenario string, prefix int64) func(*testing.T) {
		return func(t *testing.T) {
			target, upgrade := strings.CutPrefix(scenario, "upgrade_")
			a, b := a, b
			current := inventory
			legacy := upgrade && prefix == 0
			if upgrade && prefix < storage.V3AuditRetentionVersion {
				// These serial subtests need the old sorted ordinals even when all
				// three legacy sections are empty. Restore after both workers stop.
				t.Cleanup(func() { inventory = current })
				inventory = append(slices.Clone(current), teamRelation("recall_feedback_events"))
				for _, name := range []string{"recall_outcomes", "recall_rerank_outcomes"} {
					inventory = append(inventory, relation{Name: name, Scope: "t.recall_id IN (SELECT recall_id FROM recall_feedback_events WHERE team_id=$1)", Projection: "to_jsonb(t)"})
				}
				sort.Slice(inventory, func(i, j int) bool { return inventory[i].Name < inventory[j].Name })
			}
			if upgrade {
				install := storage.RunLegacyUp
				switch prefix {
				case storage.V3IntegrityVersion:
					install = func(_ context.Context, db *gorm.DB) error {
						storage.StopAtIntegrityForTest(t, db)
						return nil
					}
				case storage.V3AuditRetentionVersion:
					install = storage.StopBeforeDeletionForTest(t)
				}
				peer := func() *transferDatabaseFixture {
					return newTransferDatabaseWithInstaller(t, "transfer-fixture-model", 3, install)
				}
				a, b = peer(), peer()
			}
			ctx := t.Context()
			var grantID uuid.UUID
			var verifyHistory func()
			var team uuid.UUID
			var key *domain.Credential
			var evidence string
			var restore func()
			text := "One durable copy after a lost " + target + " response."
			if upgrade {
				team, key = a.legacyTeam(t, "lost-"+target)
				evidence = storage.SeedLegacyPrivateEvidenceForTest(t, a.Admin, key, text).String()
				restore = a.legacyRetirementView(t)
			} else {
				team, key = a.team(t, "lost-"+target)
				evidence = a.remember(t, key, domain.MemorySpacePrivate, text)
			}
			if legacy {
				_, staying := a.legacyTeam(t, "staying")
				verifyHistory = seedTransferOAuthHistory(t, a, key, staying)
				require.NoError(t, a.RLS.WithSystemTx(ctx, a.Admin, func(tx *gorm.DB) error {
					if target == "release" {
						// These rows travel only in the pre-upgrade handoff.
						if err := tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,space_id,space_generation,query)
 SELECT 'old-'||kind,team_id,id,generation,'retired-transfer-query'
 FROM memory_spaces WHERE id IN (?,?)`, key.MemorySpaceID, key.TeamSharedSpaceID).Error; err != nil {
							return err
						}
						if err := tx.Exec(`INSERT INTO recall_outcomes SELECT recall_id,'[]','legacy' FROM recall_feedback_events;
 INSERT INTO recall_rerank_outcomes SELECT recall_id,'[]','legacy' FROM recall_feedback_events`).Error; err != nil {
							return err
						}
					}
					if err := tx.Raw(`UPDATE oauth_grants SET scopes=ARRAY['read','feedback:read']
 WHERE client_id='transfer-client' AND team_id=? RETURNING id`, team).Row().Scan(&grantID); err != nil {
						return err
					}
					if err := tx.Exec("UPDATE credentials SET scopes=array_append(scopes,'feedback:read') WHERE id=?", key.ID).Error; err != nil {
						return err
					}
					if err := tx.Exec("UPDATE team_memberships SET maximum_grants=array_append(maximum_grants,'feedback:read') WHERE id=?", key.MembershipID).Error; err != nil {
						return err
					}
					return tx.Exec("INSERT INTO membership_grants(membership_id,grant_name) VALUES (?,'feedback:read')", key.MembershipID).Error
				}))
			}
			job := confirmTransfer(t, a, b, team)
			staged := stageTransferManually(t, a, b, job)
			require.Equal(t, transfer.Preparing, staged.Phase)
			identity, err := b.Store.Identity(ctx)
			require.NoError(t, err)
			peer := &lostHandoffReply{source: a.Service, destination: identity, target: target, retried: make(chan struct{}), resume: make(chan struct{})}
			logger := observability.NewWithProtector(slog.LevelError, observability.NewCredentialProtector("control-transfer-fixture"))
			service := transfer.NewService(b.Store, peer, b.Authority, transfer.NewSearchRebuilder(b.Store, semanticwrite.NewProviderExecutor(b.Provider), b.Config, logger), logger)
			stopWorker := startTransferWorker(t, service)
			ready := waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			require.True(t, ready.PreparedReceipt != "")
			release := func() *transfer.Job {
				result, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
				require.NoError(t, err)
				require.True(t, result.Decision != "")
				return result
			}
			var released *transfer.Job
			if target != "prepared" {
				released = release()
			}
			select {
			case <-peer.retried:
			case <-time.After(45 * time.Second):
				t.Fatalf("no retry after lost %s reply", target)
			}
			source, err := a.Store.GetJob(ctx, job.ID)
			require.NoError(t, err)
			dest, err := b.Store.GetJob(ctx, job.ID)
			require.NoError(t, err)
			if upgrade {
				// Admission must refuse before modifying either durable receipt.
				restore()
				for _, host := range []*transferDatabaseFixture{a, b} {
					schema, err := host.Store.Schema(ctx)
					require.NoError(t, err)
					before, err := host.Store.GetJob(ctx, job.ID)
					require.NoError(t, err)
					journal := func() string {
						var rows string
						require.NoError(t, host.Admin.Raw("SELECT jsonb_agg(to_jsonb(g) ORDER BY id)::text FROM goose_db_version g").Row().Scan(&rows))
						return rows
					}
					history := journal()
					reason := "finish transfer recovery"
					if prefix == storage.V3AuditRetentionVersion {
						reason = "complete or cancel transfers and finish privacy recovery"
					}
					require.ErrorContains(t, storage.RunUp(ctx, host.Admin), reason)
					require.Equal(t, history, journal())
					after, err := host.Store.GetJob(ctx, job.ID)
					require.NoError(t, err)
					require.Equal(t, before, after)
					next, err := host.Store.Schema(ctx)
					require.NoError(t, err)
					require.Equal(t, schema, next)
				}
				restore = a.legacyRetirementView(t)
			}
			require.Equal(t, "incomplete_response", dest.LastReason)
			require.True(t, source.PreparedReceipt == ready.PreparedReceipt && dest.PreparedReceipt == ready.PreparedReceipt)
			if target == "acknowledge" {
				require.Equal(t, transfer.Completed, source.Phase)
				require.Equal(t, transfer.Released, dest.Phase)
				require.True(t, dest.Activated && dest.Decision == released.Decision)
				assertTransferPublishedOnce(t, b, job.ID, team, evidence)
			} else {
				require.Equal(t, transfer.AwaitingHandoff, dest.Phase)
				require.False(t, dest.Activated)
				require.True(t, dest.Decision == "")
				if upgrade {
					var published bool
					require.NoError(t, b.RLS.WithSystemReadOnlyRepeatableTx(ctx, b.App, func(tx *gorm.DB) error {
						return tx.Raw("SELECT EXISTS(SELECT FROM credentials WHERE team_id=? AND id=?)", team, key.ID).Row().Scan(&published)
					}))
					require.False(t, published)
				} else {
					unpublished, err := accesspg.NewCredentialRepository(b.App, b.RLS, nil).GetByIDForTeam(ctx, team, key.ID)
					require.NoError(t, err)
					require.Nil(t, unpublished)
				}
				if target == "prepared" {
					require.Equal(t, transfer.AwaitingHandoff, source.Phase)
					require.True(t, source.Decision == "")
					released = release()
				} else {
					require.Equal(t, transfer.Released, source.Phase)
					require.True(t, source.Decision == released.Decision && peer.decision == released.Decision)
				}
			}
			require.True(t, release().Decision == released.Decision)
			close(peer.resume)
			completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
			waitTransferPhase(t, a, job.ID, transfer.Completed)
			require.True(t, completed.Activated && completed.Decision == released.Decision && completed.PreparedReceipt == ready.PreparedReceipt)
			assertTransferPublishedOnce(t, b, job.ID, team, evidence)
			if upgrade {
				stopWorker()
				restore()
				if legacy {
					assertTransferRollbackRefused(t, a, released)
				}
				if prefix < storage.V3AuditRetentionVersion {
					for _, host := range []*transferDatabaseFixture{a, b} {
						require.ErrorContains(t, storage.RunUp(ctx, host.Admin), "finish transfer recovery and staging disposal")
					}
					clearHandoffStaging(t, a, b, job.ID)
					inventory = current
				}
				var pending uuid.UUID
				if legacy && target == "prepared" {
					// Queue an unrelated erasure on the old schema. Resume this
					// exact intent after both peers upgrade and prepare their manifests.
					host := &privacyHost{b, privacypg.NewPrivateMemoryRepository(b.App, b.RLS)}
					pending, _ = host.request(t, job.ID, key.MemorySpaceID)
					require.NotEqual(t, uuid.Nil, pending)
				} else if legacy {
					for _, host := range []*transferDatabaseFixture{a, b} {
						restoreLegacyOutcomeSpaces(t, host, job.ID)
					}
					// An existing local transfer copy hold still blocks the upgrade.
					setCopyHold := func(held bool) {
						require.NoError(t, a.RLS.WithSystemTx(ctx, a.Admin, func(tx *gorm.DB) error {
							result := tx.Exec("UPDATE team_transfer_copies SET local_hold=? WHERE job_id=? AND space_id=?", held, job.ID, key.MemorySpaceID)
							require.Positive(t, result.RowsAffected)
							return result.Error
						}))
					}
					setCopyHold(true)
					require.ErrorContains(t, storage.RunUp(ctx, a.Admin), "reconcile retained or unaccounted Recall copies")
					setCopyHold(false)
				}
				var upgraded string
				for _, host := range []*transferDatabaseFixture{a, b} {
					require.NoError(t, storage.RunUp(ctx, host.Admin))
					require.NoError(t, storage.RunUp(ctx, host.App))
					schema, err := host.Store.Schema(ctx)
					require.NoError(t, err)
					require.NotEqual(t, job.Review.Inventory.Schema, schema)
					if upgraded == "" {
						upgraded = schema
					}
					require.Equal(t, upgraded, schema)
					if legacy {
						require.NoError(t, host.RLS.WithSystemReadOnlyRepeatableTx(ctx, host.App, func(tx *gorm.DB) error {
							var disposed, live int
							if err := tx.Raw(`SELECT count(*) FILTER(WHERE c.state='disposed'),count(*) FILTER(WHERE c.state<>'disposed')
 FROM team_transfer_record_copies c JOIN team_transfer_jobs j ON j.id=c.job_id
 WHERE j.id=? AND j.body#>'{review,inventory,categories}'->c.section->>'name'
 IN ('recall_feedback_events','recall_outcomes','recall_rerank_outcomes')`, job.ID).Row().Scan(&disposed, &live); err != nil {
								return err
							}
							require.Zero(t, live)
							if target == "release" {
								require.Equal(t, 6, disposed)
							} else {
								require.Zero(t, disposed)
							}
							var credential, ceiling, grant bool
							if err := tx.Raw(`SELECT 'feedback:read'=ANY(c.scopes),'feedback:read'=ANY(m.maximum_grants),
 EXISTS(SELECT FROM membership_grants WHERE membership_id=m.id AND grant_name='feedback:read')
 FROM credentials c JOIN team_memberships m ON m.actor_identity_id=c.actor_identity_id AND m.team_id=c.team_id WHERE c.id=?`, key.ID).Row().Scan(&credential, &ceiling, &grant); err != nil {
								return err
							}
							require.Equal(t, host == a, credential)
							require.Equal(t, host == a, ceiling)
							require.Equal(t, host == a, grant)
							return nil
						}))
					}
					require.ErrorIs(t, storage.RunDown(ctx, host.Admin), storage.ErrInvalidMigrationState)
					require.NoError(t, storage.RunUp(ctx, host.Admin))
					saved, err := host.Store.GetJob(ctx, job.ID)
					require.NoError(t, err)
					require.Equal(t, transfer.Completed, saved.Phase)
					require.Equal(t, ready.PreparedReceipt, saved.PreparedReceipt)
					require.Equal(t, released.Decision, saved.Decision)
					credential, err := accesspg.NewCredentialRepository(host.App, host.RLS, nil).GetActiveByID(ctx, key.ID)
					require.NoError(t, err)
					if host == a {
						require.Nil(t, credential)
					} else {
						require.NotNil(t, credential)
						require.Equal(t, team, credential.TeamID)
					}
				}
				assertTransferPublishedOnce(t, b, job.ID, team, evidence)
				if legacy {
					verifyHistory()
					assertFrozenGrantProjection(t, a, key, grantID)
					verifyHandoffPrivacy(t, a, b, job.ID, team, key.MemorySpaceID, pending, evidence)
				}
			}
		}
	}
	for _, scenario := range []string{"prepared", "release", "acknowledge", "upgrade_prepared", "upgrade_release"} {
		if !t.Run(scenario, func(t *testing.T) {
			if !strings.HasPrefix(scenario, "upgrade_") {
				run(scenario, 0)(t)
				return
			}
			t.Run("legacy", run(scenario, 0))
			t.Run("integrity", run(scenario, storage.V3IntegrityVersion))
			t.Run("before_deletion", run(scenario, storage.V3AuditRetentionVersion))
		}) {
			return
		}
	}
}

func seedTransferTopic(t *testing.T, f *transferDatabaseFixture, team uuid.UUID) string {
	t.Helper()
	ctx := t.Context()
	owner := topics.NewStore(f.App, f.RLS)
	record := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "transfer-orchard", Label: "Transfer orchard"}}
	_, err := owner.PublishAutomatic(ctx, team.String(), topic.Publication{
		OperationKey: uuid.NewString(), Reason: "Search transfer fixture", Changes: []topic.Change{{Record: record}},
	})
	require.NoError(t, err)
	config, err := f.Config(ctx)
	require.NoError(t, err)
	require.NoError(t, f.RLS.WithSystemTx(ctx, f.App, func(tx *gorm.DB) error {
		plan, err := owner.TransferSearchPlanTx(ctx, tx, team.String(), config.ActiveContract)
		if err != nil {
			return err
		}
		require.Len(t, plan, 1)
		require.Equal(t, record.ID, plan[0].SourceID)
		require.False(t, plan[0].Current)
		return owner.PublishTransferSearchTx(ctx, tx, config.ActiveContract, plan[0], []float32{0, 1, 0})
	}))
	return record.ID
}

func assertTransferSearch(t *testing.T, f *transferDatabaseFixture, key *domain.Credential, private, shared, topicID string, rebuilt bool) {
	t.Helper()
	team := key.TeamID.String()
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{
		TeamID: key.TeamID, OwnerID: key.OwnerID, IdentityID: key.ActorIdentityID, MembershipID: key.MembershipID,
		CredentialID: &key.ID, KeyRevision: key.KeyRevision, ReadRevision: key.ReadRevision, AuthMethod: "api_key", Role: key.Role, Grants: key.Scopes, AllowedSpaces: key.MemorySpaces(),
	})
	contract, err := f.Search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	hits, err := f.Search.SearchFullText(ctx, search.FullTextSearchInput{TeamID: team, Query: "orchard", SourceKind: "evidence"})
	require.NoError(t, err)
	var ids []string
	for _, hit := range hits {
		if hit.EmbeddingContractID == contract.EmbeddingContractID {
			require.Equal(t, "current", hit.SearchState)
			ids = append(ids, hit.SourceID)
		}
	}
	require.ElementsMatch(t, []string{private, shared}, ids)
	vector := make([]float32, contract.EmbeddingDimensions)
	vector[f.Provider.axis] = 1
	evidenceVector, err := storage.VectorLiteral(vector)
	require.NoError(t, err)
	topicVector := "[0,1,0]"
	if rebuilt {
		topicVector = evidenceVector
	}
	require.NoError(t, f.RLS.WithTeamReadOnlyRepeatableTx(ctx, f.App, team, func(tx *gorm.DB) error {
		documents, err := f.Knowledge.TransferSearchPlanTx(ctx, tx, team, *contract)
		if err != nil {
			return err
		}
		require.Len(t, documents, 2)
		for _, document := range documents {
			require.True(t, document.Current)
			require.Equal(t, document.SourceID == private, document.Private)
		}
		stale := documents[0]
		stale.SourceVersion++
		require.ErrorIs(t, f.Knowledge.PublishTransferSearchTx(ctx, tx, *contract, stale, vector), knowledge.ErrSearchStaleVersion)
		definitions, err := topics.NewStore(f.App, f.RLS).TransferSearchPlanTx(ctx, tx, team, *contract)
		if err != nil {
			return err
		}
		require.Len(t, definitions, 1)
		require.Equal(t, topicID, definitions[0].SourceID)
		require.True(t, definitions[0].Current)
		var matchedEvidence, matchedTopics int
		if err := tx.Raw(`SELECT count(*) FROM search_documents d JOIN memory_spaces s
			ON s.team_id=d.team_id AND s.id=d.space_id AND s.generation=d.space_generation
			WHERE d.team_id=? AND d.source_kind='evidence' AND d.source_id IN (?::uuid,?::uuid)
			AND d.search_state='current' AND d.embedding_contract_id=?::uuid AND vector_dims(d.embedding)=?
			AND (d.embedding <=> ?::vector)=0`, key.TeamID, private, shared, contract.EmbeddingContractID,
			contract.EmbeddingDimensions, evidenceVector).Row().Scan(&matchedEvidence); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT count(*) FROM topic_embeddings e JOIN topics t
			USING (team_id,shared_space_id,space_generation,topic_id)
			WHERE e.team_id=? AND e.topic_id=?::uuid AND e.shared_space_id=? AND e.space_generation=?
			AND NOT t.retired AND t.definition_version=e.topic_version AND e.embedding_contract_id=?::uuid
			AND vector_dims(e.embedding)=? AND (e.embedding <=> ?::vector)=0`, key.TeamID, topicID,
			key.TeamSharedSpaceID, key.TeamSharedSpaceGeneration, contract.EmbeddingContractID,
			contract.EmbeddingDimensions, topicVector).Row().Scan(&matchedTopics); err != nil {
			return err
		}
		require.Equal(t, 2, matchedEvidence)
		require.Equal(t, 1, matchedTopics)
		return nil
	}))
}

func TestTeamTransferActivatedEvidenceAndTopicVectors(t *testing.T) {
	a := newTransferDatabase(t)
	for _, mode := range []string{"reuse", "rebuild", "endpoint"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			rebuild := mode != "reuse"
			model, dimensions := a.Provider.model, a.Provider.dimensions
			if mode == "rebuild" {
				model, dimensions = "destination-orchard-model", 4
			}
			b := newTransferDatabaseWithSearch(t, model, dimensions)
			if mode == "endpoint" {
				b.Provider.endpoint = "https://replacement-embeddings.transfer.test"
				b.Provider.axis = 2
			}
			if rebuild {
				_, err := b.Settings.UpdateTelemetryPricingSettings(ctx, map[string]string{
					domain.AppConfigTelemetryCostEmbeddingInputUSDPerMillionTokens: "20",
					domain.AppConfigTelemetryCostModelPricesJSON:                   fmt.Sprintf(`[{"component":"embedding","model":%q,"input_usd_per_million_tokens":3.5}]`, model),
				}, "control", "127.0.0.1", uuid.NewString())
				require.NoError(t, err)
			}
			before, err := b.Search.GetActiveSearchContract(ctx)
			require.NoError(t, err)
			_, local := b.team(t, "unrelated-destination")
			localID := b.remember(t, local, domain.MemorySpacePrivate, "Existing orchard stays on B.")
			team, key := a.team(t, "vector-"+mode)
			private := a.remember(t, key, domain.MemorySpacePrivate, "Private orchard evidence.")
			shared := a.remember(t, key, domain.MemorySpaceTeamShared, "Shared orchard evidence.")
			topicID := seedTransferTopic(t, a, team)
			assertTransferSearch(t, a, key, private, shared, topicID, false)
			job := confirmTransfer(t, a, b, team)
			staged := stageTransferManually(t, a, b, job)
			require.Zero(t, b.Provider.calls.Load())
			if rebuild {
				require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
				require.NotNil(t, staged.RebuildReview)
				estimate := job.Review.DestinationSearch
				require.Positive(t, job.Review.Inventory.Search.InputTokens)
				require.Equal(t, job.Review.Inventory.Search.InputTokens, estimate.InputTokens)
				require.NotNil(t, estimate.EstimatedCost)
				require.InDelta(t, float64(estimate.InputTokens)*3.5/1e6, *estimate.EstimatedCost, 1e-12)
				require.Equal(t, "USD", estimate.CostCurrency)
				require.Equal(t, "cl100k_base", estimate.TokenEstimateMethod)
				require.EqualValues(t, 1, staged.RebuildReview.PrivateDocuments)
				require.EqualValues(t, 1, staged.RebuildReview.SharedDocuments)
				require.EqualValues(t, 1, staged.RebuildReview.TopicDocuments)
				require.Positive(t, staged.RebuildReview.InputTokens)
				require.NotNil(t, staged.RebuildReview.EstimatedCost)
				require.InDelta(t, float64(staged.RebuildReview.InputTokens)*3.5/1e6, *staged.RebuildReview.EstimatedCost, 1e-12)
				require.Equal(t, "USD", staged.RebuildReview.CostCurrency)
				require.Equal(t, "cl100k_base", staged.RebuildReview.TokenEstimateMethod)
				_, err = b.Service.Rebuild(ctx, b.Actor, job.ID, staged.RebuildReview.Version)
				require.NoError(t, err)
			} else {
				require.Equal(t, transfer.Preparing, staged.Phase)
				require.Nil(t, staged.RebuildReview)
			}
			startTransferWorker(t, b.Service)
			waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			_, err = a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			require.True(t, waitTransferPhase(t, b, job.ID, transfer.Completed).Activated)
			waitTransferPhase(t, a, job.ID, transfer.Completed)
			require.Equal(t, rebuild, b.Provider.calls.Load() > 0)
			after, err := b.Search.GetActiveSearchContract(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			imported, err := accesspg.NewCredentialRepository(b.App, b.RLS, nil).GetByIDForTeam(ctx, team, key.ID)
			require.NoError(t, err)
			require.NotNil(t, imported)
			assertTransferSearch(t, b, imported, private, shared, topicID, rebuild)
			require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
				var preserved int
				if err := tx.Raw(`SELECT count(*) FROM search_documents WHERE team_id=? AND source_id=?::uuid
					AND embedding_contract_id=?::uuid AND search_state='current'`, local.TeamID, localID, before.EmbeddingContractID).Row().Scan(&preserved); err != nil {
					return err
				}
				require.Equal(t, 1, preserved)
				return nil
			}))
		})
	}
}

type expiredPreparedPeer struct {
	base           *lostHandoffReply
	sourceIdentity *transfer.PrivateIdentity
	dropFirst      atomic.Bool
	statuses       atomic.Int64
	parts          atomic.Int64
}

func (p *expiredPreparedPeer) Exchange(ctx context.Context, address string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	request, err := transfer.Open(p.sourceIdentity, p.base.destination.Public, wire.Envelope, time.Now().UTC())
	if err != nil {
		return nil, 0, err
	}
	if request.Purpose == "part" {
		p.parts.Add(1)
	}
	reply, delay, err := p.base.Exchange(ctx, address, wire)
	if err != nil {
		return reply, delay, err
	}
	if request.Purpose == "status" {
		p.statuses.Add(1)
		if p.dropFirst.Swap(false) {
			return nil, 0, &transfer.PeerFailure{Reason: "connection_failed", Transient: true}
		}
	}
	return reply, delay, nil
}

func TestTeamTransferPreparedDecisionRecoveryAfterExpiry(t *testing.T) {
	for _, decision := range []string{"release", "abort"} {
		t.Run(decision, func(t *testing.T) {
			ctx := t.Context()
			a, b := newTransferDatabase(t), newTransferDatabase(t)
			team, key := a.team(t, "expired-prepared-"+decision)
			evidence := a.remember(t, key, domain.MemorySpacePrivate, "Prepared source data survives authorization expiry")
			job := confirmTransfer(t, a, b, team)
			stageTransferManually(t, a, b, job)
			stop := startTransferWorker(t, b.Service)
			prepared := waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
			waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			stop()
			require.NotEmpty(t, prepared.PreparedReceipt)
			_, err := b.Service.Cancel(ctx, b.Actor, job.ID)
			require.ErrorIs(t, err, transfer.ErrConflict)
			preserved, err := b.Store.GetJob(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, transfer.AwaitingHandoff, preserved.Phase)
			require.Equal(t, prepared.PreparedReceipt, preserved.PreparedReceipt)
			require.Empty(t, preserved.Decision)
			for _, host := range []*transferDatabaseFixture{a, b} {
				require.NoError(t, host.RLS.WithSystemTx(ctx, host.App, func(tx *gorm.DB) error {
					return tx.Exec("UPDATE team_transfer_jobs SET expires_at=clock_timestamp()-interval '1 microsecond',next_attempt_at=NULL WHERE id=?", job.ID).Error
				}))
			}
			require.NoError(t, b.Service.RevokePairing(ctx, b.Actor, job.PairingID))
			destinationIdentity, err := b.Store.Identity(ctx)
			require.NoError(t, err)
			sourceIdentity, err := a.Store.Identity(ctx)
			require.NoError(t, err)
			base := &lostHandoffReply{source: a.Service, destination: destinationIdentity, retried: make(chan struct{}), resume: make(chan struct{})}
			if decision == "release" {
				base.target = "release"
			}
			peer := &expiredPreparedPeer{base: base, sourceIdentity: sourceIdentity}
			peer.dropFirst.Store(true)
			b.Service = transfer.NewService(b.Store, peer, b.Authority, nil, nil)
			stop = startTransferWorker(t, b.Service)
			require.Eventually(t, func() bool { return peer.statuses.Load() >= 2 }, 45*time.Second, 20*time.Millisecond)
			stop()
			waiting, err := b.Store.GetJob(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, transfer.AwaitingHandoff, waiting.Phase)
			require.Empty(t, waiting.Decision)
			require.True(t, waiting.PreparedReceipt == prepared.PreparedReceipt)
			require.Equal(t, prepared.VerifiedParts, waiting.VerifiedParts)
			require.False(t, waiting.ExpiresAt.After(time.Now()))
			for waiting.Attempts < transfer.MaxRetries {
				require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
					return tx.Exec("UPDATE team_transfer_jobs SET next_attempt_at=NULL WHERE id=?", job.ID).Error
				}))
				claim, err := b.Store.Claim(ctx, "expired-receipt-retry-budget", time.Minute)
				require.NoError(t, err)
				require.NotNil(t, claim)
				require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "connection_failed", true))
				waiting, err = b.Store.GetJob(ctx, job.ID)
				require.NoError(t, err)
			}
			require.Equal(t, transfer.Interrupted, waiting.Phase)
			require.Equal(t, transfer.AwaitingHandoff, waiting.ResumePhase)
			currentAuthority := accessservice.NewControlIdentityService(accesspg.NewControlIdentityRepository(b.App, b.RLS), accesspg.NewSSORepository(b.App, b.RLS), accessservice.ControlIdentityConfig{ControlToken: "fresh-receipt-recovery-control"})
			require.Error(t, currentAuthority.CheckControlAuthority(ctx, b.Actor))
			session, err := currentAuthority.CreateTokenSession(ctx, "fresh-receipt-recovery-control")
			require.NoError(t, err)
			currentActor, err := currentAuthority.ControlTransferActor(ctx, session.SessionToken, session.CSRFToken)
			require.NoError(t, err)
			b.Service = transfer.NewService(b.Store, peer, currentAuthority, nil, nil)
			resumed, err := b.Service.Resume(ctx, *currentActor, job.ID)
			require.NoError(t, err)
			require.Equal(t, transfer.AwaitingHandoff, resumed.Phase)
			require.False(t, resumed.ExpiresAt.After(time.Now()))
			require.True(t, transfer.SameActor(b.Actor, resumed.Actor))
			startTransferWorker(t, b.Service)
			if decision == "release" {
				_, err = a.Service.Renew(ctx, a.Actor, job.ID)
				require.NoError(t, err)
				released, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
				require.NoError(t, err)
				select {
				case <-base.retried:
				case <-time.After(45 * time.Second):
					t.Fatal("expired prepared job did not retry release receipt recovery")
				}
				stillPrepared, err := b.Store.GetJob(ctx, job.ID)
				require.NoError(t, err)
				require.Equal(t, transfer.AwaitingHandoff, stillPrepared.Phase)
				require.Empty(t, stillPrepared.Decision)
				require.True(t, base.decision == released.Decision)
				require.NoError(t, a.Service.RevokePairing(ctx, a.Actor, job.PairingID))
				close(base.resume)
				completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
				require.True(t, completed.Activated && completed.Decision == released.Decision && completed.PreparedReceipt == prepared.PreparedReceipt)
				waitTransferPhase(t, a, job.ID, transfer.Completed)
				assertTransferPublishedOnce(t, b, job.ID, team, evidence)
			} else {
				aborted, err := a.Service.Cancel(ctx, a.Actor, job.ID)
				require.NoError(t, err)
				require.NoError(t, a.Service.RevokePairing(ctx, a.Actor, job.PairingID))
				cancelled := waitTransferPhase(t, b, job.ID, transfer.Aborted)
				require.False(t, cancelled.Activated)
				require.True(t, cancelled.Decision == aborted.Decision)
				require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
					var teams int64
					if err := tx.Raw("SELECT count(*) FROM teams WHERE id=?", team).Row().Scan(&teams); err != nil {
						return err
					}
					require.Zero(t, teams)
					return nil
				}))
			}
			require.Zero(t, peer.parts.Load())
			require.Zero(t, b.Provider.calls.Load())
		})
	}
}
