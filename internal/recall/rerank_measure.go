package recall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

type preparedDepthKey struct{}
type measuredRerankKey struct{}

var errRerankDepth = errors.New("recall: rerank channel depth mismatch")
var errRerankProof = errors.New("recall: cannot verify the bound rerank observation")

func originalPreparedDepth(ctx context.Context, in rc.RecallEvidenceInput) int {
	if n, ok := ctx.Value(preparedDepthKey{}).(int); ok {
		return n
	}
	if in.PreparedText != nil {
		return in.PreparedText.ReadLimit
	}
	return 0
}

// Single request, sequential Recall branches. No database transaction or candidate
// payload is retained by an alternate look-up or sent to a second provider.
type measuredRerankCall struct {
	scope         wire.CallScope
	settings      domain.DecisionRuntimeConfig
	readSettings  func(context.Context) error
	firstLookupUS int64
	policyLost    atomic.Bool
	spaces        []domain.MemorySpaceAccess
	branches      map[int]map[string]*measuredRerankBranch
}

type measuredRerankBranch struct {
	capture string
	order   wire.OrderReceipt
	recheck func() error
	sealed  bool
}

func measuredRerank(ctx context.Context) *measuredRerankCall {
	m, _ := ctx.Value(measuredRerankKey{}).(*measuredRerankCall)
	return m
}

func (m *measuredRerankCall) lookup(ctx context.Context) wire.LookupScope {
	_, _, round, lookup := hopAttribution(ctx)
	return wire.LookupScope{CallScope: m.scope, Round: round, Lookup: lookup}
}

func measuredBranch(ctx context.Context, space string) *measuredRerankBranch {
	m := measuredRerank(ctx)
	if m == nil {
		return nil
	}
	return m.branches[m.lookup(ctx).Lookup][space]
}

