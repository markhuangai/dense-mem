package evalharness

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

//go:embed prepared_topics.sql
var preparedTopicsSQL string

type TopicProof struct {
	Notice               string `json:"notice_sha256"`
	Version              int    `json:"version"`
	Eligible             int64  `json:"eligible"`
	Assigned             int64  `json:"assigned"`
	Uncategorized        int64  `json:"uncategorized"`
	Failed               int64  `json:"failed,omitempty"`
	PendingConsolidation int64  `json:"pending_consolidation,omitempty"`
	Digest               string `json:"digest"`
	Policy               string `json:"policy_sha256"`
}

func (p TopicProof) valid() bool {
	return p.Version == 1 && p.Failed == 0 && p.PendingConsolidation == 0 &&
		digestPattern.MatchString(p.Notice) && digestPattern.MatchString(p.Digest) && digestPattern.MatchString(p.Policy) &&
		p.Eligible > 0 && p.Uncategorized >= 0 && p.Uncategorized <= p.Eligible/50 && p.Assigned == p.Eligible-p.Uncategorized
}

func (n *Native) measureTopics(ctx context.Context, m Manifest, o NativeObservation, enabled bool, policy string) (TopicProof, error) {
	p := TopicProof{Version: 1}
	notice, err := FileHash(filepath.Join(m.SeedDir, "NOTICE.md"))
	if err != nil || m.PreparedTopics != nil && notice != m.PreparedTopics.Notice {
		return p, errors.New("prepared seed notice missing or changed")
	}
	p.Notice = notice
	var policies []byte
	s := o.TopicMaintenance
	if n.legacyMaintenance || n.preParticipant || s.Enabled != enabled || !s.Paused {
		return p, errors.New("unexpected prepared Topic runtime")
	}
	// Validate the settled data independently of the current scheduler window.
	s.Enabled = true
	pilot := m.SeedImage == hotpotPilot.Seed
	if pilot {
		if !hotpotPilot.accepts(m) || !hotpotPilot.matchesStatus(s) {
			return p, errors.New("HotpotQA pilot work changed")
		}
		p.Version, p.Failed, p.PendingConsolidation = hotpotPilot.Binding.Proof.Version, s.Counts.Failed, s.Work.PendingSeeds
	} else if !settled(s) {
		return p, errors.New("incomplete prepared Topic coverage")
	}
	o.TopicMaintenance.Enabled = false
	if err := NativeReady(o, false, true, m, n.Scope.TeamID); err != nil {
		return p, err
	}
	tx, err := n.systemTx(ctx)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	var valid bool
	if _, err = tx.ExecContext(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return p, err
	}
	err = tx.QueryRowContext(ctx, preparedTopicsSQL, n.Scope.TeamID, n.Scope.SpaceID, n.Scope.Generation).Scan(&p.Eligible, &p.Assigned, &p.Uncategorized, &p.Digest, &policies, &valid)
	if err != nil {
		return p, err
	}
	var stored []*domain.TopicMaintenanceConfig
	if err = json.Unmarshal(policies, &stored); err != nil {
		return p, err
	}
	var history TopicReport
	for _, cfg := range stored {
		if cfg == nil {
			return p, errors.New("missing historical Topic window")
		}
		if cfg.TeamMaxConcurrency == 0 {
			cfg.TeamMaxConcurrency = domain.DefaultTopicTeamConcurrency
		}
		if cfg.TeamConcurrencyOverrides == nil {
			cfg.TeamConcurrencyOverrides = []domain.TopicTeamConcurrencyOverride{}
		}
		if err = history.checkPolicy(topic.MaintenanceStatus{Window: &topic.MaintenanceWindow{Policy: *cfg}}); err != nil {
			return p, err
		}
	}
	p.Policy = history.Policy
	if policy != "" && p.Policy != policy {
		return p, errors.New("historical Topic policy differs from the preparation receipt")
	}
	verified := p.valid()
	if pilot {
		verified = p == hotpotPilot.Binding.Proof
	}
	if !valid || !verified || p.Eligible != s.Counts.Eligible || p.Assigned != s.Counts.Organized || p.Uncategorized != s.Counts.Uncategorized {
		return p, fmt.Errorf("invalid Topic coverage or ledger: eligible=%d assigned=%d uncategorized=%d", p.Eligible, p.Assigned, p.Uncategorized)
	}
	return p, nil
}

func (n *Native) verifyTopicProof(ctx context.Context, m Manifest, o NativeObservation, enabled bool) error {
	p, err := n.measureTopics(ctx, m, o, enabled, "")
	if err != nil {
		return err
	}
	if p != *m.PreparedTopics {
		return errors.New("prepared Topics differ from pinned proof")
	}
	return nil
}

