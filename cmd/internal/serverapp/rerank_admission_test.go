package serverapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

const admissionRevision = "2026-12-18T06:00:00.123456789Z"

type rerankPolicyStub struct {
	revision   string
	queryCount int
}

func (s *rerankPolicyStub) ReadRerankEvaluationPolicy(ctx context.Context, rev string, _ bool) (domain.DecisionRuntimeConfig, error) {
	s.queryCount++
	if s.revision != rev {
		return domain.DecisionRuntimeConfig{}, errors.New("synthetic drift")
	}
	return domain.DecisionRuntimeConfig{Revision: s.revision}, nil
}

type rerankDecideStub func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error)

func (f rerankDecideStub) Decide(ctx context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	return f(ctx, r)
}

func receiptFixture(t *testing.T, s *rerankSettingsGate, r rerankwire.SettingsReceipt) string {
	t.Helper()
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	f := filepath.Join(s.dir, rerankwire.SettingsReceiptName)
	require.NoError(t, os.WriteFile(f, raw, 0444))
	require.NoError(t, os.Chmod(f, 0444))
	return f
}
func rerankGateFixture(t *testing.T, hop bool) (*rerankSettingsGate, *rerankPolicyStub, rerankwire.SettingsReceipt) {
	t.Helper()
	strategy := rerankwire.StrategyOrdinary
	if hop {
		strategy = rerankwire.StrategyDecisionHop
	}
	db := &rerankPolicyStub{revision: admissionRevision}
	g := newRerankSettingsGate(config.Config{
		RecallEvaluationRerankScope:   rerankwire.CallScope{WorkflowRunID: "42", RunAttempt: 1, JobID: "77", Strategy: strategy, Dataset: "hotpotqa"},
		RecallEvaluationBindingSHA256: strings.Repeat("a", 64)}, db)
	g.dir = t.TempDir()
	require.NoError(t, os.Chmod(g.dir, 0755))
	return g, db, rerankwire.SettingsReceipt{Version: rerankwire.SettingsReceiptVersion, ProfileSHA256: g.profileSHA, SettingsRevision: admissionRevision}
}

func TestRerankHostedAdmissionRejectsUnauthenticatedReceiptAndAnyReplacement(t *testing.T) {
	require.Nil(t, newRerankSettingsGate(config.Config{}, nil))
	g, db, receipt := rerankGateFixture(t, true)
	_, err := g.read(t.Context())
	require.ErrorIs(t, err, errRerankAdmission)
	require.Zero(t, db.queryCount)
	file := receiptFixture(t, g, receipt)
	expected, err := g.read(t.Context())
	require.NoError(t, err)
	require.Equal(t, admissionRevision, expected.Revision)
	// An identical copy at a new inode does not have the armed authority.
	require.NoError(t, os.Rename(file, file+".previous"))
	receiptFixture(t, g, receipt)
	_, err = g.read(t.Context())
	require.ErrorIs(t, err, errRerankAdmission)
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Rename(file+".previous", file))
	_, err = g.read(t.Context())
	require.ErrorIs(t, err, errRerankAdmission)
	require.Equal(t, 1, db.queryCount)

	for _, variant := range []string{"bad profile", "symlink", "writable", "duplicates"} {
		t.Run(variant, func(t *testing.T) {
			g, db, r := rerankGateFixture(t, false)
			switch variant {
			case "bad profile":
				r.ProfileSHA256 = strings.Repeat("b", 64)
				receiptFixture(t, g, r)
			case "symlink":
				f := receiptFixture(t, g, r)
				require.NoError(t, os.Rename(f, f+".alias"))
				require.NoError(t, os.Symlink(f+".alias", f))
			case "writable":
				f := receiptFixture(t, g, r)
				require.NoError(t, os.Chmod(f, 0644))
			case "duplicates":
				const file = rerankwire.SettingsReceiptName
				raw := []byte(`{"version":1,"version":1,"profile_sha256":"` + r.ProfileSHA256 + `","settings_revision":"` + r.SettingsRevision + `"}`)
				f := filepath.Join(g.dir, file)
				require.NoError(t, os.WriteFile(f, raw, 0444))
				require.NoError(t, os.Chmod(f, 0444))
			}
			_, err := g.read(t.Context())
			require.ErrorIs(t, err, errRerankAdmission)
			require.Zero(t, db.queryCount)
		})
	}
}

func TestRerankHostedAdmissionRechecksAfterParentBeforePhysicalDispatch(t *testing.T) {
	g, db, receipt := rerankGateFixture(t, true)
	baseline := t.Context()
	task := rerankwire.Task{LookupScope: rerankwire.LookupScope{CallScope: g.job}, Version: rerankwire.ReceiptVersion, Phase: rerankwire.PhaseAssessment, SettingsRevision: admissionRevision}
	physical, delegated, parentCalls := 0, 0, 0
	p := rerankOnlyDecisionProvider{gate: g, delegate: rerankDecideStub(func(ctx context.Context, _ modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		delegated++
		if err := modelprovider.NotifyAdmission(ctx); err != nil {
			return modelprovider.DecisionResult{}, err
		}
		physical++
		return modelprovider.DecisionResult{}, nil
	})}
	req := modelprovider.DecisionRequest{SettingsVersion: admissionRevision}
	ctx := rerankwire.WithTask(baseline, task)
	ctx = modelprovider.WithAdmissionCallback(ctx, func(context.Context) error { parentCalls++; return nil })
	_, err := p.Decide(ctx, req)
	require.ErrorIs(t, err, errRerankAdmission)
	require.Zero(t, delegated)
	receiptFixture(t, g, receipt)
	_, err = p.Decide(baseline, req)
	require.ErrorIs(t, err, errRerankAdmission)
	require.Zero(t, delegated)
	swapped := task
	swapped.JobID = "999"
	_, err = p.Decide(rerankwire.WithTask(ctx, swapped), req)
	require.ErrorIs(t, err, errRerankAdmission)
	require.Zero(t, delegated)
	_, err = p.Decide(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, physical)
	// The existing SQL/lineage admission callback ran first; even if
	// settings change during it, the real transport never sees this call.
	changed := modelprovider.WithAdmissionCallback(ctx, func(context.Context) error { parentCalls++; db.revision = "2026-12-18T06:00:01Z"; return nil })
	_, err = p.Decide(changed, req)
	require.ErrorIs(t, err, errRerankAdmission)
	require.Equal(t, 2, delegated)
	require.Equal(t, 1, physical)
	db.revision = admissionRevision
	_, err = p.Decide(ctx, req)
	require.ErrorIs(t, err, errRerankAdmission)
	require.Equal(t, 2, parentCalls)
	require.Equal(t, 1, physical)
}
