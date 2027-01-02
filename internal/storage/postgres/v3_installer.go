package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
	gooselock "github.com/pressly/goose/v3/lock"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

// UpgradePurger operates on the already fenced installer transaction.
// Composition supplies the Access/Privacy implementation without a pool checkout.
type UpgradePurger func(context.Context, *sql.Tx, uuid.UUID, uuid.UUID, string) error

func (m *Migrator) WithUpgradePurger(p UpgradePurger) *Migrator { m.purge = p; return m }

// Migrator owns one startup, including the final read-only validation.
type Migrator struct {
	purge              UpgradePurger
	db                 *sql.DB
	dir                string
	logger             MigrationLogger
	before             func(pending, empty bool) error
	privateFingerprint string
}

type MigrationLogger interface {
	Info(string, ...any)
	Error(string, ...any)
}

func NewMigrator(db *gorm.DB) (*Migrator, error) {
	if db == nil {
		return nil, errors.New("migration provider: database is required")
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	return NewMigratorWithDB(pool), nil
}

func NewMigratorWithDB(db *sql.DB) *Migrator {
	return &Migrator{db: db, dir: MigrationsDir()}
}

func (m *Migrator) WithLogger(logger MigrationLogger) *Migrator {
	m.logger = logger
	return m
}

// WithPrivateFingerprint binds the operator's guard to every admission
// snapshot, including the one taken after fencing application writes.
func (m *Migrator) WithPrivateFingerprint(expected string) *Migrator {
	m.privateFingerprint = expected
	return m
}

// WithPreflight attaches an optional read-only operator check. It runs
// after initial admission, before any Goose write, using this startup's
// source set. The lock and transaction still recheck database state.
func (m *Migrator) WithPreflight(check func(pending, empty bool) error) *Migrator {
	m.before = check
	return m
}

func (m *Migrator) RunUp(ctx context.Context) error { return m.runV3(ctx, false, false) }

func (m *Migrator) RunDown(ctx context.Context) error { return m.runV3(ctx, false, true) }

func (m *Migrator) RunMigrationControlRetirement(ctx context.Context) error {
	return m.runV3(ctx, true, false)
}

func (m *Migrator) pending(ctx context.Context) (*v3Bundle, admission, error) {
	if m == nil || m.db == nil {
		return nil, admission{}, errors.New("migration provider: database is required")
	}
	b, err := loadV3(m.dir)
	if err != nil {
		return nil, admission{}, err
	}
	a, err := b.inspect(ctx, m.db)
	return b, a, err
}

func (m *Migrator) HasPending(ctx context.Context) (bool, error) {
	b, a, err := m.pending(ctx)
	if err != nil {
		return false, err
	}
	return a.applied < len(b.versions), nil
}

func (m *Migrator) Status(ctx context.Context) error {
	b, a, err := m.pending(ctx)
	if err != nil {
		return err
	}
	for i, v := range b.versions {
		state := "pending"
		if i < a.applied {
			state = "applied"
		}
		log.Printf("%d %s", v, state)
	}
	return nil
}

func ValidateStartupMigrationState(ctx context.Context, db *sql.DB, dir string) error {
	b, a, err := (&Migrator{db: db, dir: dir}).pending(ctx)
	if err != nil {
		return err
	}
	return b.validate(a)
}

func (b *v3Bundle) validate(a admission) error {
	if a.applied != len(b.versions) {
		return refused("goose_db_version", "pending v3 migrations")
	}
	return nil
}

type installation struct {
	migrationStep
	logger   MigrationLogger
	progress *MigrationProgress
}

func (e *installation) verified(b *v3Bundle, a admission) {
	switch {
	case a.applied > 0:
		e.checkpoint = fmt.Sprintf("%s/%d", a.origin, b.versions[a.applied-1])
	case a.empty:
		e.checkpoint = "empty"
	default:
		e.checkpoint = "v2.9.9"
	}
}

func (e *installation) at(stage, object string) {
	e.stage, e.object = stage, object
	if e.progress != nil {
		step := e.migrationStep
		e.progress.current.Store(&step)
	}
	if e.logger != nil {
		e.logger.Info("postgres_v3_migration", e.attrs()...)
	}
}

func (e *installation) finish(err error) error {
	if err == nil {
		e.at("validated", e.object)
		return nil
	}
	reason := MigrationFailureReason(err)
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if pg.Code == "55P03" {
			reason = "lock timeout"
		}
		if e.stage == "retire" {
			// Retained dependency names and operator evidence are untrusted.
			for _, gate := range []string{"latest migration run lacks approved detached-release retirement preflight", "required operational gate evidence is incomplete", "explicit operator authorization is incomplete", "approved row-count snapshot", "unexpected cross-boundary foreign keys", "unexpected dependency on retired tables", "unexpected retained definition references"} {
				if strings.HasPrefix(pg.Message, "migration-control retirement blocked: "+gate) {
					reason = gate
					break
				}
			}
		}
	}
	if strings.HasPrefix(reason, "v3 ") {
		if object, _, ok := strings.Cut(strings.TrimPrefix(reason, "v3 "), ": "); ok {
			e.object = object
		}
	}
	recovery := "stop writers and DDL, verify the last checkpoint, restore the stopped-writer backup only before reopening, repair forward after reopening"
	if errors.Is(err, privacy.ErrPrivateMemoryMigrationBlocked) {
		recovery = "rerun private-memory-preflight and verify the source fingerprint before retrying"
	} else if e.stage == "source" {
		reason = "missing or invalid v3 source manifest"
		var failure *sourceFailure
		if errors.As(err, &failure) {
			e.version, e.object, reason = failure.version, failure.object(), failure.reason
		}
		recovery = "restore the complete matching installer image"
	} else if e.outcome == "unknown" || e.outcome == "committed" {
		recovery = "verify committed prefix and partial effects before resuming, repair forward after reopening"
	}
	if e.logger != nil {
		e.logger.Error("postgres_v3_migration_failed", append(e.attrs(), "cause", reason, "recovery_action", recovery, "database_detail_omitted", true)...)
	}
	return &MigrationFailure{Cause: err, Reason: fmt.Sprintf("v3 %s %s version %d: %s. %s", e.stage, e.object, e.version, reason, recovery)}
}

