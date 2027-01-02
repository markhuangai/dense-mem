//go:build integration

package migrationapp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	pgdriver "gorm.io/driver/postgres"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"

	maintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const v2CheckpointVersion int64 = 20261223120001

func v3Startup(t *testing.T, db *gorm.DB, origin string) *strings.Replacer {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, storage.ValidateSinglePrimaryTopology(ctx, db))
	logs := newProgressLog(t)
	require.NoError(t, RunUp(ctx, db, time.Minute, logs.logger))
	require.True(t, progressHas(t, logs, "postgres migrations completed", ""))
	pool, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, storage.ValidateStartupMigrationState(ctx, pool, storage.MigrationsDir()))
	require.NoError(t, storage.CheckPGVectorExtension(ctx, db))
	authority, err := operations.ClassifyAuthority(ctx, operationspg.NewAuthorityRepository(db, storage.NewRLS()))
	require.NoError(t, err)
	require.NoError(t, operations.CheckActiveAuthority(authority))
	require.Equal(t, origin, authority.Marker.MarkerKind)
	m, err := storage.NewMigrator(db)
	require.NoError(t, err)
	pending, err := m.HasPending(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, m.Status(ctx))
	var latest int64
	require.NoError(t, db.Raw("SELECT max(version_id) FROM goose_db_version").Row().Scan(&latest))
	if latest == storage.V3SpaceProofVersion {
		require.ErrorIs(t, m.RunDown(ctx), storage.ErrInvalidMigrationState)
	}
	return checkPartitions(t, db)
}

func v3History(t *testing.T, db *gorm.DB, through int64) string {
	t.Helper()
	var history string
	require.NoError(t, db.Raw(`SELECT jsonb_agg(to_jsonb(g) ORDER BY g.id)::text FROM goose_db_version g WHERE version_id<=?`, through).Row().Scan(&history))
	return history
}

func v3Checkpoint(t *testing.T, db *gorm.DB, spans bool) schemaData {
	t.Helper()
	fixture := seedV2Schema(t, db, spans)
	checkStartup(t, db)
	return fixture
}

func seedV2Schema(t *testing.T, db *gorm.DB, spans bool) schemaData {
	t.Helper()
	require.NoError(t, storage.RunV2Fixture(t.Context(), db, "before-evidence"))
	seedProgressMigration(t, db)
	require.NoError(t, storage.RunV2Fixture(t.Context(), db, "evidence"))
	seedFeatureStorageProgress(t, db)
	fixture := seedSchemaData(t, db)
	if spans {
		require.NoError(t, storage.RunV2Fixture(t.Context(), db, "v2.8.1"))
		seedOriginalSpans(t, db)
	}
	return fixture
}

// Interrupt the composed installer on the second team, after the first
// transaction committed. The next starter must trust only the durable proof.
// Delay the receipt inside the real purge transaction, then lose the
// acknowledgement only after PostgreSQL has committed that receipt.
type sweepConnector struct {
	driver.Connector
	delay int
}
type sweepConn struct {
	*stdlib.Conn
	delay   int
	receipt bool
}
type sweepTx struct {
	driver.Tx
	conn *sweepConn
}

func (c sweepConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &sweepConn{Conn: conn.(*stdlib.Conn), delay: c.delay}, nil
}
func (c *sweepConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.receipt = false
	return sweepTx{tx, c}, nil
}
func (c *sweepConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(q, "UPDATE private_cleanup_inventory SET completed_at=") {
		c.receipt = true
		if _, err := c.Conn.ExecContext(ctx, fmt.Sprintf("SELECT pg_sleep(%d)", c.delay), nil); err != nil {
			return nil, err
		}
	}
	return c.Conn.ExecContext(ctx, q, args)
}

var errReceiptLost = errors.New("cleanup commit response lost")

func (tx sweepTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.conn.receipt {
		return errReceiptLost
	}
	return nil
}

func delayedSweep(t *testing.T, db *gorm.DB, delay int) *gorm.DB {
	t.Helper()
	pool, err := db.DB()
	require.NoError(t, err)
	conn, err := pool.Conn(t.Context())
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(c any) error { cfg = c.(*stdlib.Conn).Conn().Config(); return nil }))
	require.NoError(t, conn.Close())
	delayed := sql.OpenDB(sweepConnector{stdlib.GetConnector(*cfg), delay})
	t.Cleanup(func() { require.NoError(t, delayed.Close()) })
	wrapped, err := gorm.Open(pgdriver.New(pgdriver.Config{Conn: delayed}))
	require.NoError(t, err)
	return wrapped
}

type interruptCleanup struct {
	cancel context.CancelFunc
	teams  int
}

func (l *interruptCleanup) Error(string, ...any) {}
func (l *interruptCleanup) Info(message string, fields ...any) {
	if message != "postgres_v3_migration" {
		return
	}
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "stage" && fields[i+1] == "purge_deleted_team" {
			l.teams++
			if l.teams == 2 {
				l.cancel()
			}
		}
	}
}

