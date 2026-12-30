//go:build integration

package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const privateHoldBlocksDeletion = "private memory legal hold blocks deletion"

// erasureProgressRecorder collects the progress an erasure reports from
// inside its transaction. pauseAt, when set, blocks the transaction at the
// first event with that step until resume closes.
type erasureProgressRecorder struct {
	mu      sync.Mutex
	events  []privacycontract.ErasureProgress
	pauseAt string
	paused  chan struct{}
	resume  chan struct{}
	once    sync.Once
	resumed sync.Once
}

// release resumes a paused transaction. Tests defer it right after creating
// the recorder so a failed assertion cannot leave the transaction open and
// block database cleanup.
func (r *erasureProgressRecorder) release() {
	r.resumed.Do(func() { close(r.resume) })
}

func pausingRecorder(step string) *erasureProgressRecorder {
	return &erasureProgressRecorder{pauseAt: step, paused: make(chan struct{}), resume: make(chan struct{})}
}

func (r *erasureProgressRecorder) observe(progress privacycontract.ErasureProgress) {
	r.mu.Lock()
	r.events = append(r.events, progress)
	r.mu.Unlock()
	if r.pauseAt != "" && progress.Step == r.pauseAt {
		pause := false
		r.once.Do(func() { pause = true })
		if pause {
			close(r.paused)
			<-r.resume
		}
	}
}

func (r *erasureProgressRecorder) steps(step string) []privacycontract.ErasureProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []privacycontract.ErasureProgress
	for _, event := range r.events {
		if event.Step == step {
			found = append(found, event)
		}
	}
	return found
}

// purgedRows sums the rows each table_purged event reported, per table.
func (r *erasureProgressRecorder) purgedRows() map[string]int64 {
	totals := map[string]int64{}
	for _, event := range r.steps(privacycontract.ErasureStepTablePurged) {
		totals[event.Table] += event.Rows
	}
	return totals
}

func awaitSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(30 * time.Second):
		t.Fatal(message)
	}
}

// waitForLockWaiters polls until at least want other backends of this
// database wait on a heavyweight lock with one of the given wait events.
func waitForLockWaiters(t *testing.T, db *gorm.DB, events []string, want int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock' AND wait_event = ANY(?)`, pq.Array(events)).Row().Scan(&waiting))
		if waiting >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d backends waiting on %v, saw %d", want, events, waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func privateIngestExists(t *testing.T, db *gorm.DB, rls *storage.RLS, ingestID uuid.UUID) bool {
	t.Helper()
	var exists bool
	require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_ingests WHERE ingest_id = ?)`, ingestID).Row().Scan(&exists)
	}))
	return exists
}

func privateSpaceGeneration(t *testing.T, db *gorm.DB, spaceID uuid.UUID) int64 {
	t.Helper()
	var generation int64
	require.NoError(t, db.Raw(`SELECT generation FROM memory_spaces WHERE id = ?`, spaceID).Row().Scan(&generation))
	return generation
}

// erasureLineageFixture builds a lineage in which a hold is reachable only
// through a space the erasure deletes from, not through the target:
//
//	A (target) ── mapping, original owner A ──> row copied into B
//	B          ── mapping, original owner B ──> row copied into C
//
// lineage(A) = {A, B, S}; lineage(B) = {A, B, C, S}. A hold on C therefore
// blocks deleting A's copied row in B but is invisible to held(A). The
// mapping records stand in for what the private-memory migration writes.
type erasureLineageFixture struct {
	adminDB, appDB         *gorm.DB
	rls                    *storage.RLS
	repo                   *PrivateMemoryRepositoryImpl
	team                   uuid.UUID
	a, b, c                *domain.Credential
	ingestA, copiedB, rowC uuid.UUID
}

func newErasureLineageFixture(t *testing.T, name string) *erasureLineageFixture {
	t.Helper()
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	ctx := context.Background()
	f := &erasureLineageFixture{adminDB: adminDB, appDB: appDB, rls: rls}
	f.team = uuid.MustParse(createLedgerTeam(t, adminDB, rls, name))
	owner := createLedgerSSOIdentity(t, adminDB, rls, f.team)
	credentials := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	f.a = createOwnedCredential(t, credentials, f.team, owner, name+"-a")
	f.b = createOwnedCredential(t, credentials, f.team, owner, name+"-b")
	f.c = createOwnedCredential(t, credentials, f.team, owner, name+"-c")
	source := createOwnedCredential(t, credentials, f.team, owner, name+"-source")
	f.ingestA = seedPrivateMemoryIngest(t, adminDB, rls, f.team, f.a.ID, f.a.MemorySpaceID, "A private content")
	f.copiedB = seedPrivateMemoryIngest(t, adminDB, rls, f.team, f.b.ID, f.b.MemorySpaceID, "copy of A content in B")
	f.rowC = seedPrivateMemoryIngest(t, adminDB, rls, f.team, f.c.ID, f.c.MemorySpaceID, "copy of B content in C")
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for _, mapping := range []struct {
			originalOwnerSpace, destination, row uuid.UUID
		}{{f.a.MemorySpaceID, f.b.MemorySpaceID, f.copiedB}, {f.b.MemorySpaceID, f.c.MemorySpaceID, f.rowC}} {
			if err := tx.Exec(`INSERT INTO private_memory_migration_records(
					record_id, team_id, source_table, source_key, source_space_id, source_generation,
					original_membership_ids, destination_space_id, destination_generation, destination_key,
					supporting_copy, sealed, completed)
				SELECT ?, ?, 'knowledge_ingests', jsonb_build_array(?::uuid, ?::uuid), ?, 1,
					ARRAY[origin.owner_membership_id], destination.id, destination.generation, jsonb_build_array(?::uuid, ?::uuid),
					true, false, true
				FROM memory_spaces origin, memory_spaces destination
				WHERE origin.id = ? AND destination.id = ?`,
				uuid.New(), f.team, f.team, uuid.New(), source.MemorySpaceID,
				f.team, mapping.row, mapping.originalOwnerSpace, mapping.destination).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	f.repo = NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, f.repo.Prepare(ctx))
	return f
}

func (f *erasureLineageFixture) held(t *testing.T, spaceID uuid.UUID) bool {
	t.Helper()
	var held bool
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.appDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT dense_mem_private_space_held(?)`, spaceID).Row().Scan(&held)
	}))
	return held
}

