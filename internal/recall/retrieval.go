package recall

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
)

const (
	recallOverfetchMultiple = 6
	recallOverfetchFloor    = 60
	recallRRFConstant       = 60
)

type Retrieval struct {
	repository recallcontract.SearchRepository
	decisions  modelprovider.DecisionProvider
	logger     observability.LogProvider
	protector  observability.DiagnosticProtector
}

func NewRetrieval(repository recallcontract.SearchRepository) *Retrieval {
	return &Retrieval{repository: repository}
}

func (r *Retrieval) RecallEvidence(ctx context.Context, input recallcontract.RecallEvidenceInput) (result *recallcontract.RecallEvidenceResult, err error) {
	ctx, total := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageTotal)
	defer func() {
		items := 0
		if result != nil {
			items = len(result.Results)
		}
		total.Finish(err, items)
	}()
	input = normalizeRecallEvidenceInput(input)
	// Reranking can widen the authorized shortlist without fetching deeper candidate pages.
	candidateLimit := recallOverfetchLimit(input.Limit)
	requestedInput := input
	decisionEnabled := false
	if _, enabled := recallDecisions(ctx); enabled && r != nil && r.decisions != nil {
		input.Limit = maxRecallResultLimit
		decisionEnabled = true
	}
	if err := validateRecallEvidenceInput(input); err != nil {
		return nil, err
	}
	if r == nil || r.repository == nil {
		return nil, errors.New("recall: search repository is required")
	}
	contract, err := r.repository.GetActiveSearchContract(ctx)
	if err != nil {
		return nil, err
	}
	if prepared := input.PreparedContract; prepared != nil && (contract == nil || *contract != *prepared) {
		if contract == nil || !sameRecallEmbeddingContract(prepared, contract) {
			return nil, knowledge.ErrSearchContractMismatch
		}
		input.PreparedText = nil
		input.PreparedContract = nil
	}
	organizedShared := input.OrganizationEnabled && (input.SpaceKind == "" || input.SpaceKind == string(domain.MemorySpaceTeamShared))
	_, hop := ctx.Value(hopTraceKey{}).(hopTrace)
	if snapshots, ok := r.repository.(recallcontract.EvidenceSnapshotRepository); ok && (organizedShared || input.ExpansionEnabled || hop || len(input.QueryEmbedding) > 0) {
		err = snapshots.WithEvidenceSnapshot(ctx, input.TeamID, func(repository recallcontract.SearchRepository) error {
			scoped := *r
			scoped.repository = repository
			result, err = scoped.recallEvidence(ctx, input, contract, candidateLimit)
			return err
		})
		if err != nil {
			return nil, err
		}
		if decisionEnabled {
			return r.finishObservedDecision(ctx, requestedInput, result)
		}
		return result, nil
	}
	result, err = r.recallEvidence(ctx, input, contract, candidateLimit)
	if err == nil && decisionEnabled {
		return r.finishObservedDecision(ctx, requestedInput, result)
	}
	return result, err
}

func sameRecallEmbeddingContract(a, b *searchcontract.ActiveSearchContract) bool {
	return a.EmbeddingContractID == b.EmbeddingContractID &&
		a.EmbeddingProvider == b.EmbeddingProvider && a.EmbeddingModel == b.EmbeddingModel &&
		a.EmbeddingDimensions == b.EmbeddingDimensions && a.DistanceMetric == b.DistanceMetric &&
		a.VectorNormalization == b.VectorNormalization && a.DocumentFormatVersion == b.DocumentFormatVersion &&
		a.QueryFormatVersion == b.QueryFormatVersion
}