func TestV3Installer(t *testing.T) {
	s := newSchemaCluster(t)
	t.Run("prior denial needs fresh independent group evidence", func(t *testing.T) {
		ctx := t.Context()
		db := s.open(t, "prior_denial", "")
		storage.StopAtDeletionForTest(t, db)
		rls := storage.NewRLS()
		repo := accesspg.NewSSORepository(db, rls)
		provider := &domain.SSOProvider{Name: "prior", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://prior.example.test", ClientID: "portal", Enabled: true, GroupsScopes: []string{}}
		require.NoError(t, repo.CreateProvider(ctx, provider))
		employee := domain.SSOIdentity{ProviderID: provider.ID, Subject: "prior-subject", Active: true}
		require.NoError(t, repo.UpsertIdentity(ctx, &employee))
		seed := func(group string) uuid.UUID {
			team := &domain.Team{ID: uuid.New(), Name: group}
			require.NoError(t, accesspg.NewTeamRepository(db, rls).Create(ctx, team))
			member := uuid.New()
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				if err := tx.Exec("SELECT set_config('app.current_team_id',?,true)", team.ID.String()).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO sso_group_mappings(provider_id,team_id,group_id,scopes)
 VALUES(?,?,?,ARRAY['read'])`, provider.ID, team.ID, group).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants,sso_provider_id,sso_group_id,sso_entitlement_status)
 VALUES(?,?,?,'active',ARRAY['read'],?,?,'active')`, member, team.ID, employee.ID, provider.ID, group).Error; err != nil {
					return err
				}
				if err := tx.Exec("INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,reason) VALUES(?,?,?,'membership')", team.ID, member, employee.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec("INSERT INTO membership_grants(membership_id,grant_name,source) VALUES(?,'read','legacy_scope')", member).Error; err != nil {
					return err
				}
				result := tx.Exec(`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,request_hash,source_summary,status,metadata,space_id)
 SELECT team_id,gen_random_uuid(),?,gen_random_uuid()::text,?,'queued','{}',id FROM memory_spaces WHERE owner_membership_id=? AND kind='private'`, member, group, member)
				if result.Error != nil {
					return result.Error
				}
				require.EqualValues(t, 1, result.RowsAffected)
				return nil
			}))
			return member
		}
		finance := seed("Finance")
		engineering := seed("Engineering")
		// The historical display string is not a group ID. An unrelated
		// retired mapping must not obscure the exact active cache grant.
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			// The employee wrote the note before the historical denial.
			if err := tx.Exec("UPDATE team_memberships SET status='revoked',sso_entitlement_status='denied' WHERE id=?", finance).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE team_memberships SET sso_group_id='Engineering,Additional' WHERE id=?", engineering).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO sso_group_mappings(provider_id,team_id,group_id,scopes,enabled,retired_at)
 SELECT sso_provider_id,team_id,g,ARRAY['read'],g='Additional',CASE WHEN g='Past' THEN now() END
 FROM team_memberships CROSS JOIN unnest(ARRAY['Additional','Past']) g WHERE id=?`, engineering).Error; err != nil {
				return err
			}
			return tx.Exec(`INSERT INTO sso_entitlement_cache(provider_id,subject,groups,status,checked_at,expires_at,authority_revision)
 SELECT id,?,ARRAY['Engineering','Additional'],'active',now(),now()+interval '1 hour',authority_revision FROM sso_providers WHERE id=?`, employee.Subject, provider.ID).Error
		}))
		verify := func(financePresent bool) {
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				var kept, other bool
				err := tx.Raw(`SELECT EXISTS(SELECT FROM knowledge_ingests WHERE owner_profile_id=? AND source_summary='Finance'),
 EXISTS(SELECT FROM knowledge_ingests k JOIN team_memberships m ON m.id=k.owner_profile_id WHERE m.id=? AND m.ended_at IS NULL AND m.departure_evidence IS NULL AND k.source_summary='Engineering')`, finance, engineering).Row().Scan(&kept, &other)
				require.NoError(t, err)
				require.Equal(t, financePresent, kept)
				require.True(t, other)
				return nil
			}))
		}
		v3Startup(t, db, domain.V3Fresh)
		verify(true)
		current, err := repo.GetProvider(ctx, provider.ID)
		require.NoError(t, err)
		check, err := repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: current.ID, Subject: employee.Subject, AuthorityRevision: current.AuthorityRevision})
		require.NoError(t, err)
		check.CompleteGroups = true
		require.NoError(t, repo.SetEntitlementCache(ctx, domain.SSOEntitlementCache{ProviderID: current.ID, Subject: employee.Subject, Groups: []string{"Engineering"}, Status: "active", Check: check, CheckedAt: check.StartedAt, ExpiresAt: check.StartedAt.Add(time.Hour)}))
		v3Startup(t, db, domain.V3Fresh)
		worker := privacy.NewStore(db, rls)
		require.NoError(t, worker.Prepare(ctx))
		op, err := worker.ClaimNext(ctx, "restart", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, op)
		require.Equal(t, domain.PrivateMemoryRetireMembership, op.Action)
		_, err = worker.ExecuteClaim(ctx, op.ID, op.WorkerID, op.Fence, nil)
		require.NoError(t, err)
		v3Startup(t, db, domain.V3Fresh)
		verify(false)
		next, err := worker.ClaimNext(ctx, "restart", time.Minute)
		require.NoError(t, err)
		require.Nil(t, next)
	})
	t.Run("control deletion preserves original proof across cleanup", func(t *testing.T) {
		ctx := t.Context()
		db := s.open(t, "control_survivor", "")
		storage.StopAtDeletionForTest(t, db)
		rls := storage.NewRLS()
		team := &domain.Team{ID: uuid.New(), Name: "former team"}
		require.NoError(t, accesspg.NewTeamRepository(db, rls).Create(ctx, team))
		provider, identity, member, deletion := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		formerIdentity, unprovisioned := uuid.New(), uuid.New()
		var human uuid.UUID
		// Reproduce the prior deletion writer on its own schema. The shared
		// space is retired and the denied employee still has private content.
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{"SELECT set_config('app.current_team_id',?,true),set_config('app.team_deletion_id',?,true)", []any{team.ID.String(), deletion.String()}},
				{"INSERT INTO sso_providers(id,name,kind,issuer_url,client_id) VALUES(?,'old','generic_oidc','https://old.example.test','old')", []any{provider}},
				{"INSERT INTO actor_identities(id,kind,provider,subject,display_name) VALUES(?,'human',?,'employee','Employee')", []any{identity, provider.String()}},
				{"INSERT INTO sso_identities(id,provider_id,subject,display_name) VALUES(?,?,'employee','Employee')", []any{identity, provider}},
				{`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants,sso_provider_id,sso_group_id,sso_entitlement_status)
 VALUES(?,?,?,'active',ARRAY['read'],?,'former','active')`, []any{member, team.ID, identity, provider}},
				{"INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,reason) VALUES(?,?,?,'employee')", []any{team.ID, member, identity}},
				// An already revoked membership was ineligible for the original private-space backfill.
				{"INSERT INTO actor_identities(id,kind,provider,subject,display_name) VALUES(?,'human',?,'former','Former')", []any{formerIdentity, provider.String()}},
				{"INSERT INTO sso_identities(id,provider_id,subject,display_name) VALUES(?,?,'former','Former')", []any{formerIdentity, provider}},
				{`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants,sso_provider_id,sso_group_id,sso_entitlement_status)
 VALUES(?,?,?,'revoked','{}',?,'former','denied')`, []any{unprovisioned, team.ID, formerIdentity, provider}},
			} {
				if err := tx.Exec(q.sql, q.args...).Error; err != nil {
					return err
				}
			}
			var neverProvisioned bool
			require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT FROM team_memberships m
 WHERE m.team_id=? AND m.id=? AND NOT EXISTS(SELECT FROM memory_spaces WHERE owner_membership_id=m.id))`, team.ID, unprovisioned).Row().Scan(&neverProvisioned))
			require.True(t, neverProvisioned)
			if err := tx.Raw("SELECT dense_mem_ensure_private_space(?,?)", team.ID, member).Row().Scan(&human); err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,request_hash,source_summary,status,metadata,space_id)
 VALUES(?,gen_random_uuid(),?,'historical','employee note','queued','{}',?)`, team.ID, member, human).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE team_memberships SET status='revoked',maximum_grants='{}',sso_entitlement_status='denied' WHERE id=?", member).Error; err != nil {
				return err
			}
			if err := tx.Exec("SET LOCAL app.tx_mode='team'").Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE teams SET status='deleted',deleted_at=now() WHERE id=?", team.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO team_deletions(team_id,deletion_id) VALUES(?,?)", team.ID, deletion).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO retired_memory_spaces SELECT team_id,id,owner_membership_id,generation,migration_archive FROM memory_spaces WHERE team_id=? AND kind='team_shared'`, team.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM memory_spaces WHERE team_id=? AND kind='team_shared'", team.ID).Error; err != nil {
				return err
			}
			id := team.ID.String()
			return storage.InsertAuditEntryTx(ctx, tx, audit.Entry{ID: deletion.String(), EntityID: id, ProfileID: &id, Timestamp: time.Now().UTC(), ActorRole: "control", Operation: "DELETE", EntityType: "team", Metadata: []byte("{}"), CorrelationID: uuid.NewString()})
		}))
		for range 2 {
			v3Startup(t, db, domain.V3Fresh)
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				var valid bool
				err := tx.Raw(`SELECT EXISTS(SELECT FROM team_deletions d JOIN private_cleanup_inventory i USING(team_id,deletion_id,origin)
 JOIN audit_log a ON d.deletion_id=a.id AND a.team_id=d.team_id
 WHERE d.team_id=$1 AND d.deletion_id=$2 AND d.origin='control' AND d.deleting_xid<>i.completed_xid
 AND length(d.retired_spaces_sha256)=64)
 AND NOT EXISTS(SELECT FROM teams WHERE id=$1)
 AND NOT EXISTS(SELECT FROM knowledge_ingests WHERE team_id=$1)
 AND EXISTS(SELECT FROM retired_memory_spaces WHERE team_id=$1 AND space_id=$3)
 AND EXISTS(SELECT FROM retired_team_memberships WHERE team_id=$1 AND id=$4 AND human)
 AND NOT EXISTS(SELECT FROM retired_memory_spaces WHERE team_id=$1 AND owner_membership_id=$4)`, team.ID, deletion, human, unprovisioned).Row().Scan(&valid)
				require.NoError(t, err)
				require.True(t, valid)
				return nil
			}))
		}
	})
	t.Run("offline cleanup resumes after preparation", func(t *testing.T) {
		ctx := t.Context()
		db := s.open(t, "prior_deletion", "")
		storage.StopBeforeDeletionForTest(t, db)
		rls := storage.NewRLS()
		team := &domain.Team{ID: uuid.New(), Name: "former department"}
		require.NoError(t, accesspg.NewTeamRepository(db, rls).Create(ctx, team))
		key := &domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: "old job", KeyHash: "fixture-only", KeyPrefix: uuid.NewString()[:20], Scopes: []string{"read"}}
		require.NoError(t, testfixture.CreateLegacyCredential(ctx, db, rls, key))
		require.NoError(t, rls.WithTeamTx(ctx, db, team.ID.String(), func(tx *gorm.DB) error {
			return tx.Exec("UPDATE teams SET status='deleted',deleted_at=now() WHERE id=?", team.ID).Error
		}))
		other := &domain.Team{ID: uuid.New(), Name: "another former department"}
		require.NoError(t, accesspg.NewTeamRepository(db, rls).Create(ctx, other))
		require.NoError(t, rls.WithTeamTx(ctx, db, other.ID.String(), func(tx *gorm.DB) error {
			return tx.Exec("UPDATE teams SET status='deleted',deleted_at=now() WHERE id=?", other.ID).Error
		}))
		// Neither a retained copy hold nor a released source permits purging.
		job := uuid.New()
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec(`WITH pairing AS (
 INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(gen_random_uuid(),'source','{}',now()) RETURNING id
 ), job AS (
 INSERT INTO team_transfer_jobs(id,team_id,pairing_id,direction,phase,expires_at,body)
 SELECT ?,?,id,'source','completed',now(),'{}' FROM pairing RETURNING id,team_id)
 INSERT INTO team_transfer_copies(job_id,team_id,space_id,owner_membership_id,generation,peer_id,state,local_hold)
 SELECT j.id,j.team_id,s.id,s.owner_membership_id,s.generation,gen_random_uuid(),'held',true FROM job j JOIN memory_spaces s ON s.team_id=j.team_id WHERE s.kind='private'`, job, team.ID).Error
		}))
		for _, state := range []string{"held", "released"} {
			require.ErrorContains(t, RunUp(ctx, db, time.Minute, newProgressLog(t).logger), "private_cleanup_inventory")
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				var intact bool
				require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT FROM credentials WHERE id=?) AND to_regclass('private_cleanup_inventory') IS NULL`, key.ID).Row().Scan(&intact))
				require.True(t, intact)
				if state == "held" {
					if err := tx.Exec("UPDATE team_transfer_copies SET state='disposed',local_hold=false WHERE job_id=?", job).Error; err != nil {
						return err
					}
					return tx.Exec("INSERT INTO team_transfer_fences(team_id,job_id,direction,state) VALUES(?,?,'source','released')", team.ID, job).Error
				}
				return tx.Exec("DELETE FROM team_transfer_fences WHERE job_id=?", job).Error
			}))
		}
		// The storage-only installer cannot finish a purge. Its preparation
		// transaction must survive for the normal composed installer to resume.
		require.ErrorContains(t, storage.RunUp(ctx, db), "composed offline installer")
		var original uuid.UUID
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw("SELECT deletion_id FROM private_cleanup_inventory WHERE team_id=? AND completed_at IS NULL AND origin='legacy_upgrade'", team.ID).Row().Scan(&original)
		}))
		receipt := false
		short := stageHook{newProgressLog(t).logger, func(stage string) {
			if stage == "record_cleanup_receipt" {
				receipt = true
			}
		}}
		require.Error(t, RunUp(ctx, delayedSweep(t, db, 10), 5*time.Second, short))
		require.True(t, receipt)
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			var pending int
			require.NoError(t, tx.Raw("SELECT count(*) FROM private_cleanup_inventory i JOIN teams t ON t.id=i.team_id WHERE completed_at IS NULL").Row().Scan(&pending))
			require.Equal(t, 2, pending)
			return nil
		}))
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		interrupt := &interruptCleanup{cancel: cancel}
		require.Error(t, RunUp(stopped, db, 2*time.Minute, interrupt))
		require.Equal(t, 2, interrupt.teams)
		var first uuid.UUID
		var xid string
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT deletion_id,completed_xid::text FROM private_cleanup_inventory WHERE completed_at IS NOT NULL
 AND (SELECT count(*) FROM private_cleanup_inventory WHERE completed_at IS NULL)=1`).Row().Scan(&first, &xid)
		}))
		require.ErrorIs(t, RunUp(ctx, delayedSweep(t, db, 61), 2*time.Minute, newProgressLog(t).logger), errReceiptLost)
		var committed string
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw("SELECT completed_xid::text FROM private_cleanup_inventory WHERE deletion_id<>? AND completed_at IS NOT NULL", first).Row().Scan(&committed)
		}))
		// Two concurrent starters see the same completion boundary.
		done := make(chan error, 2)
		for range 2 {
			logger := newProgressLog(t).logger
			go func() { done <- RunUp(ctx, db, 2*time.Minute, logger) }()
		}
		left, right := <-done, <-done
		require.NoError(t, left)
		require.NoError(t, right)
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			var stable bool
			err := tx.Raw(`SELECT count(*)=2 AND bool_and(completed_at IS NOT NULL) AND bool_or(deletion_id=? AND completed_xid::text=?) AND bool_or(deletion_id<>? AND completed_xid::text=?) FROM private_cleanup_inventory`, first, xid, first, committed).Row().Scan(&stable)
			require.NoError(t, err)
			require.True(t, stable)
			return nil
		}))
		for range 2 {
			v3Startup(t, db, domain.V3Fresh)
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				var complete bool
				require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT FROM team_deletions d JOIN private_cleanup_inventory i USING(team_id,deletion_id,origin)
 WHERE d.team_id=$1 AND d.deletion_id=$2 AND d.origin='legacy_upgrade' AND d.deleting_xid=i.completed_xid AND i.completed_at IS NOT NULL)
 AND NOT EXISTS(SELECT FROM teams WHERE id=$1) AND NOT EXISTS(SELECT FROM memory_spaces WHERE team_id=$1)
 AND NOT EXISTS(SELECT FROM credentials WHERE team_id=$1) AND NOT EXISTS(SELECT FROM audit_log WHERE id=$2)`, team.ID, original).Row().Scan(&complete))
				require.True(t, complete)
				return nil
			}))
		}
	})
	ref := s.open(t, "reference", "")
	reference := checkStartup(t, ref)
	// Apply the intended DDL independently of Goose to the v2 reference.
	// Compare every object in both dumps without filtering any triggers.
	const scope = `CREATE OR REPLACE TRIGGER semantic_assessments_inherited_scope
        BEFORE INSERT ON public.semantic_assessments FOR EACH ROW `
	const inherit = `EXECUTE FUNCTION public.dense_mem_inherited_private_scope()`
	const staging = `WHEN (public.dense_mem_transfer_staging_team(NEW.team_id) IS NOT TRUE) `
	s.setup(t, "reference", scope+staging+inherit)
	s.refuse(t, "reference", ref, "semantic_assessments")
	ddl, err := os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", "20261228010000_v3_integrity.sql"))
	require.NoError(t, err)
	up, _, found := strings.Cut(string(ddl), "-- +goose Down")
	require.True(t, found)
	require.NoError(t, ref.Exec(up).Error)
	require.NoError(t, ref.Exec(`DROP INDEX idx_sso_providers_active_oauth_issuer_unique;
 ALTER TABLE sso_providers DROP CONSTRAINT sso_providers_protected_resource_object, DROP COLUMN protected_resource_config;
 ALTER TABLE team_transfer_identity_mappings DROP COLUMN incoming_membership`).Error)
	ddl, err = os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", "20261229032116_retire_recall_feedback.sql"))
	require.NoError(t, err)
	up, _, found = strings.Cut(string(ddl), "-- +goose Down")
	require.True(t, found)
	require.NoError(t, ref.Exec("SET LOCAL app.tx_mode='system';"+up).Error)
	auditDDL, err := os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", "20261229180059_audit_log_retention.sql"))
	require.NoError(t, err)
	auditUp, _, found := strings.Cut(string(auditDDL), "-- +goose Down")
	require.True(t, found)
	require.NoError(t, ref.Exec(auditUp).Error)
	ddl, err = os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", "20261230121500_local_team_deletion.sql"))
	require.NoError(t, err)
	up, _, found = strings.Cut(string(ddl), "-- +goose Down")
	require.True(t, found)
	require.NoError(t, ref.Exec(up).Error)
	for _, file := range []string{"20261231135819_retire_team_transfer.sql", "20270102155427_separate_evidence_groups.sql", "20270102191700_prepare_personal_credentials.sql", "20270102191701_complete_private_cleanup.sql", "20270102191702_verify_deleted_spaces.sql"} {
		ddl, err = os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", file))
		require.NoError(t, err)
		up, _, found = strings.Cut(string(ddl), "-- +goose Down")
		require.True(t, found)
		require.NoError(t, ref.Exec(up).Error)
	}
	want := s.captureSchema(t, "reference", ref, reference)
	for _, name := range []string{"fresh", "checkpoint", "rc"} {
		t.Run(name, func(t *testing.T) {
			db := s.open(t, name, "")
			origin := domain.V3Fresh
			spans := name == "rc"
			var before map[string]string
			var fixture schemaData
			var history string
			checkReceipts := func(installed bool) {
				t.Helper()
				if name == "checkpoint" {
					markers := "historical_topic_marker_dispositions"
					if installed {
						markers = "historical_migration_markers"
					}
					for _, table := range []string{"private_memory_legal_holds", "private_memory_erasure_idempotency_keys", markers} {
						backup, _ := s.dump(t, name, "--exclude-table-data=public."+table)
						missing := fmt.Sprintf("missing_%s_%t", table, installed)
						s.refuseLineage(t, missing, s.open(t, missing, backup), installed, "v2.9.9")
					}
				}
				// Preserve the original receipts so each corruption is isolated.
				s.setup(t, name, `COPY v2_compatibility_markers TO '/tmp/markers';
                    COPY data_migration_checkpoints TO '/tmp/checkpoints'`)
				for _, change := range []string{
					`UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{retained_counts,evidence_fragments}','0') WHERE marker_kind='evidence_only'`,
					`UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{placement_item_hash}',to_jsonb(repeat('a',64)))
                        WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`,
					`UPDATE v2_compatibility_markers SET metadata=metadata||jsonb_build_object('quarantine_payload_count',1,'quarantine_payload_hash',repeat('a',64))
                        WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`,
					`UPDATE data_migration_checkpoints SET cursor=jsonb_build_array(gen_random_uuid()) WHERE migration_version=20261113010001 AND work_unit='teams' AND phase='verify'`,
					// Matching phases can still contradict the writer's terminal page.
					`UPDATE data_migration_checkpoints SET cursor=cursor||'[8388608]'::jsonb WHERE migration_version=20261113010001 AND work_unit='teams'`,
					`UPDATE data_migration_checkpoints SET cursor='[false]' WHERE migration_version=20261124010001 AND work_unit='recall_capture'`,
					`UPDATE data_migration_checkpoints SET cursor='[0,0,0,0]' WHERE migration_version=20261125010001`,
					`UPDATE data_migration_checkpoints SET batch_count=row_count+2 WHERE migration_version=20261113010001 AND work_unit='ontology_record_revisions'`,
					`UPDATE data_migration_checkpoints SET batch_count=0 WHERE migration_version=20261113010001 AND work_unit='teams'`,
					`UPDATE data_migration_checkpoints SET batch_count=0 WHERE migration_version=20261124010001 AND work_unit='recall_capture'`,
					`UPDATE data_migration_checkpoints SET cursor='[]' WHERE migration_version=20261124010001 AND work_unit='recall_capture'`,
					`UPDATE data_migration_checkpoints SET row_count=0 WHERE migration_version=20261125010001`,
				} {
					s.setup(t, name, change)
					if installed {
						assertHistoricalOnly(t, db)
					} else {
						s.refuseLineage(t, name, db, false, "v2.9.9")
					}
					s.setup(t, name, `DELETE FROM v2_compatibility_markers; COPY v2_compatibility_markers FROM '/tmp/markers';
                        DELETE FROM data_migration_checkpoints; COPY data_migration_checkpoints FROM '/tmp/checkpoints'`)
				}
			}
			if name != "fresh" {
				origin = domain.V3Upgrade
				fixture = v3Checkpoint(t, db, spans)
				assertDefaultsAndReceipts(t, db, "https://example.org/dense", 174)
				before = preservedData(t, db, spans)
				history = v3History(t, db, 20261223120001)
				checkReceipts(false)
			}
			days := v3Startup(t, db, origin)
			if name == "fresh" {
				require.JSONEq(t, assertDefaults(t, ref, "", true), assertDefaults(t, db, "", true))
				var versions []int64
				require.NoError(t, db.Raw("SELECT version_id FROM goose_db_version ORDER BY id").Scan(&versions).Error)
				require.Equal(t, []int64{0, storage.V3EntryVersion, storage.V3IntegrityVersion, storage.V3OAuthRetirementVersion, storage.V3RecallRetirementVersion, storage.V3AuditRetentionVersion, storage.V3DeletionVersion, storage.V3LocalHistoryVersion, storage.V3GroupingVersion, storage.V3PersonalVersion, storage.V3CleanupVersion, storage.V3SpaceProofVersion}, versions)
			} else {
				checkReceipts(true)
				require.Equal(t, history, v3History(t, db, 20261223120001))
				require.Equal(t, before, preservedData(t, db, spans))
			}
			want.compare(t, s.captureSchema(t, name, db, days))
			_, data := s.dump(t, name, "--data-only")
			v3Startup(t, db, origin)
			_, restart := s.dump(t, name, "--data-only")
			require.Empty(t, schemaDiff(t, data, restart))
			if name != "fresh" {
				fixture.verifyV3(t, db)
				require.Equal(t, before, preservedData(t, db, spans))
			}

			// An explicit historical XID must not bypass the audit insertion trigger.
			var assigned, current string
			require.NoError(t, storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
				return tx.Raw(`INSERT INTO audit_log(operation, entity_type, entity_id, insertion_xid)
					VALUES ('CREATE', 'profile', 'test', '0')
					RETURNING insertion_xid::text, pg_current_xact_id()::text`).Row().Scan(&assigned, &current)
			}))
			require.Equal(t, current, assigned)
			require.NotEqual(t, "0", assigned)

			if name == "fresh" {
				s.setup(t, name, "ALTER POLICY audit_log_retention ON audit_log USING(true)")
				s.refuse(t, name, db, "audit_log")
				s.setup(t, name, "ALTER POLICY audit_log_retention ON audit_log USING(current_setting('app.tx_mode',true)='system' AND current_setting('app.audit_retention',true)='on')")
				s.setup(t, name, scope+"WHEN (false) "+inherit)
				s.refuse(t, name, db, "semantic_assessments")
			} else {
				require.Error(t, storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
					return tx.Exec("INSERT INTO private_memory_legal_holds(team_id,space_id) VALUES(?,?)", fixture.a.TeamID, fixture.a.MemorySpaceID).Error
				}))
				v3Startup(t, db, origin)
				if name == "checkpoint" {
					id := fixture.a.TeamID
					team := id.String()
					rls := storage.NewRLS()
					owner := privacy.NewPrivateMemoryRepository(db, rls)
					require.NoError(t, owner.Prepare(t.Context()))
					op, created, err := owner.RequestControlErasure(t.Context(), fixture.a.MemorySpaceID, strings.Repeat("3", 64), strings.Repeat("4", 64), "after_retirement")
					require.NoError(t, err)
					require.True(t, created)
					require.NotNil(t, op)
					repo := accesspg.NewTeamRepository(db, rls).WithTeamMemoryPurger(owner)
					_, deleteErr := repo.DeleteLocal(t.Context(), id, audit.Entry{ID: uuid.NewString(), EntityID: team, ProfileID: &team, Timestamp: time.Now().UTC(), ActorRole: "control", Operation: "DELETE", EntityType: "team", Metadata: []byte("{}"), CorrelationID: uuid.NewString()})
					require.NoError(t, deleteErr)
					v3Startup(t, db, origin)
					file, _ := s.dump(t, name, "--format=plain")
					lost := s.open(t, "missing_private_receipt", file)
					s.setup(t, "missing_private_receipt", `DELETE FROM retired_memory_spaces r USING private_memory_erasure_operations o
 WHERE o.team_id=r.team_id AND o.space_id=r.space_id AND o.status='completed' AND r.owner_membership_id IS NOT NULL`)
					s.refuseLineage(t, "missing_private_receipt", lost, true, "team_deletions")
					require.ErrorContains(t, rls.WithSystemReadOnlyRepeatableTx(t.Context(), lost, func(tx *gorm.DB) error {
						return storage.VerifyV3Lineage(t.Context(), tx.Statement.ConnPool, origin)
					}), "team_deletions")
					restored := s.open(t, "after_delete", file)
					v3Startup(t, restored, origin)
					s.setup(t, "after_delete", `DELETE FROM retired_memory_spaces WHERE owner_membership_id IS NULL`)
					s.refuseLineage(t, "after_delete", restored, true, "team_deletions")
				}
			}
		})
	}

	t.Run("oauth_retirement", func(t *testing.T) { s.verifyOAuthRetirement(t) })
	t.Run("integrity", func(t *testing.T) { s.verifyIntegrityBoundary(t) })
	t.Run("retired", func(t *testing.T) {
		db := s.open(t, "retired", "")
		checkStartup(t, db)
		s.approveRetirement(t, "retired")
		require.NoError(t, storage.RunV2Fixture(t.Context(), db, "retire-controls"))
		before := v3History(t, db, 20261223120001)
		v3Startup(t, db, domain.V3Upgrade)
		require.Equal(t, before, v3History(t, db, 20261223120001))
		require.NoError(t, RunMigrationControlRetirement(t.Context(), db, time.Minute, newProgressLog(t).logger))
		assertRetired(t, db, 20260917010001)
	})
	t.Run("subsequent", func(t *testing.T) {
		db := s.open(t, "second", "")
		days := v3Startup(t, db, domain.V3Fresh)
		ref := s.open(t, "subsequent_upgrade", "")
		checkStartup(t, ref)
		upgradeDays := v3Startup(t, ref, domain.V3Upgrade)
		extraMigration(t)
		for _, target := range []*gorm.DB{db, ref} {
			m, err := storage.NewMigrator(target)
			require.NoError(t, err)
			pending, err := m.HasPending(t.Context())
			require.NoError(t, err)
			require.True(t, pending)
			require.NoError(t, m.RunUp(t.Context()))
			assertCurrentAuthority(t, target)
			assertNextMigration(t, target)
			before := v3History(t, target, storage.V3SpaceProofVersion+1)
			require.NoError(t, m.RunUp(t.Context()))
			require.Equal(t, before, v3History(t, target, storage.V3SpaceProofVersion+1))
			require.NoError(t, m.RunDown(t.Context()))
			assertCurrentAuthority(t, target)
			require.ErrorIs(t, m.RunDown(t.Context()), storage.ErrInvalidMigrationState)
			require.NoError(t, m.RunUp(t.Context()))
			assertCurrentAuthority(t, target)
			assertNextMigration(t, target)
		}
		require.Empty(t, schemaDiff(t, upgradeDays.Replace(schemaCatalog(t, ref)), days.Replace(schemaCatalog(t, db))))
	})
	t.Run("readers", func(t *testing.T) {
		fresh, existing := s.open(t, "reader_fresh", ""), s.open(t, "reader_old", "")
		checkStartup(t, existing)
		// Rendering settings must not affect catalog identity or leak out of admission.
		for _, tc := range []struct{ name, origin string }{{"reader_fresh", domain.V3Fresh}, {"reader_old", domain.V3Upgrade}} {
			role := "ALTER ROLE schema_owner IN DATABASE " + tc.name + " SET "
			s.setup(t, tc.name, role+"quote_all_identifiers=on; "+role+"IntervalStyle=iso_8601; "+role+"bytea_output=escape")
			quoted := s.connect(t, tc.name, "schema_owner")
			v3Startup(t, quoted, tc.origin)
			v3Startup(t, quoted, tc.origin)
			var unchanged bool
			require.NoError(t, quoted.Raw(`SELECT current_setting('quote_all_identifiers')='on'
 AND current_setting('IntervalStyle')='iso_8601' AND current_setting('bytea_output')='escape'`).Row().Scan(&unchanged))
			require.True(t, unchanged)
			require.NoError(t, quoted.Exec("CREATE INDEX unexpected ON teams(name)").Error)
			s.refuse(t, tc.name, quoted, "teams")
			require.NoError(t, quoted.Exec("DROP INDEX unexpected").Error)
			if tc.origin == domain.V3Fresh {
				s.setup(t, tc.name, `UPDATE private_memory_migration_state SET report='{"blockers":["unresolved"]}' WHERE singleton`)
				assertHistoricalOnly(t, quoted)
				s.setup(t, tc.name, `UPDATE private_memory_migration_state SET report='{}' WHERE singleton`)
			}
		}
		for _, target := range []*gorm.DB{fresh, existing} {
			pool, err := target.DB()
			require.NoError(t, err)
			version, err := evalharness.SeedSchemaVersion(t.Context(), pool)
			require.NoError(t, err)
			require.Equal(t, storage.V3SpaceProofVersion, version)
		}
		s.verifySeparateRoles(t)
		for _, width := range []int{1536, 3072, 4096} {
			db := s.open(t, fmt.Sprintf("ann_%d", width), "")
			v3Startup(t, db, domain.V3Fresh)
			input := maintenance.EnsureActiveSearchContractInput{Provider: "openai", Model: "fixture", Dimensions: width}
			_, err := searchpg.NewStore(db, storage.NewRLS()).EnsureActiveSearchContract(t.Context(), input)
			require.NoError(t, err)
			v3Startup(t, db, domain.V3Fresh)
			if width == 1536 {
				s.verifyDerivedIndexRecovery(t, "ann_1536", input)
			}
		}
	})
	t.Run("sources", func(t *testing.T) {
		db := s.open(t, "sources", "")
		root := installerCopy(t)
		logger := newProgressLog(t)
		var loads int
		hook := stageHook{logger.logger, func(stage string) {
			if stage == "source" {
				loads++
			}
			if stage == "preflight" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "v2_9", "20261226010001_v3_entry.sql"), []byte("invalid"), 0600))
			}
		}}
		require.NoError(t, RunUp(t.Context(), db, time.Minute, hook))
		require.Equal(t, 1, loads)
		before := v3History(t, db, storage.V3GroupingVersion)
		require.ErrorContains(t, RunUp(t.Context(), db, time.Minute, hook), "source")
		require.Equal(t, 2, loads)
		require.Equal(t, before, v3History(t, db, storage.V3GroupingVersion))
		assertV3Failure(t, logger, "source", "v3_entry", "unverified", "not_started")
		require.NoError(t, os.WriteFile(filepath.Join(root, "v2_9", "20261226010000_v3_retirement.sql"), []byte("invalid"), 0600))
		logs := newProgressLog(t)
		require.ErrorContains(t, RunUp(t.Context(), db, time.Minute, logs.logger), "source")
		assertV3Failure(t, logs, "source", "v3_retirement", "unverified", "not_started")
		require.Equal(t, before, v3History(t, db, storage.V3GroupingVersion))
	})
}