func (n *Native) verifyScoringSeed(ctx context.Context, m Manifest, corpus []CorpusItem) (NativeObservation, error) {
	if m.PreparedTopics == nil {
		_, _, _, o, err := VerifySeed(ctx, m, corpus, n.Client, n)
		return o, err
	}
	_, _, _, o, err := verifySeedContent(ctx, m, corpus, n.Client, n)
	if err == nil {
		err = n.verifyTopicProof(ctx, m, o, m.Condition == topicEnabled)
	}
	return o, err
}

type topicWorkBlocked struct{ work topic.WorkItem }

func (e *topicWorkBlocked) Error() string {
	return fmt.Sprintf("Topic %s failure has no retry within this build: %s", e.work.Stage, e.work.Reason)
}

func (n *Native) logTopicBlock(ctx context.Context, m Manifest, t *TopicReport, phase string, start time.Time, cause error) error {
	fields := map[string]any{
		"build_id": m.SeedBuildID, "run_id": m.RunID, "dataset": m.Dataset, "scope": n.Scope,
		"stage": phase, "elapsed_ms": elapsedMS(start), "state": t.State,
		"cause":    n.Client.Capture.protectError(ctx, cause),
		"action":   "pause and drain this dataset, inspect its private checkpoint before resuming",
		"batch_id": nil, "request_id": nil, "request_id_omission": "no_scoped_batch", "attempts": nil,
	}
	var blocked *topicWorkBlocked
	if errors.As(cause, &blocked) && blocked.work.TeamID == n.Scope.TeamID {
		w := blocked.work
		fields["stage"], fields["batch_id"], fields["maintenance_run_id"], fields["attempts"] = w.Stage, w.BatchID, w.RunID, w.Attempts
		if w.Attempts == nil {
			fields["attempts"] = w.BatchAttempts
		}
		if n.DB != nil && w.BatchID != "" {
			fields["request_id_omission"] = "assessment_lookup_unavailable"
			tx, err := n.systemTx(ctx)
			if err == nil {
				defer tx.Rollback()
				var id string
				participant := w.ID
				if w.Peer != "" && w.Stage == "consolidation" {
					participant += ":" + w.Peer
				}
				if tx.QueryRowContext(ctx, `SELECT a.assessment_id::text FROM topic_maintenance_attempts a JOIN topic_maintenance_batches b USING(batch_id)
 WHERE (b.team_id,b.shared_space_id,b.space_generation,b.batch_id)=($1::uuid,$2::uuid,$3::bigint,$4::uuid)
 AND NOT a.canceled_before_dispatch AND $5=ANY(a.participants) ORDER BY a.admitted_at DESC,a.assessment_id DESC,a.attempt DESC LIMIT 1`, n.Scope.TeamID, n.Scope.SpaceID, n.Scope.Generation, w.BatchID, participant).Scan(&id) == nil {
					fields["request_id"] = id
					delete(fields, "request_id_omission")
				}
			}
		}
	}
	return n.Client.Capture.EmitContext(ctx, "topic_preparation_blocked", fields)
}

func (n *Native) checkTopicFailures(ctx context.Context, s topic.MaintenanceStatus, deadline time.Time) error {
	if s.Counts.Ambiguous > 0 {
		return errors.New("ambiguous Topic assignment")
	}
	if s.Counts.Failed+s.Equivalence.Failed+s.Communities.Failed+s.Work.FailedVectors+s.Work.FailedPairs+s.Work.Delayed == 0 {
		return nil
	}
	for offset := 0; ; offset += 50 {
		var page topic.WorkPage
		if err := n.maintenanceControl(ctx, "GET", fmt.Sprintf("work?state=failed&limit=50&offset=%d", offset), nil, &page); err != nil {
			return err
		}
		for _, w := range page.Items {
			if w.TeamID != n.Scope.TeamID {
				return errors.New("foreign failed Topic work")
			}
			if w.NextAt == nil || !w.NextAt.Before(deadline) {
				return &topicWorkBlocked{work: w}
			}
		}
		if !page.More {
			if s.Counts.Failed+s.Equivalence.Failed > 0 {
				return errors.New("unresolved Topic assignment or equivalence")
			}
			return nil
		}
		if len(page.Items) != 50 {
			return errors.New("incomplete Topic failures page")
		}
	}
}

func (n *Native) drainTopics(ctx context.Context, m Manifest) error {
	// Pausing blocks new attempts. Allow the builder's five-minute verifier
	// timeout plus a minute to reconcile admitted calls and finalize batches.
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Minute)
	defer cancel()
	if err := n.Pause(drain); err != nil {
		return err
	}
	for {
		var status topic.MaintenanceStatus
		if err := n.maintenanceControl(drain, "GET", "status", nil, &status); err != nil {
			return err
		}
		if status.Paused && status.ActiveWork == 0 && status.Usage.UnreconciledAttempts == 0 {
			return n.configureTopics(drain, m, false)
		}
		select {
		case <-drain.Done():
			return drain.Err()
		case <-time.After(time.Second):
		}
	}
}