func (r *Retrieval) recallEvidence(ctx context.Context, input recallcontract.RecallEvidenceInput, contract *searchcontract.ActiveSearchContract, candidateLimit int) (*recallcontract.RecallEvidenceResult, error) {
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_search"})
	candidateTiming := observability.StartMCPStage(ctx, "candidate_fetch")
	batch, err := r.repository.ReadEvidenceCandidates(ctx, input, contract, candidateLimit)
	candidateTiming.Finish(err)
	if err != nil {
		return nil, fmt.Errorf("recall: search evidence: %w", err)
	}
	rememberHeadingReads(ctx, input, contract, batch)
	if logger, ok := r.logger.(observability.ContextLogProvider); ok && contract != nil {
		for _, hit := range batch.VectorHits {
			logger.LogContext(ctx, slog.LevelDebug, "recall_heading_candidate", observability.String("space_id", input.SpaceID), observability.String("source_id", hit.SourceID), observability.String("heading_version", hit.HeadingVersion), observability.String("strategy", contract.IndexStrategy), observability.LogAttr{Key: "eligible_heading", Value: hit.HeadingVersion != ""})
		}
	}
	_, fusion := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageFusion)
	candidates := fuseRecallCandidates(batch, input)
	fusion.Finish(nil, len(candidates))
	packet := r.rankingPacket(ctx, input, contract, candidateLimit, candidates)
	var bridges map[string]recallcontract.EvidenceBridge
	var ordinary map[string]bool
	trace, hop := ctx.Value(hopTraceKey{}).(hopTrace)
	if hop {
		trace.run.rememberLineage(input.SpaceID, trace.lookup, nil)
	}
	if input.ExpansionEnabled && len(candidates) > 0 {
		if hop {
			ordinary = map[string]bool{}
			for _, c := range candidates {
				ordinary[c.ID] = true
			}
		}
		candidates, bridges, err = r.expandWithPacket(ctx, input, contract, batch, candidates, packet)
		if err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		r.logRanking(ctx, input, batch, packet, nil, nil, nil, 0)
		return &recallcontract.RecallEvidenceResult{
			TeamID: input.TeamID, SearchState: batch.SearchState, Degradations: organizationDegradation("evidence", batch.OrganizationDegradation), Results: []recallcontract.RecallEvidenceHit{},
		}, nil
	}
	ids := recallCandidateIDs(candidates)
	if packet != nil {
		packet.Pool = ids
	}
	hydrationCtx, hydration := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageHydration)
	requestctx.ReportProgress(hydrationCtx, requestctx.ProgressUpdate{Stage: "recall_hydration"})
	hydrated := &recallcontract.EvidenceHydration{}
	if organized, ok := r.repository.(recallcontract.OrganizedSearchRepository); ok && input.OrganizationEnabled {
		hydrated, err = organized.HydrateOrganizedEvidence(hydrationCtx, input, contract, ids)
	} else {
		hydrated.Hits, err = r.repository.HydrateEvidence(hydrationCtx, input, contract, ids)
	}
	hydratedCount := 0
	if hydrated != nil {
		hydratedCount = len(hydrated.Hits)
	}
	hydration.Finish(err, hydratedCount)
	if err != nil {
		return nil, fmt.Errorf("recall: hydrate evidence: %w", err)
	}
	_, selection := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageSelection)
	if len(bridges) > 0 {
		candidates = reserveBridgeResults(candidates, bridges, hydrated, input.KnownEvidenceIDs)
	}
	candidates, promoted := localOrder(candidates, batch, hydrated, input)
	results, conflictSources, organizationCode := selectRecallEvidence(candidates, hydrated, input)
	if hop && ordinary != nil {
		l, e := captureHopLineage(ctx, r.repository, input, contract, ordinary, bridges, results, hydrated.Hits)
		if e != nil {
			selection.Finish(e, 0)
			return nil, e
		}
		trace.run.rememberLineage(input.SpaceID, trace.lookup, l)
	}
	selection.Finish(nil, len(results))
	r.logRanking(ctx, input, batch, packet, hydrated, candidates, results, promoted)
	searchState := foldRecallProjection(batch.SearchState, results)
	if organizationCode == "" {
		organizationCode = batch.OrganizationDegradation
	}
	conflictsCtx, conflictsStage := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageConflicts)
	requestctx.ReportProgress(conflictsCtx, requestctx.ProgressUpdate{Stage: "recall_conflicts"})
	conflicts, err := r.repository.LoadRecallConflicts(conflictsCtx, input, conflictSources)
	count := 0
	if conflicts != nil {
		count = len(conflicts.Evidence)
	}
	conflictsStage.Finish(err, count)
	if err != nil {
		return nil, fmt.Errorf("recall: load conflicts: %w", err)
	}
	return &recallcontract.RecallEvidenceResult{
		TeamID: input.TeamID, SearchState: searchState, Results: results, Degradations: organizationDegradation("evidence", organizationCode),
		EvidenceConflicts: conflicts.Evidence,
	}, nil
}