func (f *erasureLineageFixture) requestAndClaimA(t *testing.T, worker string) *domain.PrivateMemoryErasureOperation {
	t.Helper()
	ctx := context.Background()
	_, created, err := f.repo.RequestControlErasure(ctx, f.a.MemorySpaceID,
		privacycontract.Hash("lineage-erasure", f.a.ID.String()), privacycontract.Hash("lineage-erasure-request", f.a.ID.String()), "lineage_test")
	require.NoError(t, err)
	require.True(t, created)
	claim, err := f.repo.ClaimNext(ctx, worker, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	return claim
}

// TestPrivateErasureDestinationHoldBlocksPurge covers a hold reachable only
// through another space the erasure deletes from. The per-space check before
// the purge reports it as a legal hold, deletes nothing, and the retry after
// release purges A's lineage while C keeps its own row.
func TestPrivateErasureDestinationHoldBlocksPurge(t *testing.T) {
	t.Run("retention_isolation", func(t *testing.T) {
		f := newErasureLineageFixture(t, "retention-isolation")
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		held, eligible := uuid.New(), uuid.New()
		require.NoError(t, f.adminDB.WithContext(ctx).Exec(`INSERT INTO audit_log
			(id,team_id,memory_space_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
			VALUES (?,?,?,now()-interval '40 days','DELETE','private_memory_erasure','held','system','hold'),
			       (?,?,NULL,now()-interval '40 days','DELETE','team','eligible','system','hold')`,
			held, f.team, f.a.MemorySpaceID, eligible, f.team).Error)
		require.NoError(t, f.appDB.WithContext(ctx).Connection(func(conn *gorm.DB) error {
			require.NoError(t, conn.WithContext(ctx).Exec("SET default_transaction_isolation='repeatable read'").Error)
			defer func() {
				require.NoError(t, conn.WithContext(t.Context()).Exec("RESET default_transaction_isolation").Error)
			}()
			// Pin a stale snapshot, then commit a real hold on another connection.
			require.NoError(t, f.rls.WithSystemTx(ctx, conn, func(tx *gorm.DB) error {
				var level string
				require.NoError(t, tx.Raw("SELECT current_setting('transaction_isolation')").Row().Scan(&level))
				require.Equal(t, "repeatable read", level)
				_, created, err := f.repo.PlaceLegalHold(ctx, f.a.MemorySpaceID, "retention_race")
				require.NoError(t, err)
				require.True(t, created)
				require.NoError(t, tx.Exec("SELECT set_config('app.audit_retention','on',true)").Error)
				result := tx.Exec("DELETE FROM audit_log WHERE id IN (?,?)", held, eligible)
				require.NoError(t, result.Error)
				require.Zero(t, result.RowsAffected)
				return nil
			}))
			repo := auditpg.NewStore(conn, f.rls)
			for _, wantHeld := range []bool{true, false} {
				if !wantHeld {
					_, released, err := f.repo.ReleaseLegalHold(ctx, f.a.MemorySpaceID)
					require.NoError(t, err)
					require.True(t, released)
				}
				_, err := repo.PruneAuditBatch(ctx, auditcontract.RetentionCursor{})
				require.NoError(t, err)
				var kept, other bool
				require.NoError(t, f.adminDB.WithContext(ctx).Raw(`SELECT EXISTS(SELECT FROM audit_log WHERE id=?),
					EXISTS(SELECT FROM audit_log WHERE id=?)`, held, eligible).Row().Scan(&kept, &other))
				require.Equal(t, wantHeld, kept)
				require.False(t, other)
			}
			return nil
		}))
	})

	f := newErasureLineageFixture(t, "erasure-destination-hold")
	ctx := context.Background()
	_, _, err := f.repo.PlaceLegalHold(ctx, f.c.MemorySpaceID, "destination_lineage_hold")
	require.NoError(t, err)
	require.False(t, f.held(t, f.a.MemorySpaceID), "the hold must not be visible through the target's lineage")
	require.True(t, f.held(t, f.b.MemorySpaceID), "the hold must be visible through the copied row's space")

	queued, created, err := f.repo.RequestControlErasure(ctx, f.a.MemorySpaceID, privacycontract.Hash("lineage-erasure", f.a.ID.String()), privacycontract.Hash("lineage-erasure-request", f.a.ID.String()), "lineage_test")
	require.NoError(t, err)
	require.True(t, created)
	event := uuid.New()
	require.NoError(t, f.adminDB.Exec(`INSERT INTO audit_log(id,team_id,memory_space_id,timestamp,operation,entity_type,entity_id)
 VALUES(?,?,?,now()-interval '40 days','DELETE','private_memory_erasure','claim')`, event, f.team, f.a.MemorySpaceID).Error)
	repo := auditpg.NewStore(f.appDB, f.rls)
	sweep := func(kept bool) {
		t.Helper()
		_, err := repo.PruneAuditBatch(ctx, auditcontract.RetentionCursor{})
		require.NoError(t, err)
		var exists bool
		require.NoError(t, f.adminDB.Raw("SELECT EXISTS(SELECT FROM audit_log WHERE id=?)", event).Row().Scan(&exists))
		require.Equal(t, kept, exists)
	}
	// Retention wins first. ClaimNext must skip the locked operation.
	require.NoError(t, f.rls.WithSystemTx(ctx, f.appDB, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.audit_retention','on',true)").Error; err != nil {
			return err
		}
		var ready bool
		if err := tx.Raw("SELECT dense_mem_audit_retention_ready(?,?,?)", event, f.team, f.a.MemorySpaceID).Row().Scan(&ready); err != nil {
			return err
		}
		require.True(t, ready)
		skipped, err := f.repo.ClaimNext(ctx, "competing-claim", time.Minute)
		require.NoError(t, err)
		require.Nil(t, skipped)
		return nil
	}))
	// Claim wins before ExecuteClaim acquires the lineage locks.
	require.NoError(t, f.rls.WithSystemTx(ctx, f.appDB, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT id FROM private_memory_erasure_operations WHERE id=? FOR UPDATE", queued.ID).Error; err != nil {
			return err
		}
		sweep(true)
		return nil
	}))
	claim, err := f.repo.ClaimNext(ctx, "destination-hold-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	sweep(true)
	recorder := &erasureProgressRecorder{}
	_, err = f.repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, recorder.observe)
	require.ErrorIs(t, err, ErrPrivateMemoryLegalHold)
	require.Empty(t, recorder.steps(privacycontract.ErasureStepTablePurged), "a blocked erasure must not delete anything")
	for _, row := range []uuid.UUID{f.ingestA, f.copiedB, f.rowC} {
		require.True(t, privateIngestExists(t, f.adminDB, f.rls, row))
	}
	require.NoError(t, f.repo.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "legal_hold"))
	retrying, err := f.repo.GetOperation(ctx, claim.ID)
	require.NoError(t, err)
	require.Equal(t, "legal_hold", retrying.LastErrorCode)
	require.NotNil(t, retrying.NextAttemptAt)

	_, _, err = f.repo.ReleaseLegalHold(ctx, f.c.MemorySpaceID)
	require.NoError(t, err)
	sweep(false)
	generationB := privateSpaceGeneration(t, f.adminDB, f.b.MemorySpaceID)
	f.repo.SetNow(func() time.Time { return *retrying.NextAttemptAt })
	claim, err = f.repo.ClaimNext(ctx, "destination-hold-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	recorder = &erasureProgressRecorder{}
	completed, err := f.repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, recorder.observe)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	holdChecks := recorder.steps(privacycontract.ErasureStepHoldCheck)
	require.Len(t, holdChecks, 1)
	require.Equal(t, 1, holdChecks[0].DestinationCount, "only B is checked besides the target")
	require.False(t, privateIngestExists(t, f.adminDB, f.rls, f.ingestA))
	require.False(t, privateIngestExists(t, f.adminDB, f.rls, f.copiedB))
	require.True(t, privateIngestExists(t, f.adminDB, f.rls, f.rowC), "C's row is outside A's lineage")
	require.Equal(t, generationB+1, privateSpaceGeneration(t, f.adminDB, f.b.MemorySpaceID))
}