func (s *recallService) beginMeasuredRerank(ctx context.Context, a requestctx.Actor, req RecallRequest, hopEnabled bool) (context.Context, error) {
	// No public or caller-supplied flag enables this protocol; the composition root
	// supplies the already-authorized job binding, independently of the controls.
	b := s.hop.EvaluationRerankScope
	snapshot, enabled := recallDecisions(ctx)
	want := domain.DecisionTasks{RecallReranking: true}
	explicit := domain.DecisionTasks{Deduplication: true, SecurityReview: true, ConflictReview: true, RecallReranking: true, TopicAssignment: true, CommunityPlacement: true}
	cfg := snapshot.settings
	if !enabled || s.hop.ReadEvaluationRerankPolicy == nil || s.hop.ReadEnabled == nil || s.hop.EvaluationExpected == nil || *s.hop.EvaluationExpected != hopEnabled || b.WorkflowRunID == "" || b.RunAttempt != 1 || b.JobID == "" || b.Dataset == "" ||
		(b.Strategy != wire.StrategyOrdinary && b.Strategy != wire.StrategyDecisionHop) || hopEnabled != (b.Strategy == wire.StrategyDecisionHop) ||
		!cfg.Provider.Configured || cfg.Provider.Provider != wire.DecisionProvider || cfg.Provider.Model != wire.DecisionModel ||
		cfg.Provider.MaxInputTokens != wire.DecisionInputTokens || cfg.Provider.MaxQuestionInputTokens != wire.DecisionQuestionTokens ||
		cfg.Stale || cfg.ConfigurationError != "" || cfg.Revision == "" || cfg.Effective != want || cfg.Preferences != want || cfg.Overrides != explicit || cfg.Provider.LongContextEnabled || s.decisions == nil {
		return ctx, errRerankProof
	}
	if !requestctx.AuthenticationVerifiedFromContext(ctx) || a.TeamID == uuid.Nil || a.OwnerID == uuid.Nil || a.CredentialID == nil || *a.CredentialID == uuid.Nil {
		return ctx, requestctx.ErrRecallReadDenied
	}
	spaces := []domain.MemorySpaceAccess{}
	for _, sp := range recallBranches(a) {
		if req.TopicIDs != nil && sp.Kind != domain.MemorySpaceTeamShared {
			continue
		}
		if sp.ID == uuid.Nil || sp.Generation <= 0 {
			return ctx, requestctx.ErrRecallReadDenied
		}
		if err := requestctx.RecheckRecallRead(ctx, sp); err != nil {
			return ctx, err
		}
		spaces = append(spaces, sp)
	}
	if len(spaces) == 0 {
		return ctx, requestctx.ErrRecallReadDenied
	}
	b.CorrelationID = correlation.FromContext(ctx)
	if b.CorrelationID == "" || correlation.IsClientProvided(ctx) && !correlation.IsSafeClientID(b.CorrelationID) {
		return ctx, errRerankProof
	}
	b.TeamID, b.ProfileID, b.CredentialID = a.TeamID.String(), a.OwnerID.String(), a.CredentialID.String()
	b.OperationID, b.RecallID, _, _ = hopAttribution(ctx)
	if !hopEnabled {
		b.OperationID = snapshot.operationID
		b.RecallID = "rec_" + uuid.NewString()
	}
	snapshot.operationID = b.OperationID
	ctx = context.WithValue(ctx, recallDecisionContextKey{}, snapshot)
	scope := observability.ExchangeScopeFromContext(ctx)
	scope.OperationID, scope.TeamID = b.OperationID, b.TeamID
	ctx = observability.WithExchangeScope(ctx, scope)
	observability.EnableRecallHopTiming(ctx) // capture SQL wall intervals for both readers
	m := &measuredRerankCall{scope: b, settings: cfg, spaces: spaces, branches: map[int]map[string]*measuredRerankBranch{}}
	m.readSettings = func(c context.Context) error {
		if err := c.Err(); err != nil {
			return err
		}
		if m.policyLost.Load() {
			return errRerankProof
		}
		r, err := s.hop.ReadEvaluationRerankPolicy(c)
		if c.Err() != nil {
			return c.Err()
		}
		if err != nil || r.Stale || r.ConfigurationError != "" || r.Revision != cfg.Revision || r.Provider != cfg.Provider || r.Effective != cfg.Effective || r.Preferences != cfg.Preferences || r.Overrides != cfg.Overrides {
			m.policyLost.Store(true)
			return errRerankProof
		}
		return nil
	}
	ctx = context.WithValue(ctx, measuredRerankKey{}, m)
	assessment := "off"
	if hopEnabled {
		assessment = "decision"
	}
	receipt := wire.RouteReceipt{CallScope: b, Version: wire.ReceiptVersion, SettingsRevision: cfg.Revision, PolicyRevision: modelprovider.DecisionPolicyRevision, Provider: cfg.Provider.Provider, RequestedModel: cfg.Provider.Model, RecallRerankingEnabled: true, RecallHopEnabled: hopEnabled, AssessmentRoute: assessment, MaxInputTokens: cfg.Provider.MaxInputTokens, MaxQuestionInputTokens: cfg.Provider.MaxQuestionInputTokens, Reason: "provider_enabled"}
	logRerankBody(ctx, s.logger, s.diagnosticProtector, wire.RouteEvent, uuid.NewString(), receipt, b, "")
	return ctx, nil
}

