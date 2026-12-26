package evalharness

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

type HeadingMeasurement struct {
	Scans        int64  `json:"scans,omitempty"`
	Inspected    int64  `json:"inspected,omitempty"`
	Assessments  int64  `json:"assessments,omitempty"`
	Batches      int64  `json:"embedding_batches,omitempty"`
	Retries      int64  `json:"retries,omitempty"`
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
	UnknownUsage int64  `json:"unknown_usage,omitempty"`
	Storage      int64  `json:"storage_bytes,omitempty"`
	Contract     string `json:"embedding_contract_sha256,omitempty"`
	Generation   string `json:"search_generation_sha256,omitempty"`
	Policy       string `json:"policy"`
	Titles       int    `json:"titles"`
	Generated    int    `json:"generated"`
	Skipped      int    `json:"skipped"`
	Vectors      int    `json:"vectors"`
	Digest       string `json:"digest"`
}

// HeadingGuardSQL installs only in disposable evaluation databases.
//
//go:embed heading_guard.sql
var HeadingGuardSQL string

//go:embed heading_readiness.sql
var headingReadinessSQL string

const headingGuard = ` FROM pg_locks l JOIN pg_stat_activity a USING(pid)
 WHERE a.datname=current_database() AND a.usename='densemem' AND a.application_name='heading_seed_guard'
 AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND l.locktype='advisory' AND l.granted AND l.objsubid=1
 AND l.classid=(hashtext('dense-mem.heading.v1')::bigint >> 32)::oid AND l.objid=hashtext('dense-mem.heading.v1')::oid`

// A detached bootstrap connection holds admission across service startup.
// Release only the unique verified holder after ordinary seed validation.
func (n *Native) acquireHeadings(ctx context.Context, manifest Manifest) (*sql.Conn, *HeadingMeasurement, error) {
	if manifest.HeadingPolicy != knowledge.HeadingPolicy {
		return nil, nil, errors.New("unsupported heading policy")
	}
	var verified bool
	err := n.DB.QueryRowContext(ctx, `SELECT (SELECT count(*)=1 `+headingGuard+`) AND
 EXISTS(SELECT FROM pg_trigger WHERE tgname='heading_admission' AND tgrelid='public.heading_maintenance'::regclass AND tgenabled='O' AND tgfoid='eval_guard.deny()'::regprocedure)
 AND EXISTS(SELECT FROM pg_trigger WHERE tgname='ordinary_admission' AND tgrelid='public.search_reconciliation_runs'::regclass AND tgenabled='O' AND tgfoid='eval_guard.deny()'::regprocedure)
 AND EXISTS(SELECT FROM pg_roles WHERE rolname='eval_runtime' AND NOT rolsuper AND NOT rolbypassrls AND rolcanlogin)
 AND EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND usename='eval_runtime')
 AND (SELECT count(*)=5 AND bool_and(relrowsecurity AND relforcerowsecurity AND relowner='eval_runtime'::regrole)
 FROM pg_class WHERE relnamespace='public'::regnamespace AND relname IN ('remember_headings','recall_heading_vectors','remember_submitted_items','search_documents','evidence_fragments'))
 AND NOT EXISTS(SELECT FROM remember_submitted_items WHERE team_id<>$1 OR space_id<>$2 OR owner_profile_id<>$3 OR space_generation<>$4)`, n.Scope.TeamID, n.Scope.SpaceID, n.Scope.OwnerID, n.Scope.Generation).Scan(&verified)
	if err != nil || !verified {
		return nil, nil, errors.New("heading admission identity or isolation invalid")
	}
	var released bool
	if err = n.DB.QueryRowContext(ctx, "SELECT pg_terminate_backend(l.pid,5000)"+headingGuard).Scan(&released); err != nil || !released {
		return nil, nil, errors.New("heading admission lost")
	}
	// Consumers keep both durable gates closed. Transferring the session
	// lock must never reset traversal, counters or retry history.
	if manifest.Operation != "backfill-headings" {
		return n.freezeHeadings(ctx)
	}
	// Only this verified job can remove the durable gate. Terminating a lost
	// or foreign lock holder alone can never admit background work.
	// Clear stale session ownership, keeping decisions, links and retry
	// history intact. Resume the last traversal with its cumulative usage.
	admission := `DROP EVENT TRIGGER eval_heading_install;
 DROP TRIGGER heading_admission ON public.heading_maintenance;
 UPDATE heading_maintenance SET backend=NULL,run_id=NULL,started_at=NULL,finished_at=NULL`
	if manifest.ResumeScope == nil {
		admission += `,cursor_team=NULL,cursor_item=NULL,retry_time=NULL,retry_team=NULL,retry_item=NULL,
 discovered=false,scans=0,inspected=0,assessments=0,embedding_batches=0,retries=0,input_tokens=0,output_tokens=0,unknown_usage=0`
	}
	if _, err = n.DB.ExecContext(ctx, admission); err != nil {
		return nil, nil, err
	}
	return n.waitForHeadings(ctx)
}