// TestPrivateErasureHoldPlacedMidRunSerializes pauses an erasure after its
// hold check. Holds placed then on the target and on a space reachable only
// through a destination wait for the erasure's locks and land after it
// commits, so no hold is placed between the check and the deletes.
func TestPrivateErasureHoldPlacedMidRunSerializes(t *testing.T) {
	f := newErasureLineageFixture(t, "erasure-mid-run-hold")
	ctx := context.Background()
	claim := f.requestAndClaimA(t, "mid-run-worker")
	recorder := pausingRecorder(privacycontract.ErasureStepTablePurged)
	defer recorder.release()
	executed := make(chan error, 1)
	go func() {
		_, err := f.repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, recorder.observe)
		executed <- err
	}()
	awaitSignal(t, recorder.paused, "the erasure did not reach its first purge")
	require.Len(t, recorder.steps(privacycontract.ErasureStepHoldCheck), 1)

	holds := make(chan error, 2)
	for _, space := range []uuid.UUID{f.a.MemorySpaceID, f.c.MemorySpaceID} {
		go func() {
			_, _, err := f.repo.PlaceLegalHold(ctx, space, "mid_run_hold")
			holds <- err
		}()
	}
	waitForLockWaiters(t, f.adminDB, []string{"advisory"}, 2)
	select {
	case err := <-holds:
		t.Fatalf("a hold was placed while the erasure held its locks: %v", err)
	default:
	}
	recorder.release()
	require.NoError(t, <-executed)
	require.NoError(t, <-holds)
	require.NoError(t, <-holds)

	operation, err := f.repo.GetOperation(ctx, claim.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, operation.Status)
	require.False(t, privateIngestExists(t, f.adminDB, f.rls, f.copiedB))
	require.True(t, privateIngestExists(t, f.adminDB, f.rls, f.rowC))
	require.True(t, f.held(t, f.a.MemorySpaceID))
	require.True(t, f.held(t, f.c.MemorySpaceID))
}

