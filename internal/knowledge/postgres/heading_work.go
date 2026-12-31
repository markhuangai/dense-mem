package postgres

import (
	"context"
	"database/sql"
	"errors"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"reflect"
	"time"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

type headingPass struct {
	store *Store
	runID string
	model string
}

// Imported originals must never be submitted to a new provider on the
// strength of an ordinary search rebuild approval.
const headingSources = ` FROM remember_submitted_items i
 JOIN teams t ON t.id=i.team_id AND t.status='active' AND t.deleted_at IS NULL
 JOIN memory_spaces s ON s.team_id=i.team_id AND s.id=i.space_id AND s.generation=i.space_generation
   AND s.lifecycle_state='active' AND NOT s.migration_archive
 JOIN ownership_aliases owner ON owner.team_id=i.team_id AND owner.legacy_owner_id=i.owner_profile_id
 JOIN team_memberships m ON m.team_id=i.team_id AND m.id=owner.membership_id AND m.actor_identity_id=owner.canonical_identity_id
   AND m.status='active' AND NOT m.transfer_access_denied AND m.sso_entitlement_status<>'denied'
 JOIN actor_identities a ON a.id=m.actor_identity_id AND a.active
 LEFT JOIN remember_headings h ON h.team_id=i.team_id AND h.source_item_id=i.source_item_id
 WHERE ((s.kind='private' AND s.owner_membership_id=m.id AND 'read'=ANY(m.maximum_grants))
 OR (s.kind='team_shared' AND 'write'=ANY(m.maximum_grants)))
 AND (m.sso_provider_id IS NULL OR EXISTS(SELECT FROM sso_providers sp WHERE sp.id=m.sso_provider_id AND sp.enabled AND sp.retired_at IS NULL AND m.sso_entitlement_status='active'))
 AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=i.team_id AND f.state<>'aborted'
 AND (f.state<>'active' OR h.local_heading_intake IS NOT TRUE))
 AND EXISTS(SELECT FROM remember_item_partitions p WHERE p.team_id=i.team_id AND p.source_item_id=i.source_item_id AND p.partition_index=1)`

// Seek over the immutable provenance PK first. Only the selected keys may
// run permission, partition and vector checks. Reserve up to five slots for
// due work, always allowing discovery to advance through healthy pages.
const headingPage = `WITH due AS MATERIALIZED (
 SELECT team_id,source_item_id,COALESCE(retry_at,checked_at) AS due_at FROM remember_headings
 WHERE status IN ('pending','failed','excluded') AND attempts<5 AND (status<>'failed' OR retry_at IS NOT NULL) AND COALESCE(retry_at,checked_at)<=now()
 AND (COALESCE(retry_at,checked_at),team_id,source_item_id) > (
 SELECT CASE WHEN retry_team IS NULL THEN '-infinity'::timestamptz ELSE retry_time END,
 COALESCE(retry_team,'00000000-0000-0000-0000-000000000000'::uuid),
 COALESCE(retry_item,'00000000-0000-0000-0000-000000000000'::uuid) FROM heading_maintenance)
 ORDER BY COALESCE(retry_at,checked_at),team_id,source_item_id LIMIT 5
), page AS MATERIALIZED (
 SELECT team_id,source_item_id FROM remember_submitted_items
 WHERE (team_id,source_item_id) > (SELECT COALESCE(cursor_team,'00000000-0000-0000-0000-000000000000'::uuid),
 COALESCE(cursor_item,'00000000-0000-0000-0000-000000000000'::uuid) FROM heading_maintenance)
 ORDER BY team_id,source_item_id LIMIT (SELECT 20-count(*) FROM due)
), selected AS MATERIALIZED (
 SELECT team_id,source_item_id,true AS priority,due_at FROM due
 UNION ALL SELECT team_id,source_item_id,false,NULL FROM page
)
SELECT k.team_id,k.source_item_id AS id,k.priority,COALESCE(q.invalid_decision,false) AS invalid_decision,
 COALESCE(q.status='ready' AND NOT q.invalid_decision AND NOT q.needs_repair,false) AS recheck,
 COALESCE(q.invalid_decision OR q.needs_repair OR (q.status IN ('pending','failed','excluded')
 AND q.attempts<5 AND (q.status<>'failed' OR q.retry_at IS NOT NULL) AND COALESCE(q.retry_at,q.checked_at)<=now()) OR (q.status='ready' AND q.checked_at<now()-interval '1 day'),false) AS due_now
 FROM selected k LEFT JOIN LATERAL (
 SELECT * FROM heading_maintenance_items m WHERE m.team_id=k.team_id AND m.source_item_id=k.source_item_id OFFSET 0
 ) q ON true ORDER BY k.priority DESC,k.due_at,k.team_id,k.source_item_id`

func (r *Store) WithHeadingPass(ctx context.Context, model string, visit func(context.Context, knowledge.HeadingWork, knowledge.HeadingItem) error) (count int, more bool, err error) {
	err = r.db.WithContext(ctx).Connection(func(db *gorm.DB) (result error) {
		var locked bool
		if err := db.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_try_advisory_lock(hashtext('dense-mem.heading.v1'))").Row().Scan(&locked); err != nil || !locked {
			return err
		}
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			var unlocked bool
			err := db.WithContext(release).Raw("SELECT pg_advisory_unlock(hashtext('dense-mem.heading.v1'))").Row().Scan(&unlocked)
			if err != nil || !unlocked {
				result = errors.Join(result, errors.New("heading reservation lost"), err)
				if conn, ok := db.Statement.ConnPool.(*sql.Conn); ok {
					result = errors.Join(result, storage.DiscardAdvisoryLockConnection(conn))
				}
			}
		}()
		pass := &headingPass{store: &Store{db: db, rls: r.rls}, runID: uuid.NewString(), model: model}
		type headingKey struct {
			TeamID, ID               string
			Priority, DueNow         bool
			InvalidDecision, Recheck bool
		}
		var keys []headingKey
		err := pass.store.withSystemTx(ctx, func(tx *gorm.DB) error {
			if err := tx.Exec(`UPDATE heading_maintenance SET run_id=?,backend=pg_backend_pid(),started_at=clock_timestamp(),finished_at=NULL,scans=scans+1,model=?`, pass.runID, model).Error; err != nil {
				return err
			}
			rows, err := tx.Raw(headingPage).Rows()
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var k headingKey
				if err := rows.Scan(&k.TeamID, &k.ID, &k.Priority, &k.InvalidDecision, &k.Recheck, &k.DueNow); err != nil {
					return err
				}
				keys = append(keys, k)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			// Advance past the entire due page even when transfer or permission
			// checks exclude every key. A short page wraps to the oldest retry.
			if len(keys) >= 5 && keys[4].Priority {
				last := keys[4]
				return tx.Exec(`UPDATE heading_maintenance SET (retry_time,retry_team,retry_item)=
                  (SELECT COALESCE(retry_at,checked_at),team_id,source_item_id FROM remember_headings
                   WHERE team_id=? AND source_item_id=?)`, last.TeamID, last.ID).Error
			}
			return tx.Exec("UPDATE heading_maintenance SET retry_time=NULL,retry_team=NULL,retry_item=NULL WHERE retry_time IS NOT NULL").Error
		})
		if err != nil {
			return err
		}
		more = len(keys) == 20 || (len(keys) >= 5 && keys[4].Priority)
		defer func() {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			complete := result == nil && !more
			result = errors.Join(result, pass.store.withSystemTx(end, func(tx *gorm.DB) error {
				return tx.Exec(`UPDATE heading_maintenance SET backend=NULL,finished_at=clock_timestamp(),
 discovered=discovered OR ?,cursor_team=CASE WHEN ? THEN NULL ELSE cursor_team END,
 cursor_item=CASE WHEN ? THEN NULL ELSE cursor_item END WHERE run_id=? AND backend=pg_backend_pid()`, complete, complete, complete, pass.runID).Error
			}))
		}()
		seen := map[[2]string]bool{}
		for _, key := range keys {
			pair := [2]string{key.TeamID, key.ID}
			process := key.DueNow && !seen[pair]
			seen[pair] = true
			err = pass.withTeamAdmission(ctx, key.TeamID, process, func() error {
				item := knowledge.HeadingItem{TeamID: key.TeamID, ID: key.ID, RunID: pass.runID}
				err := pass.store.withSystemTx(ctx, func(tx *gorm.DB) error {
					if !key.Priority {
						if err := tx.Exec(`UPDATE heading_maintenance SET (cursor_team,cursor_item)=
 (SELECT team_id,source_item_id FROM remember_submitted_items WHERE team_id=? AND source_item_id=?),
 inspected=inspected+1 WHERE run_id=? AND backend=pg_backend_pid()`, key.TeamID, key.ID, pass.runID).Error; err != nil {
							return err
						}
					}
					if !process {
						return nil
					}
					if key.InvalidDecision {
						if err := tx.Exec(`DELETE FROM recall_heading_vectors WHERE team_id=? AND source_item_id=?`, item.TeamID, item.ID).Error; err != nil {
							return err
						}
						if err := tx.Exec(`DELETE FROM remember_headings WHERE team_id=? AND source_item_id=? AND (policy_version<>? OR original_hash<>(SELECT content_hash FROM remember_submitted_items WHERE team_id=? AND source_item_id=?))`, item.TeamID, item.ID, knowledge.HeadingPolicy, item.TeamID, item.ID).Error; err != nil {
							return err
						}
					}
					if err := tx.Exec(`INSERT INTO remember_headings(team_id,source_item_id,owner_profile_id,space_id,space_generation,decision_id,original_hash,policy_version,model,kind,heading,status)
 SELECT i.team_id,i.source_item_id,i.owner_profile_id,i.space_id,i.space_generation,gen_random_uuid(),i.content_hash,?,'','undecided','','pending'`+headingSources+`
 AND i.team_id=? AND i.source_item_id=? ON CONFLICT DO NOTHING`, knowledge.HeadingPolicy, item.TeamID, item.ID).Error; err != nil {
						return err
					}
					err := loadHeadingWork(ctx, tx, &item)
					if errors.Is(err, errHeadingIneligible) && item.DecisionID != "" {
						item.Parts = nil
						return tx.Exec(`UPDATE remember_headings SET status='excluded',reason='source_unavailable',checked_at=now(),retry_at=now()+interval '1 day' WHERE team_id=? AND decision_id=?`, item.TeamID, item.DecisionID).Error
					}
					if err != nil {
						return err
					}
					// Keep a healthy published decision visible throughout a periodic
					// check. No provider work or retry reservation is needed.
					if key.Recheck && headingLinksMatch(item) {
						process = false
						return tx.Exec(`UPDATE remember_headings SET checked_at=clock_timestamp()
 WHERE team_id=? AND source_item_id=? AND decision_id=? AND status='ready'`, item.TeamID, item.ID, item.DecisionID).Error
					}
					// Reserve before leaving the transaction. A lost backend cannot
					// record a failure, so the persisted default already backs off.
					// A successful publication clears the reservation atomically.
					reserved := tx.Exec(`UPDATE remember_headings SET status=CASE WHEN attempts<4 THEN 'pending' ELSE 'failed' END,reason='worker_interrupted',attempts=attempts+1,
 checked_at=now(),retry_at=CASE WHEN attempts<4 THEN now()+interval '1 minute'*power(4,attempts) END
 WHERE team_id=? AND source_item_id=? AND decision_id=? AND attempts=? AND attempts<5
 AND EXISTS(SELECT FROM heading_maintenance WHERE run_id=? AND backend=pg_backend_pid() AND finished_at IS NULL)`, item.TeamID, item.ID, item.DecisionID, item.Attempts, pass.runID)
					if reserved.Error != nil {
						return reserved.Error
					}
					if reserved.RowsAffected != 1 {
						return errHeadingIneligible
					}
					item.Attempts++
					return nil
				})
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				if !process {
					return nil
				}
				count++
				if len(item.Parts) < 2 || item.Parts[len(item.Parts)-1].End != len([]rune(item.Original)) {
					return nil
				}
				if err = visit(ctx, pass, item); err != nil {
					// A deadline after dispatch is still an attempt. Use the pinned session
					// and fence before releasing it to another replica.
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					failure := pass.store.withSystemTx(cleanup, func(tx *gorm.DB) error {
						return tx.Exec(`UPDATE remember_headings SET status='failed',reason=?,checked_at=now(),
 retry_at=CASE WHEN attempts<5 AND NOT ? THEN now()+interval '1 minute'*power(4,attempts-1) END
 WHERE team_id=? AND source_item_id=? AND decision_id=? AND attempts=?
 AND EXISTS(SELECT FROM heading_maintenance WHERE run_id=? AND backend=pg_backend_pid() AND finished_at IS NULL)`, knowledge.HeadingFailureReason(err), errors.Is(err, knowledge.ErrHeadingCreditsExhausted), item.TeamID, item.ID, item.DecisionID, item.Attempts, pass.runID).Error
					})
					cancel()
					if failure != nil {
						return errors.Join(err, failure)
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	return
}

// ApprovePause takes the exclusive side of this team lock. Hold the shared
// side on the pinned worker session, without a transaction during provider I/O.
func (p *headingPass) withTeamAdmission(ctx context.Context, team string, due bool, fn func() error) (err error) {
	if !due {
		return fn()
	}
	db := p.store.db
	var held bool
	if err = db.WithContext(ctx).Raw("SELECT pg_try_advisory_lock_shared(hashtextextended(?::text,573))", team).Row().Scan(&held); err != nil {
		if conn, ok := db.Statement.ConnPool.(*sql.Conn); ok {
			return errors.Join(err, storage.DiscardAdvisoryLockConnection(conn))
		}
		return err
	}
	if !held {
		return nil
	}
	defer func() {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var released bool
		unlockErr := db.WithContext(end).Raw("SELECT pg_advisory_unlock_shared(hashtextextended(?::text,573))", team).Row().Scan(&released)
		if unlockErr != nil || !released {
			err = errors.Join(err, errors.New("heading team lease lost"), unlockErr)
			if conn, ok := db.Statement.ConnPool.(*sql.Conn); ok {
				err = errors.Join(err, storage.DiscardAdvisoryLockConnection(conn))
			}
		}
	}()
	return fn()
}

func headingLinksMatch(item knowledge.HeadingItem) bool {
	for _, part := range item.Parts {
		expected := ""
		if text, ok := item.Decision.Render(part.Index, part.Body); ok && !part.Reused {
			expected = knowledge.HeadingInputHash(text)
		}
		if expected != part.CurrentInputHash {
			return false
		}
	}
	return true
}

func loadHeadingWork(ctx context.Context, tx *gorm.DB, item *knowledge.HeadingItem) error {
	// A row lock requires UPDATE visibility. Scope the team lock to the
	// selected key. Immutable originals have no UPDATE policy and are
	// protected from erasure by the space lock and heading foreign key.
	if err := tx.Exec("SELECT set_config('app.current_team_id', ?, true)", item.TeamID).Error; err != nil {
		return err
	}
	var actor requestctx.Actor
	var space domain.MemorySpaceAccess
	err := tx.Raw(`SELECT i.team_id,i.owner_profile_id,m.id,m.actor_identity_id,owner.credential_id,
 COALESCE((SELECT c.key_revision FROM credentials c WHERE c.team_id=i.team_id AND c.id=owner.credential_id),0),
 s.id,s.kind,s.generation,i.owner_profile_id,i.space_id,i.space_generation,i.content,i.content_hash,h.decision_id,
 CASE WHEN h.kind='undecided' THEN '' ELSE h.kind END,h.heading,h.model,h.attempts,i.created_at`+headingSources+`
 AND i.team_id=? AND i.source_item_id=? AND h.original_hash=i.content_hash AND h.policy_version=?
 FOR SHARE OF t,s,m,a`, item.TeamID, item.ID, knowledge.HeadingPolicy).Row().Scan(
		&actor.TeamID, &actor.OwnerID, &actor.MembershipID, &actor.IdentityID, &actor.CredentialID, &actor.KeyRevision,
		&space.ID, &space.Kind, &space.Generation, &item.OwnerID, &item.SpaceID, &item.Generation, &item.Original, &item.Hash, &item.DecisionID, &item.Decision.Kind, &item.Decision.Text, &item.Decision.Model, &item.Attempts, &item.CreatedAt)
	if err != nil {
		return err
	}
	actor.AllowedSpaces = []domain.MemorySpaceAccess{space}
	actor.Grants = []string{"read", "write"}
	if err := storage.AuthorizeMemoryMutationTx(requestctx.WithActor(ctx, actor), tx, item.TeamID, item.OwnerID, item.SpaceID, item.Generation); err != nil {
		if errors.Is(err, domain.ErrMemoryWriteDenied) {
			return errors.Join(errHeadingIneligible, knowledge.ErrHeadingAccess)
		}
		return err
	}
	c, err := loadActiveSearchContractInTx(ctx, tx)
	if err != nil {
		return err
	}
	item.Contract = *c
	return loadHeadingParts(ctx, tx, item)
}

func (p *headingPass) current(ctx context.Context, item knowledge.HeadingItem, fn func(*gorm.DB) error) error {
	return p.store.withSystemTx(ctx, func(tx *gorm.DB) error {
		var active bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM heading_maintenance WHERE run_id=? AND model=? AND backend=pg_backend_pid() AND finished_at IS NULL
 AND EXISTS(SELECT FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory' AND granted AND objsubid=1
 AND classid=(hashtext('dense-mem.heading.v1')::bigint >> 32)::oid AND objid=hashtext('dense-mem.heading.v1')::oid)
 FOR SHARE)`, p.runID, p.model).Row().Scan(&active); err != nil {
			return err
		}
		if !active || item.RunID != p.runID {
			return knowledge.ErrHeadingLeaseLost
		}
		current := knowledge.HeadingItem{TeamID: item.TeamID, ID: item.ID, RunID: p.runID}
		if err := loadHeadingWork(ctx, tx, &current); err != nil {
			// The admission query no longer exposes this original to the worker.
			if errors.Is(err, sql.ErrNoRows) && current.DecisionID == "" {
				return knowledge.ErrHeadingAccess
			}
			return err
		}
		if !reflect.DeepEqual(item, current) {
			return errHeadingIneligible
		}
		return fn(tx)
	})
}
func (p *headingPass) Check(ctx context.Context, item knowledge.HeadingItem) error {
	return p.current(ctx, item, func(*gorm.DB) error { return nil })
}
func (p *headingPass) Checkpoint(ctx context.Context, item knowledge.HeadingItem, h knowledge.Heading) error {
	if h.Model != p.model {
		return errHeadingIneligible
	}
	next := item
	next.Decision = h
	if err := next.Validate(); err != nil {
		return err
	}
	return p.current(ctx, item, func(tx *gorm.DB) error {
		u := tx.Exec(`UPDATE remember_headings SET kind=?,heading=?,model=?,checked_at=now()
 WHERE team_id=? AND source_item_id=? AND decision_id=? AND kind='undecided'`, h.Kind, h.Text, h.Model, item.TeamID, item.ID, item.DecisionID)
		if u.Error != nil {
			return u.Error
		}
		if u.RowsAffected != 1 {
			return errHeadingIneligible
		}
		return nil
	})
}
func (p *headingPass) Publish(ctx context.Context, item knowledge.HeadingItem, embeddings map[string][]float32) error {
	vectors := map[string]string{}
	for hash, embedding := range embeddings {
		literal, err := storage.VectorLiteral(embedding)
		if err != nil {
			return err
		}
		vectors[hash] = literal
	}
	return p.current(ctx, item, func(tx *gorm.DB) error { return saveHeading(ctx, tx, item, vectors, true) })
}

func (p *headingPass) Record(ctx context.Context, u knowledge.HeadingUsage) error {
	return p.store.withSystemTx(ctx, func(tx *gorm.DB) error {
		updated := tx.Exec(`UPDATE heading_maintenance SET assessments=assessments+?,embedding_batches=embedding_batches+?,retries=retries+?,
 input_tokens=input_tokens+?,output_tokens=output_tokens+?,unknown_usage=unknown_usage+?
 WHERE run_id=? AND backend=pg_backend_pid()`, u.Assessments, u.Embeddings, u.Retries, u.Input, u.Output, u.Unknown, p.runID)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return errHeadingIneligible
		}
		return nil
	})
}
