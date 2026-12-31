//go:build integration

package evalharness

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// Observe the real scoped ledger from the registered PostgreSQL regressions.
func (n *Native) TopicPhaseForTest(ctx context.Context) (*TopicPhase, error) {
	report := newTopicReport(Manifest{})
	if err := n.readBatches(ctx, report, "fixture"); err != nil {
		return nil, err
	}
	return report.phase("fixture"), nil
}

// Exercise the same bounded command and receipt check as the isolated job.
func (n *Native) EmptyTopicPassForTest(ctx context.Context) error {
	report := newTopicReport(Manifest{Condition: "probes"})
	state, err := n.Snapshot(ctx)
	if err != nil {
		return err
	}
	report.recordStatus(state.TopicMaintenance)
	p := probeWorkload{Native: n, report: report}
	return p.emptyPass(ctx)
}

// ProbeStorageForTest exercises the probe queries on a fresh, paused service.
func (n *Native) ProbeStorageForTest(ctx context.Context) error {
	private, err := n.probePrivateScope(ctx, n.Scope.CredentialID)
	if err != nil {
		return err
	}
	if private.SpaceID == n.Scope.SpaceID || private.OwnerID != n.Scope.OwnerID {
		return errors.New("incorrect probe private scope")
	}
	p := probeWorkload{Native: n, private: private, report: newTopicReport(Manifest{Condition: "probes"})}
	const content = "Project Alpha stores durable memory in PostgreSQL."
	shared, err := p.write(ctx, n.Client, "new", "shared", content, false)
	if err != nil {
		return err
	}
	replay, err := p.write(ctx, n.Client, "replay", "shared", content, false)
	if err != nil {
		return err
	}
	if replay != shared {
		return errors.New("replay changed probe partition")
	}
	own, err := p.write(ctx, n.Client, "private", "private", content, false)
	if err != nil {
		return err
	}
	if own.EvidenceID == shared.EvidenceID {
		return errors.New("private evidence reused shared identity")
	}
	p.target, p.definition = shared.EvidenceID, uuid.NewString()
	_, current, err := p.members(ctx)
	if err != nil {
		return err
	}
	if current {
		return errors.New("unknown topic reported as current")
	}
	return nil
}

// The synthetic corpus has no heading worker. Exercise the same scheduler,
// drain and measured proof as the local builder on its isolated database.
func (n *Native) PrepareTopicFixture(ctx context.Context, m Manifest) (TopicProof, error) {
	work, cancel := context.WithDeadline(ctx, m.ModelDeadline)
	defer cancel()
	m.Operation = "prepare-topics"
	report := newTopicReport(m)
	if err := n.configureTopics(work, m, true); err != nil {
		return TopicProof{}, err
	}
	if err := errors.Join(n.resumeAndSettle(work, m, report, "catch_up"), n.drainTopics(work, m)); err != nil {
		return TopicProof{}, err
	}
	return n.MeasureTopicFixture(ctx, m, report.Policy)
}

func (n *Native) MeasureTopicFixture(ctx context.Context, m Manifest, policy string) (TopicProof, error) {
	o, err := n.Snapshot(ctx)
	if err != nil {
		return TopicProof{}, err
	}
	return n.measureTopics(ctx, m, o, false, policy)
}