// TestPrivateErasureHoldGuardSkipCannotBeForged deletes a held row with every
// incomplete or mismatched form of the erasure markers. Only a system
// transaction naming a processing operation of the same team for the row's
// own space may skip the guard, so every attempt here is blocked.
func TestPrivateErasureHoldGuardSkipCannotBeForged(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "erasure-forged-skip"))
	owner := createLedgerSSOIdentity(t, adminDB, rls, team)
	credentials := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	held := createOwnedCredential(t, credentials, team, owner, "forged-held")
	processing := createOwnedCredential(t, credentials, team, owner, "forged-processing")
	queued := createOwnedCredential(t, credentials, team, owner, "forged-queued")
	otherTeam := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "erasure-forged-skip-other"))
	otherOwner := createLedgerSSOIdentity(t, adminDB, rls, otherTeam)
	foreign := createOwnedCredential(t, credentials, otherTeam, otherOwner, "forged-foreign")
	heldRow := seedPrivateMemoryIngest(t, adminDB, rls, team, held.ID, held.MemorySpaceID, "held private content")

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	request := func(space *domain.Credential) {
		_, created, err := repo.RequestControlErasure(ctx, space.MemorySpaceID,
			privacycontract.Hash("forged-skip", space.ID.String()), privacycontract.Hash("forged-skip-request", space.ID.String()), "forged_skip")
		require.NoError(t, err)
		require.True(t, created)
	}
	claim := func(space *domain.Credential) *domain.PrivateMemoryErasureOperation {
		claimed, err := repo.ClaimNext(ctx, "forged-skip-worker", time.Hour)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, space.MemorySpaceID, *claimed.SpaceID)
		return claimed
	}
	request(processing)
	processingOperation := claim(processing)
	request(foreign)
	foreignOperation := claim(foreign)
	request(queued)
	queuedOperation, err := repo.ListOperations(ctx, 10, 0)
	require.NoError(t, err)
	var queuedID uuid.UUID
	for _, operation := range queuedOperation {
		if operation.SpaceID != nil && *operation.SpaceID == queued.MemorySpaceID {
			require.Equal(t, domain.PrivateMemoryErasureQueued, operation.Status)
			queuedID = operation.ID
		}
	}
	require.NotEqual(t, uuid.Nil, queuedID)
	_, _, err = repo.PlaceLegalHold(ctx, held.MemorySpaceID, "forged_skip_hold")
	require.NoError(t, err)

	deleteHeldRow := func(tx *gorm.DB, space, operation string) (int64, error) {
		if err := tx.Exec(`SELECT set_config('app.private_erasure_space_id', ?, true), set_config('app.private_erasure_operation_id', ?, true)`, space, operation).Error; err != nil {
			return 0, err
		}
		result := tx.Exec(`DELETE FROM knowledge_ingests WHERE ingest_id = ?`, heldRow)
		return result.RowsAffected, result.Error
	}
	heldSpace := held.MemorySpaceID.String()
	// The DELETE policy admits a system delete only when the space marker
	// names the row's space; those attempts reach the trigger, which must
	// block them. The others are stopped by RLS before the trigger runs.
	for _, attempt := range []struct {
		name, space, operation string
		reachesTrigger         bool
	}{
		{"no markers", "", "", false},
		{"processing operation for another space marker", processing.MemorySpaceID.String(), processingOperation.ID.String(), false},
		{"space marker without operation", heldSpace, "", true},
		{"unknown operation", heldSpace, uuid.NewString(), true},
		{"queued operation", heldSpace, queuedID.String(), true},
		{"another team's processing operation", heldSpace, foreignOperation.ID.String(), true},
	} {
		t.Run("system "+attempt.name, func(t *testing.T) {
			var deleted int64
			err := rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
				var err error
				deleted, err = deleteHeldRow(tx, attempt.space, attempt.operation)
				return err
			})
			if attempt.reachesTrigger {
				require.ErrorContains(t, err, privateHoldBlocksDeletion)
				return
			}
			require.NoError(t, err)
			require.Zero(t, deleted)
		})
	}
	// Team and profile transactions never receive the skip, even with markers
	// naming a real processing operation for the row's space owner team.
	scoped := map[string]func(func(*gorm.DB) error) error{
		"team": func(fn func(*gorm.DB) error) error { return rls.WithTeamTx(ctx, appDB, team.String(), fn) },
		"profile": func(fn func(*gorm.DB) error) error {
			ownerCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: held.MemorySpaceID, Kind: domain.MemorySpacePrivate}})
			return rls.WithTeamProfileTx(ownerCtx, appDB, team.String(), held.ID.String(), fn)
		},
	}
	for name, run := range scoped {
		t.Run(name, func(t *testing.T) {
			var deleted int64
			err := run(func(tx *gorm.DB) error {
				var err error
				deleted, err = deleteHeldRow(tx, heldSpace, processingOperation.ID.String())
				return err
			})
			if err != nil {
				require.ErrorContains(t, err, privateHoldBlocksDeletion)
			}
			require.Zero(t, deleted)
		})
	}
	require.True(t, privateIngestExists(t, adminDB, rls, heldRow), "no forged marker may delete held content")
}