func (n *Native) headingReadiness(ctx context.Context) (int, string, error) {
	pending, reason, err := n.readHeadingProgress(ctx)
	// pg_locks is live, outside the transaction snapshot. A successful fifth
	// publication may have committed between snapshot acquisition and the
	// lock check. Confirm any apparent interruption against a fresh snapshot.
	if err == nil && reason == "worker_interrupted" {
		return n.readHeadingProgress(ctx)
	}
	return pending, reason, err
}

func (n *Native) readHeadingProgress(ctx context.Context) (int, string, error) {
	tx, err := n.systemTx(ctx)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	var pending int
	var reason string
	err = tx.QueryRowContext(ctx, headingReadinessSQL).Scan(&pending, &reason)
	return pending, reason, err
}

func (n *Native) waitForHeadings(ctx context.Context) (*sql.Conn, *HeadingMeasurement, error) {
	var nextProgress time.Time
	for {
		pending, reason, err := n.headingReadiness(ctx)
		if err != nil {
			return nil, nil, err
		}
		var progress HeadingMeasurement
		logProgress := n.Client != nil && n.Client.Capture != nil && n.Client.Capture.Logger != nil &&
			(time.Now().After(nextProgress) || pending == 0 || reason != "")
		if logProgress {
			tx, err := n.systemTx(ctx)
			if err != nil {
				return nil, nil, err
			}
			err = tx.QueryRowContext(ctx, `SELECT scans, inspected, assessments, embedding_batches, retries FROM heading_maintenance`).
				Scan(&progress.Scans, &progress.Inspected, &progress.Assessments, &progress.Batches, &progress.Retries)
			tx.Rollback()
			if err != nil {
				return nil, nil, err
			}
			capture := n.Client.Capture
			capture.Logger.InfoContext(ctx, "eval_heading_progress", "run_id", capture.RunID,
				"scans", progress.Scans, "inspected", progress.Inspected, "assessments", progress.Assessments,
				"embedding_batches", progress.Batches, "retries", progress.Retries,
				"pending", pending, "failed", reason != "", "failure_reason", reason, "ready", pending == 0 && reason == "")
			nextProgress = time.Now().Add(time.Minute)
		}
		if reason != "" {
			return nil, nil, fmt.Errorf("heading maintenance stopped: %s", reason)
		}
		if pending == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return n.freezeHeadings(ctx)
}

func (n *Native) freezeHeadings(ctx context.Context) (*sql.Conn, *HeadingMeasurement, error) {
	lock, err := n.DB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, err = lock.ExecContext(ctx, "SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))"); err != nil {
		lock.Close()
		return nil, nil, err
	}
	measured, err := MeasureFrozenHeadings(ctx, lock)
	if err != nil {
		releaseHeadingLock(lock)
		return nil, nil, err
	}
	return lock, measured, nil
}

func releaseHeadingLock(lock *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = lock.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtext('dense-mem.heading.v1'))")
	lock.Close()
}