func (s schemaCluster) verifySeparateRoles(t *testing.T) {
	t.Helper()
	// CURRENT_USER is already an exact login name. Parsing it as regrole
	// would treat a numeric owner as an OID and fold a quoted name to lowercase.
	s.open(t, "numeric_owner", "")
	s.setup(t, "numeric_owner", `CREATE ROLE "33344455" LOGIN PASSWORD 'schema-fixture';
 GRANT CONNECT,CREATE,TEMPORARY ON DATABASE numeric_owner TO "33344455";
 GRANT USAGE,CREATE ON SCHEMA public TO "33344455"`)
	numeric := s.connect(t, "numeric_owner", "33344455")
	v3Startup(t, numeric, domain.V3Fresh)
	v3Startup(t, numeric, domain.V3Fresh)

	db := s.open(t, "roles", "")
	checkStartup(t, db)
	s.setup(t, "roles", `CREATE ROLE "Schema_App" LOGIN PASSWORD 'schema-fixture' NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
 CREATE ROLE app_grants NOLOGIN;
 CREATE ROLE app_member LOGIN PASSWORD 'schema-fixture';
 CREATE ROLE direct_member LOGIN PASSWORD 'schema-fixture';
 GRANT app_grants TO app_member,direct_member WITH INHERIT TRUE;
 CREATE ROLE log_writer LOGIN PASSWORD 'schema-fixture' NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`)
	require.NoError(t, db.Exec("GRANT INSERT ON operation_logs TO log_writer").Error)
	require.NoError(t, db.Exec(`GRANT EXECUTE ON FUNCTION dense_mem_maintain_operation_log_partitions(integer,bigint,integer,integer),
 dense_mem_measure_operation_log_storage() TO "Schema_App",app_grants`).Error)
	require.NoError(t, db.Exec(`GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO "Schema_App",app_grants,direct_member;
 GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO "Schema_App",app_grants,direct_member;
 GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(uuid,uuid),dense_mem_lock_memory_space(uuid,uuid) TO "Schema_App",app_grants`).Error)
	member := s.connect(t, "roles", "app_member")
	require.ErrorContains(t, RunUp(t.Context(), member, time.Minute, newProgressLog(t).logger), "migration owner")
	app := s.connect(t, "roles", "Schema_App")
	require.ErrorContains(t, RunUp(t.Context(), app, time.Minute, newProgressLog(t).logger), "migration owner")
	noPublication(t, db)
	v3Startup(t, db, domain.V3Upgrade)
	// Grants on existing tables do not cover receipts created by the owner.
	require.NoError(t, db.Exec(`GRANT SELECT,INSERT,UPDATE,DELETE ON
 team_deletions,retired_memory_spaces,retired_team_memberships,retired_ownership_aliases,
 retained_team_records,detached_memory_links,migration_record_omissions,private_retirement_intents,private_cleanup_inventory
 TO "Schema_App",app_grants,direct_member;
 GRANT SELECT ON historical_team_origins,historical_audit_events TO "Schema_App",app_grants,direct_member`).Error)
	v3Startup(t, s.connect(t, "roles", "Schema_App"), domain.V3Upgrade)
	v3Startup(t, member, domain.V3Upgrade)
	require.NoError(t, db.Exec("REVOKE SELECT ON private_memory_migration_state,private_memory_migration_constraints,data_migration_runs,data_migration_checkpoints FROM app_grants").Error)
	v3Startup(t, member, domain.V3Upgrade)
	require.Error(t, RunPrivateMemoryMigration(t.Context(), member, "stale", newProgressLog(t).logger))
	// The login may also have direct relation grants and inherit the function pairs.
	direct := s.connect(t, "roles", "direct_member")
	v3Startup(t, direct, domain.V3Upgrade)
	// Membership alone does not make the group's grants effective.
	s.setup(t, "roles", `GRANT app_grants TO app_member WITH INHERIT FALSE`)
	require.ErrorContains(t, RunUp(t.Context(), member, time.Minute, newProgressLog(t).logger), "catalog differs from checkpoint")
	s.setup(t, "roles", `GRANT app_grants TO direct_member WITH INHERIT FALSE`)
	require.ErrorContains(t, RunUp(t.Context(), direct, time.Minute, newProgressLog(t).logger), "catalog differs from checkpoint")
	s.setup(t, "roles", `GRANT app_grants TO direct_member WITH INHERIT TRUE`)
	writer := s.connect(t, "roles", "log_writer")
	require.NoError(t, operationspg.NewOperationLogRepository(writer, storage.NewRLS()).ProbeOperationLogSink(t.Context()))
	require.ErrorContains(t, writer.Exec("DELETE FROM operation_logs").Error, "42501")
	for _, change := range [][3]string{
		{"GRANT EXECUTE ON FUNCTION dense_mem_measure_operation_log_storage() TO PUBLIC", "REVOKE EXECUTE ON FUNCTION dense_mem_measure_operation_log_storage() FROM PUBLIC", "function:dense_mem_measure_operation_log_storage()"},
		{`GRANT SELECT ON teams TO "Schema_App" WITH GRANT OPTION`, `REVOKE GRANT OPTION FOR SELECT ON teams FROM "Schema_App"`, "teams"},
		{`GRANT TRUNCATE ON teams TO "Schema_App"`, `REVOKE TRUNCATE ON teams FROM "Schema_App"`, "teams"},
		{"GRANT DELETE ON operation_logs TO log_writer", "REVOKE DELETE ON operation_logs FROM log_writer", "operation_logs"},
		{"GRANT INSERT ON operation_logs TO PUBLIC", "REVOKE INSERT ON operation_logs FROM PUBLIC", "operation_logs"},
	} {
		require.NoError(t, db.Exec(change[0]).Error)
		s.refuse(t, "roles", app, change[2])
		require.NoError(t, db.Exec(change[1]).Error)
	}
	v3Startup(t, app, domain.V3Upgrade)
}