// TestPrivateErasureSameTeamWorkersBothComplete runs two erasures of one team
// on two workers. The second waits for the team lock for longer than the
// erasure lock timeout, which applies only after that lock is held, and both
// complete.
func TestPrivateErasureSameTeamWorkersBothComplete(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "erasure-same-team-workers"))
	owner := createLedgerSSOIdentity(t, adminDB, rls, team)
	credentials := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	first := createOwnedCredential(t, credentials, team, owner, "same-team-first")
	second := createOwnedCredential(t, credentials, team, owner, "same-team-second")
	firstRow := seedPrivateMemoryIngest(t, adminDB, rls, team, first.ID, first.MemorySpaceID, "first private content")
	secondRow := seedPrivateMemoryIngest(t, adminDB, rls, team, second.ID, second.MemorySpaceID, "second private content")
	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	repo.erasureLockTimeout = time.Second

	var claims []*domain.PrivateMemoryErasureOperation
	for index, target := range []*domain.Credential{first, second} {
		_, created, err := repo.RequestControlErasure(ctx, target.MemorySpaceID,
			privacycontract.Hash("same-team", target.ID.String()), privacycontract.Hash("same-team-request", target.ID.String()), "same_team")
		require.NoError(t, err)
		require.True(t, created)
		claim, err := repo.ClaimNext(ctx, fmt.Sprintf("same-team-worker-%d", index), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		claims = append(claims, claim)
	}

	recorder := pausingRecorder(privacycontract.ErasureStepTablePurged)
	defer recorder.release()
	results := make(chan error, 2)
	go func() {
		_, err := repo.ExecuteClaim(ctx, claims[0].ID, claims[0].WorkerID, claims[0].Fence, recorder.observe)
		results <- err
	}()
	awaitSignal(t, recorder.paused, "the first erasure did not start purging")
	secondDone := make(chan error, 1)
	go func() {
		_, err := repo.ExecuteClaim(ctx, claims[1].ID, claims[1].WorkerID, claims[1].Fence, nil)
		secondDone <- err
	}()
	waitForLockWaiters(t, adminDB, []string{"advisory"}, 1)
	time.Sleep(repo.erasureLockTimeout + 500*time.Millisecond)
	select {
	case err := <-secondDone:
		t.Fatalf("the second erasure finished while the first held the team lock: %v", err)
	default:
	}
	recorder.release()
	require.NoError(t, <-results)
	require.NoError(t, <-secondDone)
	for _, claim := range claims {
		operation, err := repo.GetOperation(ctx, claim.ID)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, operation.Status)
	}
	require.False(t, privateIngestExists(t, adminDB, rls, firstRow))
	require.False(t, privateIngestExists(t, adminDB, rls, secondRow))
}