func foldRecallProjection(state string, hits []recallcontract.RecallEvidenceHit) string {
	for _, hit := range hits {
		state = domain.CombineSearchProjectionStates(state, hit.SearchState)
	}
	return state
}

type recallCandidate struct {
	ID             string
	Score          float64
	BestBranchRank int
	SearchState    string
}

const RelaxedTextWeight = 1.0 / 8

func relaxedVote(vectors []searchcontract.SearchHit, input recallcontract.RecallEvidenceInput) (float64, string) {
	if input.FullRelaxedVote {
		return 1, "historical_control"
	}
	for _, hit := range vectors {
		if hit.SourceKind == "evidence" && hit.SourceID != "" && !slices.Contains(input.KnownEvidenceIDs, hit.SourceID) {
			return RelaxedTextWeight, "usable_vector"
		}
	}
	return 1, "no_usable_vector"
}

func fuseRecallCandidates(batch *recallcontract.RecallCandidateBatch, input recallcontract.RecallEvidenceInput) []recallCandidate {
	weight, _ := relaxedVote(batch.VectorHits, input)
	return fuseWithTail(batch, "evidence", input.KnownEvidenceIDs, weight)
}

func fuseWithTail(batch *recallcontract.RecallCandidateBatch, kind string, knownIDs []string, tail float64) []recallCandidate {
	known := make(map[string]struct{}, len(knownIDs))
	for _, id := range knownIDs {
		known[id] = struct{}{}
	}
	candidates := map[string]*recallCandidate{}
	for channel, branch := range []struct {
		hits   []searchcontract.SearchHit
		weight float64
	}{{batch.TextHits, 1}, {batch.VectorHits, 1}, {batch.ExpansionHits, 0.5}} {
		for index, hit := range branch.hits {
			if hit.SourceKind != kind || hit.SourceID == "" {
				continue
			}
			if _, known := known[hit.SourceID]; known {
				continue
			}
			rank := index + 1
			candidate := candidates[hit.SourceID]
			if candidate == nil {
				candidate = &recallCandidate{ID: hit.SourceID, BestBranchRank: rank, SearchState: hit.SearchState}
				candidates[hit.SourceID] = candidate
			}
			weight := branch.weight
			if channel == 0 && index >= batch.StrictTextCount {
				weight = tail
			}
			candidate.Score += weight / (recallRRFConstant + float64(rank))
			if rank < candidate.BestBranchRank {
				candidate.BestBranchRank = rank
			}
			candidate.SearchState = domain.CombineSearchProjectionStates(candidate.SearchState, hit.SearchState)
		}
	}
	for _, hit := range batch.OrganizationHits {
		if hit.SourceKind != kind || hit.SourceID == "" {
			continue
		}
		if _, excluded := known[hit.SourceID]; excluded {
			continue
		}
		if _, scored := candidates[hit.SourceID]; !scored {
			candidates[hit.SourceID] = &recallCandidate{ID: hit.SourceID, SearchState: hit.SearchState}
		}
	}
	result := make([]recallCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, *candidate)
	}
	sortRecallCandidates(result, kind)
	return result
}

func sortRecallCandidates(result []recallCandidate, kind string) {
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Score != result[j].Score {
			return result[i].Score > result[j].Score
		}
		return result[i].ID < result[j].ID
	})
}

func recallCandidateIDs(candidates []recallCandidate) []string {
	ids := make([]string, len(candidates))
	for i, candidate := range candidates {
		ids[i] = candidate.ID
	}
	return ids
}

func recallOverfetchLimit(limit int) int {
	overfetch := limit * recallOverfetchMultiple
	if overfetch < recallOverfetchFloor {
		overfetch = recallOverfetchFloor
	}
	if overfetch > recallcontract.MaxRecallCandidateCount {
		return recallcontract.MaxRecallCandidateCount
	}
	return overfetch
}