func (m *measuredRerankCall) checkOrdinaryFinal(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, sp := range m.spaces {
		if b := m.branches[0][branchID(sp)]; b != nil && b.recheck != nil {
			if err := b.recheck(); err != nil {
				return err
			}
		} else if err := requestctx.RecheckRecallRead(ctx, sp); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// True physical scans/storage implementation details are not inferred here.
// These are the channel limits actually issued by the repository, including
// whether its in-transaction validation accepted a previous lexical read.
func bindRerankRead(ctx context.Context, input rc.RecallEvidenceInput, sc *search.ActiveSearchContract, depth, selected int, batch *rc.RecallCandidateBatch) error {
	m := measuredRerank(ctx)
	if m == nil {
		return nil
	}
	sp, ok := recallBranchFromContext(ctx)
	if !ok || input.TeamID != m.scope.TeamID || input.SpaceID != branchID(sp) || input.SpaceKind != branchKind(sp) || !slices.Contains(m.spaces, sp) || sc == nil || sc.SearchIndexGenerationID == "" || sc.IndexGeneration <= 0 {
		return errRerankProof
	}
	if batch == nil || batch.ReadLimits == nil || depth != recallOverfetchLimit(input.Limit) || selected != maxRecallResultLimit {
		return errRerankDepth
	}
	reads := *batch.ReadLimits
	prepared := originalPreparedDepth(ctx, input)
	wantLex, wantVec := 0, 0
	if input.Query != "" {
		wantLex = depth
	}
	if len(input.QueryEmbedding) > 0 {
		wantVec = depth
	}
	if reads.LexicalLimit != wantLex || reads.VectorLimit != wantVec || reads.PreparedUsed && (input.PreparedText == nil || input.PreparedText.ReadLimit != prepared || prepared != depth) ||
		prepared != 0 && prepared != depth || len(batch.TextHits) > wantLex || len(batch.VectorHits) > wantVec || batch.StrictTextCount < 0 || batch.StrictTextCount > len(batch.TextHits) {
		return fmt.Errorf("%w: requested %d, channels %d/%d, prepared %d", errRerankDepth, input.Limit, reads.LexicalLimit, reads.VectorLimit, prepared)
	}
	l := m.lookup(ctx)
	if m.branches[l.Lookup] == nil {
		m.branches[l.Lookup] = map[string]*measuredRerankBranch{}
	}
	if m.branches[l.Lookup][input.SpaceID] != nil {
		return errRerankProof
	}
	m.branches[l.Lookup][input.SpaceID] = &measuredRerankBranch{capture: uuid.NewString(), order: wire.OrderReceipt{LookupScope: l, Version: wire.ReceiptVersion, SpaceID: input.SpaceID, SpaceKind: input.SpaceKind, SpaceGeneration: sp.Generation, SettingsRevision: m.settings.Revision,
		FetchReceipt: wire.FetchReceipt{RequestedLimit: input.Limit, CandidateLimit: depth, SelectionLimit: selected, LexicalReadLimit: reads.LexicalLimit, VectorReadLimit: reads.VectorLimit, PreparedReadLimit: prepared, PreparedUsed: reads.PreparedUsed, IndexID: sc.SearchIndexGenerationID, IndexGeneration: int64(sc.IndexGeneration), RankingPolicy: modelprovider.DecisionPolicyRevision},
		Before:       []wire.Candidate{}, After: []string{}, Scores: []wire.GroupScore{}, ExchangeIDs: []string{}, Status: wire.OrderSkipped, Reason: "empty_shortlist"}}
	return nil
}

func (b *measuredRerankBranch) freeze(in rc.RecallEvidenceInput, hits []rc.RecallEvidenceHit) error {
	if len(hits) > b.order.SelectionLimit {
		return errRerankProof
	}
	seen := map[string]bool{}
	for i, h := range hits {
		if h.EvidenceID == "" || seen[h.EvidenceID] || h.Rank != i+1 || h.TeamID != in.TeamID || h.SpaceKind != in.SpaceKind || slices.Contains(in.KnownEvidenceIDs, h.EvidenceID) {
			return errRerankProof
		}
		seen[h.EvidenceID] = true
		name := fmt.Sprintf("evidence_%d", i)
		b.order.Before = append(b.order.Before, wire.Candidate{GroupRef: wire.GroupRef{GroupID: name, QuestionName: name, EvidenceID: h.EvidenceID}, Rank: i + 1, SHA256: hashHopText(h.Context), Truncated: h.ContextTruncated})
		b.order.After = append(b.order.After, h.EvidenceID)
	}
	return nil
}

func (b *measuredRerankBranch) bindGroups(ctx context.Context, groups []modelprovider.DecisionGroup) (context.Context, error) {
	if len(b.order.Before) == 0 || len(groups) != len(b.order.Before) {
		return ctx, errRerankProof
	}
	for i, g := range groups {
		want := b.order.Before[i]
		if g.ID != want.GroupID || g.Reference != want.EvidenceID || len(g.Questions) != 1 || g.Questions[0].Name != want.QuestionName {
			return ctx, errRerankProof
		}
	}
	b.order.TaskID = uuid.NewString()
	task := wire.Task{LookupScope: b.order.LookupScope, Version: wire.ReceiptVersion, SpaceID: b.order.SpaceID, SpaceKind: b.order.SpaceKind, SpaceGeneration: b.order.SpaceGeneration, TaskID: b.order.TaskID, Phase: wire.PhaseRerank, SettingsRevision: b.order.SettingsRevision}
	return wire.WithTask(ctx, task), nil
}

func (b *measuredRerankBranch) withhold(reason string) {
	b.order.Status, b.order.Reason = wire.OrderFailed, reason
	b.order.Before, b.order.After, b.order.Scores = []wire.Candidate{}, []string{}, []wire.GroupScore{}
}

func (b *measuredRerankBranch) recordResult(st modelprovider.DecisionStage, hits []rc.RecallEvidenceHit, failure error) error {
	if len(hits) != len(b.order.Before) {
		return errRerankProof
	}
	if failure != nil {
		b.order.Status, b.order.Reason = wire.OrderDegraded, "optional_provider_failure"
		for i, h := range hits {
			if h.EvidenceID != b.order.Before[i].EvidenceID {
				return errRerankProof
			}
		}
		return nil
	}
	b.order.Status, b.order.Reason = wire.OrderScored, "complete_valid_score_distribution"
	seen := make(map[string]bool, len(hits))
	for _, v := range b.order.Before {
		ans, ok := st.Result.Answers[v.QuestionName]
		if !ok || st.References[v.QuestionName] != v.EvidenceID || ans.Score == nil || ans.Confidence == nil {
			return errRerankProof
		}
		b.order.Scores = append(b.order.Scores, wire.GroupScore{GroupID: v.GroupID, Score: *ans.Score, Probabilities: ans.Probabilities, Confidence: *ans.Confidence})
		seen[v.EvidenceID] = true
	}
	b.order.After = []string{}
	for _, h := range hits {
		if !seen[h.EvidenceID] {
			return errRerankProof
		}
		delete(seen, h.EvidenceID)
		b.order.After = append(b.order.After, h.EvidenceID)
	}
	return nil
}

func (b *measuredRerankBranch) seal(ctx context.Context, r *Retrieval, failure error) {
	if failure != nil && b.order.Status != wire.OrderFailed {
		b.withhold("branch_failed")
	}
	b.sealed = true
	logRerankBody(ctx, r.logger, r.protector, wire.OrderEvent, b.capture, b.order, b.order.CallScope, b.order.SpaceID)
}

func logRerankBody(ctx context.Context, log observability.LogProvider, protector observability.DiagnosticProtector, event, id string, value any, scope wire.CallScope, space string, extra ...slog.Attr) {
	root, ok := log.(interface{ ContextSlog() *slog.Logger })
	if !ok || root.ContextSlog() == nil || !root.ContextSlog().Enabled(ctx, slog.LevelDebug) {
		return
	}
	payload, err := json.Marshal(value)
	if err != nil {
		root.ContextSlog().WarnContext(observability.WithSinkSuppressed(ctx), "diagnostic_body_unavailable", "reason_code", "diagnostic_encoding_failed")
		return
	}
	attrs := []slog.Attr{slog.String("diagnostic_capture_id", id), slog.String("operation_id", scope.OperationID), slog.String("recall_id", scope.RecallID), slog.String("team_id", scope.TeamID)}
	if space != "" {
		attrs = append(attrs, slog.String("space_id", space))
	}
	attrs = append(attrs, extra...)
	observability.LogDiagnosticBody(ctx, root.ContextSlog(), protector, event, payload, modelprovider.MaxProviderDiagnosticBodyBytes, attrs...)
}
