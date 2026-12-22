package evalharness

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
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
func (n *Native) prepareHeadings(ctx context.Context, policy string) (*sql.Conn, *HeadingMeasurement, error) {
	if policy != knowledge.HeadingPolicy {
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
	// Only this verified job can remove the durable gate. Terminating a lost
	// or foreign lock holder alone can never admit background work.
	// This singleton belongs only to the disposable restore. Start its counters
	// and traversal at zero atomically with gate removal. Keep decisions,
	// links and retry history intact, including any exhausted work.
	if _, err = n.DB.ExecContext(ctx, `DROP EVENT TRIGGER eval_heading_install;
 DROP TRIGGER heading_admission ON public.heading_maintenance;
 UPDATE heading_maintenance SET backend=NULL,run_id=NULL,started_at=NULL,finished_at=NULL,
 cursor_team=NULL,cursor_item=NULL,retry_time=NULL,retry_team=NULL,retry_item=NULL,discovered=false,scans=0,inspected=0,assessments=0,
 embedding_batches=0,retries=0,input_tokens=0,output_tokens=0,unknown_usage=0`); err != nil {
		return nil, nil, err
	}
	var nextProgress time.Time
	for {
		var pending, failed int
		tx, err := n.systemTx(ctx)
		if err != nil {
			return nil, nil, err
		}
		err = tx.QueryRowContext(ctx, headingReadinessSQL).Scan(&pending, &failed)
		var progress HeadingMeasurement
		logProgress := n.Client != nil && n.Client.Capture != nil && n.Client.Capture.Logger != nil &&
			(time.Now().After(nextProgress) || pending == 0 || failed > 0)
		if err == nil && logProgress {
			err = tx.QueryRowContext(ctx, `SELECT scans, inspected, assessments, embedding_batches, retries FROM heading_maintenance`).
				Scan(&progress.Scans, &progress.Inspected, &progress.Assessments, &progress.Batches, &progress.Retries)
		}
		tx.Rollback()
		if err != nil {
			return nil, nil, err
		}
		if logProgress {
			capture := n.Client.Capture
			capture.Logger.InfoContext(ctx, "eval_heading_progress", "run_id", capture.RunID,
				"scans", progress.Scans, "inspected", progress.Inspected, "assessments", progress.Assessments,
				"embedding_batches", progress.Batches, "retries", progress.Retries,
				"failed", failed, "ready", pending == 0 && failed == 0)
			nextProgress = time.Now().Add(time.Minute)
		}
		if failed > 0 {
			return nil, nil, errors.New("heading maintenance incomplete")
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
	rows, err := tx.QueryContext(ctx, `SELECT i.source_item_id,i.content,i.content_hash,h.kind,h.heading,h.model,h.status,h.decision_id,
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
	for rows.Next() {
		var item knowledge.HeadingItem
		var part knowledge.HeadingPart
		var status, vector string
		if err = rows.Scan(&item.ID, &item.Original, &item.Hash, &item.Decision.Kind, &item.Decision.Text, &item.Decision.Model, &status, &item.DecisionID,
			&part.Index, &part.Start, &part.End, &part.Body, &part.Reused, &part.CurrentInputHash, &vector); err != nil {
			return nil, err
		}
		if current.ID != item.ID {
			if current.ID != "" {
				if err = current.Validate(); err != nil {
					return nil, err
				}
			}
			current = item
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
			result.Vectors++
			fmt.Fprintln(digest, part.Index, vector)
		} else if vector != "" {
			return nil, errors.New("unexpected heading link")
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = current.Validate(); err != nil {
		return nil, err
	}
	if result.Vectors != total {
		return nil, errors.New("heading vector membership mismatch")
	}
	result.Digest = hex.EncodeToString(digest.Sum(nil))
	if err = tx.QueryRowContext(ctx, `SELECT scans,inspected,assessments,embedding_batches,retries,input_tokens,output_tokens,unknown_usage,
 pg_total_relation_size('remember_headings')+pg_total_relation_size('recall_heading_vectors')
 FROM heading_maintenance WHERE backend IS NULL AND discovered`).Scan(&result.Scans, &result.Inspected, &result.Assessments, &result.Batches, &result.Retries, &result.InputTokens, &result.OutputTokens, &result.UnknownUsage, &result.Storage); err != nil {
		return nil, err
	}
	return result, nil
}