func normalizeRecallEvidenceInput(input recallcontract.RecallEvidenceInput) recallcontract.RecallEvidenceInput {
	input.TeamID = strings.TrimSpace(input.TeamID)
	input.Query = strings.TrimSpace(input.Query)
	input.KnownEvidenceIDs = normalizeRecallRequestIDs(input.KnownEvidenceIDs)
	input.SpaceID = strings.TrimSpace(input.SpaceID)
	input.SpaceKind = strings.TrimSpace(input.SpaceKind)
	if input.SpaceID == "" && input.SpaceKind == "" {
		input.SpaceKind = string(domain.MemorySpaceTeamShared)
	}
	if input.Limit <= 0 {
		input.Limit = defaultRecallResultLimit
	}
	if input.Limit > maxRecallResultLimit {
		input.Limit = maxRecallResultLimit
	}
	return input
}

func validateRecallEvidenceInput(input recallcontract.RecallEvidenceInput) error {
	if _, err := uuid.Parse(input.TeamID); err != nil {
		return fmt.Errorf("team_id is required: %w", err)
	}
	if input.SpaceKind != "" && !domain.MemorySpaceKind(input.SpaceKind).Valid() {
		return errors.New("invalid space_kind")
	}
	if input.SpaceKind != "" && input.SpaceKind != string(domain.MemorySpaceTeamShared) && input.SpaceID == "" {
		return errors.New("private space_id is required")
	}
	if input.SpaceID != "" {
		if _, err := uuid.Parse(input.SpaceID); err != nil {
			return err
		}
	}
	if input.Query == "" && len(input.TopicIDs) == 0 {
		return errors.New("query or topic_ids is required")
	}
	for _, id := range input.KnownEvidenceIDs {
		if _, err := uuid.Parse(id); err != nil {
			return errors.New("known_evidence_ids must contain UUIDs")
		}
	}
	return validateRecallRequest(RecallRequest{Query: input.Query, TopicIDs: input.TopicIDs, MetadataFilter: input.MetadataFilter})
}

func (r *Retrieval) rankingPacket(ctx context.Context, input recallcontract.RecallEvidenceInput, contract *searchcontract.ActiveSearchContract, limit int, fused []recallCandidate) *RankingPacket {
	root, ok := r.logger.(interface{ ContextSlog() *slog.Logger })
	if !ok || root.ContextSlog() == nil || !root.ContextSlog().Enabled(ctx, slog.LevelDebug) {
		return nil
	}
	actor, _ := requestctx.ActorFromContext(ctx)
	branch, _ := recallBranchFromContext(ctx)
	_, decision := recallDecisions(ctx)
	p := &RankingPacket{Capture: uuid.NewString(), Space: input.SpaceID, Generation: branch.Generation, Expected: map[string]int64{}, Limit: input.Limit, CandidateLimit: limit, Query: input.Query, Plan: input.TextPlan, Known: input.KnownEvidenceIDs, SkipRefinement: input.SkipRefinement, LengthFirst: input.LengthFirst, Filtered: len(input.TopicIDs) > 0 || len(input.MetadataFilter) > 0 || input.ValidAt != nil || input.KnownAt != nil, Decision: decision && r.decisions != nil, ExpansionEnabled: input.ExpansionEnabled, OrganizationEnabled: input.OrganizationEnabled, TextRun: input.Query != "", VectorRun: len(input.QueryEmbedding) > 0, OrganizationRun: input.OrganizationEnabled || input.Query == "" && input.TopicIDs != nil, Fused: slices.Clone(fused), Hydrated: map[string]string{}}
	p.HopOperation, _, p.HopRound, p.HopLookup = hopAttribution(ctx)
	for _, b := range recallBranches(actor) {
		p.Expected[branchID(b)] = b.Generation
	}
	if contract != nil {
		p.IndexID = contract.SearchIndexGenerationID
		p.IndexGeneration = contract.IndexGeneration
	}
	return p
}