func (n *Native) PrepareTopics(ctx context.Context, m Manifest, corpus []CorpusItem) error {
	if m.Operation != "prepare-topics" || m.SeedBuildID == "" || m.PreparedTopics != nil {
		return errors.New("verified local Topic preparation required")
	}
	work, cancel := context.WithDeadline(ctx, m.ModelDeadline)
	defer cancel()
	if err := n.ResolveScope(work); err != nil {
		return err
	}
	if n.legacyMaintenance || n.preParticipant || m.ResumeScope != nil && *m.ResumeScope != n.Scope {
		return errors.New("incompatible Topic checkpoint scope")
	}
	lock, headings, err := n.verifyHeadings(work, m)
	if err != nil {
		return err
	}
	defer releaseHeadingLock(lock)
	_, _, _, initial, err := verifySeedContent(work, m, corpus, n.Client, n)
	if err != nil {
		return err
	}

	if m.ResumeScope == nil {
		err = verifySeedCondition(n, m, initial)
	} else {
		err = NativeReady(initial, false, true, m, n.Scope.TeamID)
	}
	if err != nil {
		return err
	}
	report := newTopicReport(m)
	report.recordStatus(initial.TopicMaintenance)
	if err = n.checkTopicFailures(work, initial.TopicMaintenance, m.ModelDeadline); err != nil {
		return errors.Join(err, n.logTopicBlock(work, m, report, "admission", time.Now(), err))
	}
	if m.ResumeScope != nil {
		if err = n.readBatches(work, report, "prior"); err != nil {
			return err
		}
		if err = report.verifyPriorCapture(m.OutputDir); err != nil {
			return err
		}
	}
	n.Client.Capture.Topics = report
	if err = n.configureTopics(work, m, true); err != nil {
		return err
	}
	err = n.resumeAndSettle(work, m, report, "catch_up")
	err = errors.Join(err, n.drainTopics(work, m))
	snapshot, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer stop()
	if ledgerErr := n.readBatches(snapshot, report, "catch_up"); ledgerErr != nil {
		n.Client.Capture.Topics = nil
		return errors.Join(err, ledgerErr)
	}
	if err != nil {
		return err
	}
	if err = headings.verifyFrozen(work, lock); err != nil {
		return err
	}
	_, _, _, final, err := verifySeedContent(work, m, corpus, n.Client, n)
	if err != nil {
		return err
	}
	proof, err := n.measureTopics(work, m, final, false, report.Policy)
	if err != nil {
		return err
	}
	return writeJSON(filepath.Join(m.OutputDir, "topic-preparation.json"), proof)
}

func (t *TopicReport) captureLedger() map[string]string {
	ledger := make(map[string]string, len(t.batches))
	for id, b := range t.batches {
		ledger[id] = b.ledgerHash
	}
	return ledger
}

func topicCaptureFile(dir string) string {
	// This receipt contains batch identifiers and stays outside public output.
	return filepath.Join(dir, "..", "topic-capture.json")
}

func (t *TopicReport) verifyPriorCapture(dir string) error {
	var saved map[string]string
	err := readJSON(topicCaptureFile(dir), &saved)
	if errors.Is(err, fs.ErrNotExist) && len(t.batches) == 0 {
		return nil
	}
	if err != nil || saved == nil || !maps.Equal(saved, t.captureLedger()) {
		return errors.New("missing or changed prior Topic capture, keep admission paused")
	}
	return nil
}

// Verify only this process's exchanges against this process's captured logs.
// Prior checkpoint attempts are frozen and reconciled from the durable ledger.
func (t *TopicReport) VerifyPreparationCapture(dir string) error {
	if t == nil {
		return errors.New("missing Topic capture")
	}
	ledger := t.captureLedger()
	for id, b := range t.batches {
		for _, stage := range t.phase("prior").Stages {
			if stage == b.stage {
				delete(t.batches, id)
				break
			}
		}
	}
	t.finish(&Report{})
	delete(t.Phases, "scoring")
	// The post-drain ledger replaces the last progress count. Keep the
	// measured catch-up duration and exclude work from earlier checkpoints.
	if p := t.Phases["catch_up"]; p != nil {
		p.measure(p.WallMS, p.Items)
	}
	if err := writeJSON(filepath.Join(dir, "topic-usage.json"), t.Phases); err != nil {
		return err
	}
	for _, phase := range t.Phases {
		for _, usage := range phase.Stages {
			if usage.Unmatched+usage.Unreconciled+usage.UnknownBatches > 0 {
				return errors.New("incomplete Topic exchange capture")
			}
		}
	}
	return writeScoreFile(topicCaptureFile(dir), ledger)
}