func (s schemaCluster) verifyDerivedIndexRecovery(t *testing.T, name string, input maintenance.EnsureActiveSearchContractInput) {
	t.Helper()
	// Reproduce the pg_index flags left by an interrupted concurrent build
	// on the disposable cluster, keeping the real definitions and generations.
	s.setup(t, name, `UPDATE pg_index SET indisvalid=false, indisready=false
 WHERE indrelid = 'recall_heading_vectors'::regclass
 AND indexrelid IN (SELECT oid FROM pg_class WHERE relam=(SELECT oid FROM pg_am WHERE amname='hnsw'))`)
	db := s.connect(t, name, "schema_owner")
	const validDerived = `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
 WHERE indrelid = 'recall_heading_vectors'::regclass
 AND indisvalid AND indisready AND indislive AND relam=(SELECT oid FROM pg_am WHERE amname='hnsw')`
	var count int
	require.NoError(t, db.Raw(validDerived).Row().Scan(&count))
	require.Zero(t, count)
	v3Startup(t, db, domain.V3Fresh)
	_, err := searchpg.NewStore(db, storage.NewRLS()).EnsureActiveSearchContract(t.Context(), input)
	require.NoError(t, err)
	require.NoError(t, db.Raw(validDerived).Row().Scan(&count))
	require.Equal(t, 1, count)
	v3Startup(t, db, domain.V3Fresh)
	s.setup(t, name, `UPDATE pg_index SET indisvalid=false WHERE indrelid='search_documents'::regclass
 AND indexrelid IN (SELECT oid FROM pg_class WHERE relam=(SELECT oid FROM pg_am WHERE amname='hnsw'))`)
	s.refuse(t, name, db, "search_index_generations")
}

