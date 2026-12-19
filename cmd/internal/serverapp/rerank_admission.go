package serverapp

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

var errRerankAdmission = errors.New("owned rerank evaluation settings are not authorized")

type rerankSettingsSource interface {
	ReadRerankEvaluationPolicy(context.Context, string, bool) (domain.DecisionRuntimeConfig, error)
}

type rerankSettingsGate struct {
	source     rerankSettingsSource
	dir        string
	profileSHA string
	job        rerankwire.CallScope
	hop        bool

	mu     sync.Mutex
	file   os.FileInfo
	frozen rerankwire.SettingsReceipt
	denied atomic.Bool
}

func newRerankSettingsGate(cfg config.Config, source rerankSettingsSource) *rerankSettingsGate {
	scope := cfg.RecallEvaluationRerankScope
	if scope.JobID == "" {
		return nil
	}
	return &rerankSettingsGate{source: source, dir: rerankwire.SettingsMountPath, profileSHA: cfg.RecallEvaluationBindingSHA256,
		job: scope, hop: scope.Strategy == rerankwire.StrategyDecisionHop}
}

func readRerankSettingsReceipt(dir string) (rerankwire.SettingsReceipt, os.FileInfo, error) {
	var r rerankwire.SettingsReceipt
	mount, err := os.Lstat(dir)
	if err != nil || !mount.IsDir() || mount.Mode().Perm() != 0755 {
		return r, nil, errRerankAdmission
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return r, nil, errRerankAdmission
	}
	defer root.Close()
	before, err := root.Lstat(rerankwire.SettingsReceiptName)
	if err != nil {
		return r, nil, err
	} // A fresh mount is empty until the validated readbacks.
	if !before.Mode().IsRegular() || before.Mode().Perm() != 0444 || before.Size() < 2 || before.Size() > rerankwire.MaxSettingsReceiptBytes {
		return r, nil, errRerankAdmission
	}
	f, err := root.Open(rerankwire.SettingsReceiptName)
	if err != nil {
		return r, nil, errRerankAdmission
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || opened.Mode() != before.Mode() || opened.Size() != before.Size() ||
		jsonstrict.Decode(f, &r, rerankwire.MaxSettingsReceiptBytes) != nil {
		return r, nil, errRerankAdmission
	}
	after, err := root.Lstat(rerankwire.SettingsReceiptName)
	if err != nil || !os.SameFile(after, opened) || after.Mode() != opened.Mode() || after.Size() != opened.Size() {
		return r, nil, errRerankAdmission
	}
	return r, opened, nil
}

func (g *rerankSettingsGate) revision(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.denied.Load() {
		return "", errRerankAdmission
	}
	r, info, err := readRerankSettingsReceipt(g.dir)
	if g.file == nil && errors.Is(err, os.ErrNotExist) {
		// The unarmed startup server cannot enter any Decision transport,
		// but is still allowed to receive the owned Portal configuration.
		return "", errRerankAdmission
	}
	if err != nil || !r.ValidFor(g.profileSHA) || (g.file != nil && (r != g.frozen || !os.SameFile(info, g.file))) {
		g.denied.Store(true)
		return "", errRerankAdmission
	}
	if g.file == nil {
		g.file, g.frozen = info, r
	}
	return g.frozen.SettingsRevision, nil
}

// Missing proof or any observed drift after arming cannot be repaired by a
// later settings write. A new hosted attempt is outside this server's scope.
func (g *rerankSettingsGate) read(ctx context.Context) (domain.DecisionRuntimeConfig, error) {
	var none domain.DecisionRuntimeConfig
	revision, err := g.revision(ctx)
	if err != nil {
		return none, err
	}
	if g.source == nil {
		g.denied.Store(true)
		return none, errRerankAdmission
	}
	fresh, err := g.source.ReadRerankEvaluationPolicy(ctx, revision, g.hop)
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	if err != nil || fresh.Revision != revision {
		g.denied.Store(true)
		return none, errRerankAdmission
	}
	if g.denied.Load() {
		return none, errRerankAdmission
	}
	return fresh, nil
}

type rerankOnlyDecisionProvider struct {
	delegate modelprovider.DecisionProvider
	gate     *rerankSettingsGate
}

func (p rerankOnlyDecisionProvider) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	var none modelprovider.DecisionResult
	if ctx == nil {
		return none, errRerankAdmission
	}
	// No other settings-configured workload (including background tasks)
	// may use this job's credential, before or after it is armed.
	task, ok := rerankwire.TaskFromContext(ctx)
	parent := modelprovider.AdmissionCallbackFromContext(ctx)
	if p.gate == nil || !ok || parent == nil || p.delegate == nil || task.Version != rerankwire.ReceiptVersion {
		return none, errRerankAdmission
	}
	job := p.gate.job
	if task.WorkflowRunID != job.WorkflowRunID || task.RunAttempt != job.RunAttempt || task.JobID != job.JobID ||
		task.Dataset != job.Dataset || task.Strategy != job.Strategy ||
		(task.Phase != rerankwire.PhaseRerank && !(p.gate.hop && task.Phase == rerankwire.PhaseAssessment)) {
		return none, errRerankAdmission
	}
	revision, err := p.gate.revision(ctx)
	if err != nil {
		return none, err
	}
	if revision != task.SettingsRevision || revision != req.SettingsVersion {
		return none, errRerankAdmission
	}
	guard := func(attempt context.Context) error {
		if err := parent(attempt); err != nil {
			return err
		}
		// The existing adapter invokes this immediately before the base HTTP
		// transport. An error here is not a dispatched request or exchange.
		current, err := p.gate.read(attempt)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return errRerankAdmission
		}
		return nil
	}
	return p.delegate.Decide(modelprovider.WithAdmissionCallback(ctx, guard), req)
}