func (r *Retrieval) logRanking(ctx context.Context, input recallcontract.RecallEvidenceInput, batch *recallcontract.RecallCandidateBatch, p *RankingPacket, hydrated *recallcontract.EvidenceHydration, candidates []recallCandidate, results []recallcontract.RecallEvidenceHit, promoted int) {
	if p == nil {
		return
	}
	logger := r.logger.(interface{ ContextSlog() *slog.Logger }).ContextSlog()
	p.Strict, p.Text, p.Vector, p.Expansion, p.Organization = batch.StrictTextCount, batch.TextHits, batch.VectorHits, batch.ExpansionHits, batch.OrganizationHits
	p.RelaxedWeight, p.WeightReason = relaxedVote(p.Vector, input)
	p.Order = recallCandidateIDs(candidates)
	p.Selected = make([]string, len(results))
	p.Degraded = batch.OrganizationDegradation != ""
	if hydrated != nil {
		p.Groups = hydrated.Groups
		_, suppressed, _ := eligibleEvidenceGroups(hydrated.Groups, hydrated.Hits, p.Known)
		for _, id := range p.Pool {
			if suppressed[id] {
				p.Suppressed = append(p.Suppressed, id)
			}
		}
		p.Degraded = p.Degraded || hydrated.OrganizationDegradation != ""
		for _, id := range p.Pool {
			if h, ok := hydrated.Hits[id]; ok {
				p.Hydrated[id] = fmt.Sprintf("%x", sha256.Sum256([]byte(h.Context)))
			} else {
				p.Omitted = append(p.Omitted, id)
			}
		}
	}
	for i, h := range results {
		p.Selected[i] = h.EvidenceID
		p.Scores = append(p.Scores, h.Score)
	}
	if _, ok := ctx.Value(hopTraceKey{}).(hopTrace); ok {
		p.SearchState = closedHopSearchState(foldRecallProjection(batch.SearchState, results))
		logger = logger.With(appendHopAttrs(ctx)...)
	}
	summary := logger
	if p.HopOperation != "" {
		// "vector" is a retention-sensitive key, even for a scalar. Use
		// explicit count-only names for the protected replay summary.
		summary = summary.With("text_hit_count", len(p.Text), "vector_hit_count", len(p.Vector))
	}
	summary.DebugContext(ctx, "recall_ranking", "strict", p.Strict, "relaxed_weight", p.RelaxedWeight, "weight_reason", p.WeightReason, "text", len(p.Text), "vector", len(p.Vector), "overlap", input.PreparedText != nil, "promoted", promoted, "returned", len(results), "space_id", p.Space, "diagnostic_capture_id", p.Capture, "generation", p.Generation, "index_id", p.IndexID, "index_generation", p.IndexGeneration, "limit", p.Limit, "candidate_limit", p.CandidateLimit, "skip_refinement", p.SkipRefinement)
	body, err := json.Marshal(p)
	if err != nil {
		logger.WarnContext(ctx, "diagnostic_body_unavailable", "reason_code", "diagnostic_encoding_failed")
		return
	}
	attrs := []slog.Attr{slog.String("space_id", p.Space), slog.String("diagnostic_capture_id", p.Capture)}
	if p.HopOperation == "" {
		attrs = append(attrs, slog.String("team_id", input.TeamID))
	}
	observability.LogDiagnosticBody(ctx, logger, r.protector, "recall_ranked_candidates", body, modelprovider.MaxProviderDiagnosticBodyBytes, attrs...)
}

func (r *Retrieval) finishObservedDecision(ctx context.Context, input recallcontract.RecallEvidenceInput, result *recallcontract.RecallEvidenceResult) (*recallcontract.RecallEvidenceResult, error) {
	observed, err := r.finishDecisionEvidence(ctx, input, result)
	if err == nil && len(observed.DecisionStages) > 0 {
		if root, ok := r.logger.(interface{ ContextSlog() *slog.Logger }); ok && root.ContextSlog() != nil && root.ContextSlog().Enabled(ctx, slog.LevelDebug) {
			ids := make([]string, len(observed.Results))
			for i, hit := range observed.Results {
				ids[i] = hit.EvidenceID
			}
			root.ContextSlog().DebugContext(ctx, "recall_decision_order", "space_id", input.SpaceID, "evidence_ids", ids)
		}
	}
	return observed, err
}