func (m *Migrator) runV3(ctx context.Context, maintenance, down bool) (err error) {
	if m == nil || m.db == nil {
		return errors.New("migration provider: database is required")
	}
	progress, _ := ctx.Value(migrationProgressKey{}).(*MigrationProgress)
	e := &installation{logger: m.logger, progress: progress}
	e.version, e.outcome, e.checkpoint = V3EntryVersion, "not_started", "unverified"
	if maintenance {
		e.version = V3RetirementVersion
	}
	if progress != nil {
		e.execution = progress.current.Load().execution
	} else {
		e.execution = uuid.NewString()
	}
	defer func() { err = e.finish(err) }()
	e.at("source", v3Manifest)
	b, err := loadV3(m.dir)
	if err != nil {
		return err
	}
	b.event = e
	b.privateFingerprint = m.privateFingerprint
	b.historical = maintenance || m.privateFingerprint != "" || m.before != nil
	e.at("preflight", "catalog")
	a, err := b.inspect(ctx, m.db)
	if err != nil {
		return err
	}
	e.verified(b, a)
	if m.before != nil {
		if err = m.before(a.applied < len(b.versions), a.empty); err != nil {
			return err
		}
	}
	if down && a.applied <= spaceProofStep {
		return refused("entry", "cannot roll back across v3 entry, integrity, OAuth retirement, Recall retirement, team deletion, local history, Evidence grouping or private cleanup")
	}
	locker, err := gooselock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	guard := &admissionLock{SessionLocker: locker, b: b, down: down, purge: m.purge}
	provider, err := b.provider(m.db, guard, maintenance)
	if err != nil {
		return err
	}
	apply := func(version int64) error {
		e.version = version
		e.outcome = "not_started"
		e.at("lock", "goose_db_version")
		_, err := provider.ApplyVersion(ctx, version, !down)
		if err != nil && !(errors.Is(err, goose.ErrAlreadyApplied) && !down) {
			var partial *goose.PartialError
			if errors.As(err, &partial) && partial.Failed.Source.Type == goose.TypeSQL {
				// Goose reports which SQL migration failed, but not whether
				// it used a transaction or which statements took effect.
				e.outcome = "unknown"
				e.at("apply_sql", "v3_migration")
			} else if e.outcome == "in_transaction" {
				// A connection failure can hide a commit response. Never promise a
				// rollback unless the executor failed before returning to Goose.
				e.outcome = "unknown"
				var pg *pgconn.PgError
				if errors.As(err, &pg) && !strings.HasPrefix(pg.Code, "08") && pg.Code != "57P01" {
					e.outcome = "rolled_back"
				}
			}
			return err
		}
		e.outcome = "committed"
		e.at("committed", "goose_db_version")
		return nil
	}
	if down {
		if err = apply(b.versions[a.applied-1]); err != nil {
			return err
		}
		e.at("startup_validation", "authority")
		current, err := b.inspect(ctx, m.db)
		if err != nil {
			return err
		}
		e.verified(b, current)
		if current.applied != a.applied-1 {
			return refused("goose_db_version", "rollback target changed")
		}
		return nil
	}
	for _, version := range b.versions[a.applied:] {
		if err = apply(version); err != nil {
			return err
		}
	}
	if maintenance && !a.retired {
		if err = apply(V3RetirementVersion); err != nil {
			return err
		}
	}
	e.at("startup_validation", "authority")
	current, err := b.inspect(ctx, m.db)
	if err != nil {
		return err
	}
	if maintenance && !current.retired {
		return refused("retirement", "missing completion receipt")
	}
	e.verified(b, current)
	return b.validate(current)
}