// TestPrivateErasureLockTimeoutUsesAttempt blocks the target's space row with
// FOR KEY SHARE, which the erasure's FOR UPDATE must wait for. The bounded
// wait surfaces as a lock timeout that consumes one attempt under the normal
// retry policy, and the retry completes once the lock is gone.
func TestPrivateErasureLockTimeoutUsesAttempt(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "erasure-lock-timeout"))
	owner := createLedgerSSOIdentity(t, adminDB, rls, team)
	credentials := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, credentials, team, owner, "lock-timeout")
	row := seedPrivateMemoryIngest(t, adminDB, rls, team, target.ID, target.MemorySpaceID, "lock timeout private content")
	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	repo.erasureLockTimeout = time.Second
	_, created, err := repo.RequestControlErasure(ctx, target.MemorySpaceID,
		privacycontract.Hash("lock-timeout", target.ID.String()), privacycontract.Hash("lock-timeout-request", target.ID.String()), "lock_timeout_test")
	require.NoError(t, err)
	require.True(t, created)
	claimedAt := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repo.SetNow(func() time.Time { return claimedAt })
	claim, err := repo.ClaimNext(ctx, "lock-timeout-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, 1, claim.AttemptCount)

	locked := make(chan error, 1)
	release := make(chan struct{})
	blocker := make(chan error, 1)
	go func() {
		blocker <- rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			err := tx.Exec(`SELECT id FROM memory_spaces WHERE id = ? FOR KEY SHARE`, target.MemorySpaceID).Error
			locked <- err
			if err == nil {
				<-release
			}
			return err
		})
	}()
	require.NoError(t, <-locked)
	started := time.Now()
	_, err = repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	elapsed := time.Since(started)
	close(release)
	require.NoError(t, <-blocker)
	require.ErrorIs(t, err, ErrPrivateMemoryLockTimeout)
	require.GreaterOrEqual(t, elapsed, repo.erasureLockTimeout)
	require.Less(t, elapsed, 30*time.Second)
	require.True(t, privateIngestExists(t, adminDB, rls, row))

	require.NoError(t, repo.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "lock_timeout"))
	stored, err := repo.GetOperation(ctx, claim.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureQueued, stored.Status)
	require.Equal(t, 1, stored.AttemptCount)
	require.Equal(t, "lock_timeout", stored.LastErrorCode)
	require.NotNil(t, stored.NextAttemptAt)
	require.Equal(t, claimedAt.Add(privacycontract.RetryDelay(1)), *stored.NextAttemptAt)

	repo.SetNow(func() time.Time { return *stored.NextAttemptAt })
	claim, err = repo.ClaimNext(ctx, "lock-timeout-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, 2, claim.AttemptCount)
	completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	require.False(t, privateIngestExists(t, adminDB, rls, row))
}