// MeasureFrozenHeadings streams exact spans, decisions and vector digests in source order. No raw
// passage, title, database identifier or vector is included in the report.
func MeasureFrozenHeadings(ctx context.Context, lock *sql.Conn) (*HeadingMeasurement, error) {
	tx, err := lock.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT set_config('app.tx_mode','system',true)"); err != nil {
		return nil, err
	}
	var held bool
	var total int
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND granted AND pid=pg_backend_pid()
 AND objsubid=1 AND classid=(hashtext('dense-mem.heading.v1')::bigint >> 32)::oid AND objid=hashtext('dense-mem.heading.v1')::oid),
 (SELECT count(*) FROM recall_heading_vectors)`).Scan(&held, &total); err != nil || !held || total == 0 {
		return nil, errors.New("no frozen heading coverage")
	}
	rows, err := tx.QueryContext(ctx, `SELECT i.source_item_id,i.content,i.content_hash,h.kind,h.heading,h.model,h.status,h.decision_id,h.vector_count,
 p.partition_index,p.span_start,p.span_end,o.content,
 o.occurrence_id<>o.canonical_fragment_id OR EXISTS(SELECT FROM evidence_occurrences x WHERE x.team_id=o.team_id AND x.canonical_fragment_id=o.canonical_fragment_id AND x.occurrence_id<>o.occurrence_id),
 COALESCE(v.input_hash,''),COALESCE(encode(sha256(convert_to(to_jsonb(v)::text,'UTF8')),'hex'),'')
 FROM remember_submitted_items i JOIN remember_item_partitions p USING(team_id,source_item_id)
 JOIN evidence_occurrences o ON o.team_id=p.team_id AND o.occurrence_id=p.occurrence_id
 LEFT JOIN remember_headings h ON h.team_id=i.team_id AND h.source_item_id=i.source_item_id AND h.policy_version=$1 AND h.original_hash=i.content_hash
 LEFT JOIN search_documents d ON d.team_id=o.team_id AND d.source_id=o.canonical_fragment_id AND d.source_kind='evidence' AND d.search_state='current'
 AND d.embedding_contract_id=(SELECT embedding_contract_id FROM search_index_generations WHERE activation_state='active')
 LEFT JOIN recall_heading_vectors v ON v.team_id=h.team_id AND v.source_item_id=h.source_item_id AND v.decision_id=h.decision_id
 AND v.partition_index=p.partition_index AND v.occurrence_id=o.occurrence_id AND v.fragment_id=o.canonical_fragment_id
 AND v.document_version=d.document_version AND v.document_hash=d.document_hash AND v.embedding_dimensions=d.embedding_dimensions
 AND v.embedding_contract_id=d.embedding_contract_id AND v.search_index_generation_id=(SELECT search_index_generation_id FROM search_index_generations WHERE activation_state='active')
 WHERE EXISTS(SELECT FROM remember_item_partitions later WHERE later.team_id=i.team_id AND later.source_item_id=i.source_item_id AND later.partition_index=1)
 ORDER BY i.team_id,i.source_item_id,p.partition_index`, knowledge.HeadingPolicy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &HeadingMeasurement{Policy: knowledge.HeadingPolicy}
	digest := sha256.New()
	var current knowledge.HeadingItem
	var expectedLinks, seenLinks int
	validate := func() error {
		if expectedLinks != seenLinks {
			return errors.New("heading decision vector count mismatch")
		}
		return current.Validate()
	}
	for rows.Next() {
		var item knowledge.HeadingItem
		var part knowledge.HeadingPart
		var status, vector string
		var links int
		if err = rows.Scan(&item.ID, &item.Original, &item.Hash, &item.Decision.Kind, &item.Decision.Text, &item.Decision.Model, &status, &item.DecisionID, &links,
			&part.Index, &part.Start, &part.End, &part.Body, &part.Reused, &part.CurrentInputHash, &vector); err != nil {
			return nil, err
		}
		if current.ID != item.ID {
			if current.ID != "" {
				if err = validate(); err != nil {
					return nil, err
				}
			}
			current = item
			expectedLinks, seenLinks = links, 0
			if (status != "ready" && status != "skipped") || (status == "skipped") != (item.Decision.Kind == knowledge.HeadingSkip) {
				return nil, errors.New("unfinished heading decision")
			}
			switch item.Decision.Kind {
			case knowledge.HeadingTitle:
				result.Titles++
			case knowledge.HeadingGenerated:
				result.Generated++
			case knowledge.HeadingSkip:
				result.Skipped++
			}
			fmt.Fprintf(digest, "%q %q %q %q\n", item.ID, item.Hash, item.DecisionID, item.Decision)
		}
		current.Parts = append(current.Parts, part)
		text, needed := item.Decision.Render(part.Index, part.Body)
		if needed && !part.Reused {
			if part.CurrentInputHash != knowledge.HeadingInputHash(text) || vector == "" {
				return nil, errors.New("stale or missing heading link")
			}
			seenLinks++
			result.Vectors++
			fmt.Fprintln(digest, part.Index, vector)
		} else if vector != "" {
			return nil, errors.New("unexpected heading link")
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = validate(); err != nil {
		return nil, err
	}
	if result.Vectors != total {
		return nil, errors.New("heading vector membership mismatch")
	}
	var contract, generation string
	if err = tx.QueryRowContext(ctx, "SELECT embedding_contract_id,search_index_generation_id FROM search_index_generations WHERE activation_state='active'").Scan(&contract, &generation); err != nil {
		return nil, err
	}
	result.Contract, result.Generation = bytesHash([]byte(contract)), bytesHash([]byte(generation))
	result.Digest = hex.EncodeToString(digest.Sum(nil))
	if err = tx.QueryRowContext(ctx, `SELECT scans,inspected,assessments,embedding_batches,retries,input_tokens,output_tokens,unknown_usage,
 pg_total_relation_size('remember_headings')+pg_total_relation_size('recall_heading_vectors')
 FROM heading_maintenance WHERE backend IS NULL AND discovered`).Scan(&result.Scans, &result.Inspected, &result.Assessments, &result.Batches, &result.Retries, &result.InputTokens, &result.OutputTokens, &result.UnknownUsage, &result.Storage); err != nil {
		return nil, err
	}
	return result, nil
}

// Keep the import frozen until the server exits. A maintenance pass between
// measurement and pg_dump could otherwise leave an active PID in the archive.
func (n *Native) finishFreshHeadings(ctx context.Context, outputDir string) error {
	if n.StopRuntime == nil {
		return errors.New("seed export requires a verified server shutdown")
	}
	lock, measured, err := n.waitForHeadings(ctx)
	if err != nil {
		return err
	}
	defer releaseHeadingLock(lock)
	if err = n.StopRuntime(ctx, false); err != nil {
		return err
	}
	if err = measured.verifyFrozen(ctx, lock); err != nil {
		return err
	}
	return writeJSON(filepath.Join(outputDir, "heading-preparation.json"), measured)
}

func (h HeadingMeasurement) verifyFrozen(ctx context.Context, lock *sql.Conn) error {
	observed, err := MeasureFrozenHeadings(ctx, lock)
	if err != nil {
		return err
	}
	if observed.Proof() != h.Proof() || observed.Scans != h.Scans {
		return errors.New("frozen heading membership changed")
	}
	return nil
}

// Proof excludes per-cluster storage and cumulative maintenance counters.
// Only the preparation receipt should report historical provider charges.
func (h HeadingMeasurement) Proof() HeadingMeasurement {
	return HeadingMeasurement{Policy: h.Policy, Titles: h.Titles, Generated: h.Generated, Skipped: h.Skipped,
		Vectors: h.Vectors, Digest: h.Digest, Contract: h.Contract, Generation: h.Generation}
}

func (n *Native) verifyHeadings(ctx context.Context, manifest Manifest) (*sql.Conn, *HeadingMeasurement, error) {
	if manifest.ExpectedHeadings == nil {
		return nil, nil, errors.New("missing prepared headings, rebuild the selected seed")
	}
	lock, observed, err := n.acquireHeadings(ctx, manifest)
	if err != nil {
		return nil, nil, err
	}
	if observed.Proof() != *manifest.ExpectedHeadings {
		releaseHeadingLock(lock)
		return nil, nil, errors.New("frozen headings differ from pinned seed proof")
	}
	return lock, observed, nil
}

// SeedHeadings runs after ordinary seed verification. Only a local builder
// may open the heading gate. Keep the lock through the second ordinary check.
func (n *Native) SeedHeadings(ctx context.Context, manifest Manifest, corpus []CorpusItem) error {
	work, cancel := context.WithDeadline(ctx, manifest.ModelDeadline)
	defer cancel()
	if _, _, _, _, err := VerifySeed(work, manifest, corpus, n.Client, n); err != nil {
		return err
	}
	if manifest.HeadingPolicy == "" {
		return nil
	}
	if manifest.Operation == "verify-seed" {
		lock, _, err := n.verifyHeadings(work, manifest)
		if err == nil {
			releaseHeadingLock(lock)
		}
		return err
	}
	if manifest.Operation != "backfill-headings" || manifest.SeedBuildID == "" {
		return errors.New("local heading preparation required")
	}
	if manifest.ResumeScope != nil && *manifest.ResumeScope != n.Scope {
		return errors.New("checkpoint database scope differs from the pinned parent")
	}
	lock, measured, err := n.acquireHeadings(work, manifest)
	if err != nil {
		return err
	}
	defer releaseHeadingLock(lock)
	if _, _, _, _, err = VerifySeed(work, manifest, corpus, n.Client, n); err != nil {
		return err
	}
	// Hand off to the durable trigger until the builder stops the server.
	if _, err = lock.ExecContext(work, `CREATE TRIGGER heading_admission BEFORE UPDATE ON public.heading_maintenance
 FOR EACH STATEMENT EXECUTE FUNCTION eval_guard.deny()`); err != nil {
		return err
	}
	return writeJSON(filepath.Join(manifest.OutputDir, "heading-preparation.json"), measured)
}