// Goose calls this on the ApplyVersion connection before creating even the
// version table. On a failed acquisition Goose only closes the connection,
// which alone would return a session lock to the pool.
type admissionLock struct {
	purge UpgradePurger
	gooselock.SessionLocker
	b    *v3Bundle
	down bool
}

func discardSession(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

func (l *admissionLock) SessionLock(ctx context.Context, conn *sql.Conn) (err error) {
	if err = l.SessionLocker.SessionLock(ctx, conn); err != nil {
		discardSession(conn)
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, l.SessionUnlock(context.WithoutCancel(ctx), conn))
		}
	}()
	e := l.b.event
	e.at("locked_admission", "catalog")
	a, err := l.b.inspect(ctx, conn)
	if err != nil {
		return err
	}
	e.verified(l.b, a)
	// A restricted application login may validate a completed installation.
	// Only the migration owner may change an existing Goose history.
	var owns bool
	if err := conn.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM pg_class
 WHERE relnamespace='public'::regnamespace AND relname='goose_db_version'
   AND relowner<>(SELECT oid FROM pg_roles WHERE rolname=current_user))`).Scan(&owns); err != nil {
		return err
	}
	if !owns {
		return refused("goose_db_version", "run pending work as the migration owner")
	}
	if !l.down && e.version == V3CleanupVersion && a.applied == personalStep {
		return l.sweep(ctx, conn)
	}
	if e.version == V3RetirementVersion {
		if a.retired {
			return goose.ErrAlreadyApplied
		}
		return l.b.validate(a)
	}
	if l.down {
		if a.applied <= spaceProofStep || l.b.versions[a.applied-1] != e.version {
			return refused("goose_db_version", "rollback target changed")
		}
	} else if a.applied < len(l.b.versions) && l.b.versions[a.applied] < e.version {
		return refused("goose_db_version", "missing predecessor")
	}
	return nil
}

func (l *admissionLock) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := l.SessionLocker.SessionUnlock(bounded, conn)
	if err != nil {
		discardSession(conn)
	}
	return err
}

func (b *v3Bundle) transition(ctx context.Context, tx *sql.Tx, version int64, body string) (err error) {
	e := b.event
	e.outcome = "in_transaction"
	// Goose cannot attempt commit if its transactional callback fails.
	// A lost response after the callback succeeds is handled by ApplyVersion.
	defer func() {
		if err != nil {
			e.outcome = "rolled_back"
		}
	}()
	e.at("fence", "application_tables")
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'; SET LOCAL TRANSACTION ISOLATION LEVEL READ COMMITTED`); err != nil {
		return err
	}
	// Never upgrade a weaker fence in a second pass. Include partitions
	// with their parent. All identifiers are quoted by PostgreSQL.
	var locks string
	if err := tx.QueryRowContext(ctx, `SELECT string_agg(format('LOCK TABLE public.%I IN %s MODE;',relname,
 CASE WHEN $3 OR relname='v2_compatibility_markers' OR
 ($1 AND relname IN ('evidence_fragments','remember_attempt_events','remember_attempt_diagnostics',
 'private_memory_migration_records','sso_identities','topic_draft_heads')) OR
 ($4 AND relname IN ('sso_providers','team_transfer_identity_mappings')) OR
 ($2 AND starts_with(relname,'v2_migration_')) OR
 ($5 AND relname IN ('recall_rerank_outcomes','recall_outcomes','recall_feedback_events','memory_spaces')) THEN 'ACCESS EXCLUSIVE'
 ELSE 'SHARE ROW EXCLUSIVE' END),E'\n' ORDER BY relname COLLATE "C")
 FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p') AND NOT relispartition`, version == V3IntegrityVersion, version == V3RetirementVersion, version == V3DeletionVersion || version == V3LocalHistoryVersion || version == V3GroupingVersion || version == V3PersonalVersion || version == V3CleanupVersion || version == V3SpaceProofVersion, version == V3OAuthRetirementVersion, version == V3RecallRetirementVersion).Scan(&locks); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, locks); err != nil {
		return err
	}
	e.at("fenced_admission", "catalog")
	a, err := b.classify(ctx, tx)
	if err != nil {
		return err
	}
	if version == V3RetirementVersion {
		if err := b.validate(a); err != nil {
			return err
		}
		e.at("retire", "v2_migration_runs")
		_, err = tx.ExecContext(ctx, body)
		return err
	}
	if version == V3GroupingVersion {
		if a.applied != groupingStep-1 {
			return refused("v3_grouping", "local history schema required")
		}
		e.at("separate_groups", "v3_grouping")
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3LocalHistoryVersion {
		if a.applied != localHistoryStep-1 {
			return refused("v3_local_history", "local deletion schema required")
		}
		e.at("local_history", "v3_local_history")
		if err = scrubPendingCredentialAudits(ctx, tx); err != nil {
			return err
		}
		if err = clearLegacyReservations(ctx, tx); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		if err = publishLocalHistory(ctx, tx); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3OAuthRetirementVersion || version == V3RecallRetirementVersion || version == V3DeletionVersion {
		if err = clearLegacyReservations(ctx, tx); err != nil {
			return err
		}
	}
	if version == V3OAuthRetirementVersion {
		if a.applied != 2 {
			return refused("v3_oauth_retirement", "integrity required before OAuth retirement")
		}
		e.at("oauth_retirement", "sso_providers")
		if err = retireExternalOAuth(ctx, tx, e); err != nil {
			return err
		}
	} else if version == V3RecallRetirementVersion {
		if a.applied != 3 {
			return refused("v3_recall_retirement", "OAuth retirement required before Recall retirement")
		}
		e.at("retire_recall", "v3_recall_retirement")
	}
	if version == V3OAuthRetirementVersion || version == V3RecallRetirementVersion {
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3SpaceProofVersion {
		if a.applied != cleanupStep {
			return refused("team_deletions", "private cleanup required before recording space checksums")
		}
		e.at("space_proof", "team_deletions")
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3PersonalVersion || version == V3CleanupVersion {
		if (version == V3PersonalVersion && a.applied != groupingStep) || (version == V3CleanupVersion && a.applied != personalStep) {
			return refused("private_cleanup_inventory", "incorrect migration predecessor")
		}
		if version == V3PersonalVersion {
			e.at("classify", "credentials")
		} else {
			e.at("complete", "private_cleanup_inventory")
		}
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		if version == V3PersonalVersion {
			// The old writer joined group IDs with commas, which can also occur
			// inside a single ID. Only an exact positive grant can disambiguate it.
			if _, err = tx.ExecContext(ctx, `UPDATE team_memberships m SET departure_evidence=NULL
 FROM sso_identities i JOIN sso_providers p ON p.id=i.provider_id
 JOIN sso_entitlement_cache c ON c.provider_id=p.id AND c.subject=i.subject
 WHERE m.departure_evidence='legacy_uncertain' AND m.actor_identity_id=i.id
 AND m.sso_provider_id=p.id AND m.status='active' AND m.sso_entitlement_status='active'
 AND i.active AND p.enabled AND p.retired_at IS NULL AND c.status='active'
 AND c.authority_revision=p.authority_revision AND c.expires_at>clock_timestamp()
 AND NOT EXISTS(SELECT FROM sso_directory_connectors d WHERE d.provider_id=p.id AND d.status='active')
 AND EXISTS(SELECT FROM sso_group_mappings g WHERE g.team_id=m.team_id AND g.provider_id=p.id
   AND g.enabled AND g.retired_at IS NULL AND g.group_id=ANY(c.groups))`); err != nil {
				return err
			}
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3DeletionVersion {
		if a.applied != 5 {
			return refused("v3_deletion", "audit retention required before team deletion")
		}
		e.at("deletion", "v3_deletion")
		if err = fenceArchiveClaims(ctx, tx); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if version == V3IntegrityVersion {
		if a.applied != 1 {
			return refused("v3_integrity", "entry required before integrity migration")
		}
		e.at("integrity", "v3_integrity")
		if err = publishIntegrity(ctx, tx, a.origin, body); err != nil {
			return err
		}
		a.applied++
		return verifyTransition(ctx, tx, a)
	}
	if a.applied != 0 {
		return refused("entry", "already applied")
	}
	if a.empty {
		e.at("baseline", "schema")
		if _, err = tx.ExecContext(ctx, body); err != nil {
			return err
		}
		var today time.Time
		if err = tx.QueryRowContext(ctx, "SELECT CURRENT_DATE").Scan(&today); err != nil {
			return err
		}
		if err = ensureOperationLogPartitionHorizon(ctx, tx, today); err != nil {
			return err
		}
	}
	// A converted assessment can be sealed apart from its parent ingest.
	// Only a fenced transfer can supply the placement from the source.
	e.at("entry", "semantic_assessments")
	if _, err = tx.ExecContext(ctx, `CREATE OR REPLACE TRIGGER semantic_assessments_inherited_scope
 BEFORE INSERT ON public.semantic_assessments FOR EACH ROW
 WHEN (public.dense_mem_transfer_staging_team(NEW.team_id) IS NOT TRUE)
 EXECUTE FUNCTION public.dense_mem_inherited_private_scope()`); err != nil {
		return err
	}
	e.at("publish", "v2_compatibility_markers")
	if _, err = tx.ExecContext(ctx, `CREATE POLICY v3_publish ON public.v2_compatibility_markers FOR INSERT WITH CHECK (
    current_setting('app.tx_mode',true)='system' AND marker_kind IN ('v3_fresh','v3_upgrade')
    AND status='compatible' AND version='dense-mem.v3.entry.v1')`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO public.v2_compatibility_markers(marker_kind,version,status,metadata)
   VALUES ($1,$2,'compatible',jsonb_build_object('entry',$3::bigint))`, a.origin, domain.V3AuthorityVersion, V3EntryVersion); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DROP POLICY v3_publish ON public.v2_compatibility_markers"); err != nil {
		return err
	}
	a.applied = 1
	return verifyTransition(ctx, tx, a)
}

// Goose appends the journal row after the callback. Check the intended
// catalog and receipts here, and the actual committed history in runV3.
func verifyTransition(ctx context.Context, tx *sql.Tx, a admission) error {
	observed, err := readCatalog(ctx, tx)
	if err != nil {
		return err
	}
	return verifyInstalled(ctx, tx, observed, a)
}