// TestPrivateErasureDeletedCountsParity compares deleted_counts with the rows
// the target space held before the erasure, counted from a migration-mode
// transaction that RLS cannot narrow, and with the rows each table_purged
// event reported. Nothing of the target remains afterwards.
func TestPrivateErasureDeletedCountsParity(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	team := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "erasure-deleted-counts"))
	owner := createLedgerSSOIdentity(t, adminDB, rls, team)
	credentials := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, credentials, team, owner, "counts-target")
	other := createOwnedCredential(t, credentials, team, owner, "counts-other")
	targetIngest := seedPrivateMemoryIngest(t, adminDB, rls, team, target.ID, target.MemorySpaceID, "counted private content")
	seedPrivateMemoryIngest(t, adminDB, rls, team, target.ID, target.MemorySpaceID, "second counted private content")
	otherIngest := seedPrivateMemoryIngest(t, adminDB, rls, team, other.ID, other.MemorySpaceID, "other private content")
	seedSessionErasureFixture(t, ctx, adminDB, rls, team, target.ID, target.MemorySpaceID)
	seedPrivateMemoryEvidenceConflict(t, adminDB, rls, team, target, targetIngest)

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	manifest := repo.PreparedManifest()
	countTargetRows := func() map[string]int64 {
		counts := map[string]int64{}
		require.NoError(t, adminDB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT set_config('app.tx_mode', 'migration', true)`).Error; err != nil {
				return err
			}
			for _, table := range manifest {
				var count int64
				if err := tx.Raw(`SELECT count(*) FROM `+pq.QuoteIdentifier(table)+` WHERE space_id = ?`, target.MemorySpaceID).Row().Scan(&count); err != nil {
					return fmt.Errorf("count %s: %w", table, err)
				}
				if count > 0 {
					counts[table] = count
				}
			}
			return nil
		}))
		return counts
	}
	before := countTargetRows()
	require.GreaterOrEqual(t, len(before), 5, "the fixture must populate several manifest tables: %v", before)

	_, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: team, OwnerID: target.ID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("deleted-counts", target.ID.String()),
		RequestHash:          privacycontract.Hash("deleted-counts-request", target.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	claim, err := repo.ClaimNext(ctx, "deleted-counts-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	recorder := &erasureProgressRecorder{}
	completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, recorder.observe)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)

	inManifest := map[string]bool{}
	for _, table := range manifest {
		inManifest[table] = true
	}
	deleted := map[string]int64{}
	for table, count := range completed.DeletedCounts {
		if table == "audit_log" {
			continue
		}
		require.True(t, inManifest[table], "deleted_counts names a table outside the manifest: %s", table)
		if count > 0 {
			deleted[table] = count
		}
	}
	require.Equal(t, before, deleted, "deleted_counts must equal the target's rows before the erasure")
	purged := map[string]int64{}
	for table, rows := range recorder.purgedRows() {
		if rows > 0 {
			purged[table] = rows
		}
	}
	require.Equal(t, deleted, purged, "progress events must report the rows deleted_counts records")
	require.Empty(t, countTargetRows(), "no target rows may remain")
	require.True(t, privateIngestExists(t, adminDB, rls, otherIngest))
}