func installerCopy(t *testing.T) string {
	t.Helper()
	source := storage.MigrationsDir()
	dir := t.TempDir()
	target := filepath.Join(dir, "migrations", "postgres")
	manifest, err := os.ReadFile(filepath.Join(source, "v3.sha256"))
	require.NoError(t, err)
	for _, line := range strings.Split(strings.TrimSpace(string(manifest)), "\n") {
		_, name, found := strings.Cut(line, "  ")
		require.True(t, found)
		body, err := os.ReadFile(filepath.Join(source, name))
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(target, name)), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(target, name), body, 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(target, "v3.sha256"), manifest, 0600))
	t.Chdir(dir)
	return target
}

func extraMigration(t *testing.T) {
	t.Helper()
	appendNextMigration(t, `-- +goose Up
SET LOCAL app.tx_mode='system';
INSERT INTO app_config(key,value) VALUES ('fixture_next', 'applied');
-- +goose Down
SET LOCAL app.tx_mode='system';
DELETE FROM app_config WHERE key='fixture_next';
`)
}
func appendNextMigration(t *testing.T, sql string) {
	t.Helper()
	root := installerCopy(t)
	name := fmt.Sprintf("v2_9/%d_test_next.sql", storage.V3SpaceProofVersion+1)
	body := []byte(sql)
	require.NoError(t, os.WriteFile(filepath.Join(root, name), body, 0600))
	f, err := os.OpenFile(filepath.Join(root, "v3.sha256"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = fmt.Fprintf(f, "%x  %s\n", sha256.Sum256(body), name)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func assertNextMigration(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		var ok bool
		require.NoError(t, tx.Raw(`SELECT (SELECT count(*)=1 FROM app_config WHERE key='fixture_next' AND value='applied')
 AND (SELECT count(*)=1 FROM goose_db_version WHERE version_id=? AND is_applied)`, storage.V3SpaceProofVersion+1).Row().Scan(&ok))
		require.True(t, ok)
		return nil
	}))
}

func (s schemaCluster) approveRetirement(t *testing.T, name string) *gorm.DB {
	t.Helper()
	dsn, err := url.Parse(s.dsn)
	require.NoError(t, err)
	dsn.Path = "/" + name
	admin, err := storage.Open(t.Context(), migrationProgressTestConfig{dsn.String()})
	require.NoError(t, err)
	pool, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	tx, err := pool.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, testfixture.SeedRetirement(t.Context(), tx))
	require.NoError(t, tx.Commit())
	return admin
}
func assertRetired(t *testing.T, db *gorm.DB, version int64) {
	t.Helper()
	var valid bool
	require.NoError(t, db.Raw(`SELECT NOT EXISTS(SELECT FROM pg_tables WHERE schemaname='public' AND tablename LIKE 'v2_migration_%')
 AND (SELECT count(*)=1 AND min(version_id)=? FROM goose_db_version WHERE version_id IN (20260917010001,20261226010000))`, version).Row().Scan(&valid))
	require.True(t, valid)
}

func assertV3Failure(t *testing.T, logs *progressLog, stage, object, checkpoint, outcome string) {
	t.Helper()
	for _, event := range logs.records(t) {
		if event["msg"] != "postgres_v3_migration_failed" {
			continue
		}
		require.Equal(t, stage, event["stage"])
		require.NotEmpty(t, event["migration_execution_id"])
		require.NotEmpty(t, event["cause"])
		require.Equal(t, true, event["database_detail_omitted"])
		require.Equal(t, outcome, event["transaction_outcome"])
		require.Equal(t, checkpoint, event["checkpoint"])
		require.Equal(t, object, event["object"])
		version := storage.V3EntryVersion
		if object == "v3_grouping" {
			version = storage.V3GroupingVersion
		} else if object == "v3_recall_retirement" || (stage == "fence" && strings.HasSuffix(checkpoint, "/20261229031632")) {
			version = storage.V3RecallRetirementVersion
		} else if stage == "oauth_retirement" || (stage == "fence" && strings.HasSuffix(checkpoint, "/20261228010000")) {
			version = storage.V3OAuthRetirementVersion
		} else if object == "v3_integrity" || stage == "fence" {
			version = storage.V3IntegrityVersion
		} else if object == "v3_local_history" && checkpoint != "unverified" {
			version = storage.V3LocalHistoryVersion
		} else if object == "v3_retirement" {
			version = storage.V3RetirementVersion
		} else if object == "v3_migration" {
			version = storage.V3SpaceProofVersion + 1
		}
		require.EqualValues(t, version, event["migration_version"])
		if stage == "fence" {
			require.Equal(t, "lock timeout", event["cause"])
		}
		if stage == "integrity" || stage == "oauth_retirement" || stage == "separate_groups" {
			require.Contains(t, event["cause"], "SQLSTATE P0001")
		}
		if stage == "apply_sql" {
			require.Equal(t, "database operation failed (SQLSTATE 23505)", event["cause"])
			require.Contains(t, event["recovery_action"], "verify committed prefix and partial effects")
			require.NotContains(t, fmt.Sprint(event), "fixture_next")
		} else if object == "private_memory_migration_state" {
			require.Equal(t, "v3 private_memory_migration_state: source fingerprint changed", event["cause"])
			require.Equal(t, "rerun private-memory-preflight and verify the source fingerprint before retrying", event["recovery_action"])
		} else if stage == "source" {
			require.Equal(t, "migration checksum mismatch", event["cause"])
			require.Equal(t, "restore the complete matching installer image", event["recovery_action"])
		} else {
			require.Contains(t, event["recovery_action"], "restore the stopped-writer backup only before reopening")
			require.Contains(t, event["recovery_action"], "repair forward after reopening")
			require.NotContains(t, event["recovery_action"], "v2.9.9")
			if stage != "separate_groups" && stage != "retire_recall" && stage != "publish" && stage != "integrity" && stage != "oauth_retirement" && stage != "fence" {
				require.Contains(t, event["cause"], "v3 "+object+": ")
			}
		}
		return
	}
	t.Fatal("missing structured failure")
}
