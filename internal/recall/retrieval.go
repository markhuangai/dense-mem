package recall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"log/slog"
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
	candidateLimit := recallOverfetchLimit(input.Limit)
	if input.ExpansionEnabled {
		candidateLimit = recallOverfetchLimit(requestedInput.Limit)
	}
	if snapshots, ok := r.repository.(recallcontract.EvidenceSnapshotRepository); ok && (organizedShared || input.ExpansionEnabled) {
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
			return r.finishDecisionEvidence(ctx, requestedInput, result)
		}
		return result, nil
	}
	result, err = r.recallEvidence(ctx, input, contract, candidateLimit)
	if err == nil && decisionEnabled {
		return r.finishDecisionEvidence(ctx, requestedInput, result)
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
	_, fusion := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageFusion)
	candidates := fuseRecallCandidates(batch, "evidence", input.KnownEvidenceIDs)
	var bridges map[string]recallcontract.EvidenceBridge
	if input.ExpansionEnabled && len(candidates) > 0 {
		candidates, bridges, err = r.expandEvidence(ctx, input, contract, batch, candidates)
		if err != nil {
			fusion.Finish(err, 0)
			return nil, err
		}
	}
	fusion.Finish(nil, len(candidates))
	if len(candidates) == 0 {
		r.logRanking(ctx, input, batch, nil, nil, 0)
		return &recallcontract.RecallEvidenceResult{
			TeamID: input.TeamID, SearchState: batch.SearchState, Degradations: organizationDegradation("evidence", batch.OrganizationDegradation), Results: []recallcontract.RecallEvidenceHit{},
		}, nil
	}
	ids := recallCandidateIDs(candidates)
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
	r.logRanking(ctx, input, batch, candidates, results, promoted)
	searchState := batch.SearchState
	for _, hit := range results {
		searchState = domain.CombineSearchProjectionStates(searchState, hit.SearchState)
	}
	if organizationCode == "" {
		organizationCode = batch.OrganizationDegradation
	}
	selection.Finish(nil, len(results))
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

type recallCandidate struct {
	ID             string
	Score          float64
	BestBranchRank int
	SearchState    string
}

func fuseRecallCandidates(batch *recallcontract.RecallCandidateBatch, kind string, knownIDs []string) []recallCandidate {
	known := make(map[string]struct{}, len(knownIDs))
	for _, id := range knownIDs {
		known[id] = struct{}{}
	}
	candidates := map[string]*recallCandidate{}
	for _, branch := range []struct {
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
			candidate.Score += branch.weight / (recallRRFConstant + float64(rank))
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

func (r *Retrieval) logRanking(ctx context.Context, input recallcontract.RecallEvidenceInput, batch *recallcontract.RecallCandidateBatch, candidates []recallCandidate, results []recallcontract.RecallEvidenceHit, promoted int) {
	root, ok := r.logger.(interface{ ContextSlog() *slog.Logger })
	if !ok {
		return
	}
	logger := root.ContextSlog()
	if logger == nil || !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	selected := make([]string, len(results))
	for i, h := range results {
		selected[i] = h.EvidenceID
	}
	logger.DebugContext(ctx, "recall_ranking", "strict", batch.StrictTextCount, "text", len(batch.TextHits), "vector", len(batch.VectorHits), "overlap", input.PreparedText != nil, "promoted", promoted, "returned", len(results))
	body, err := json.Marshal(map[string]any{"query": input.Query, "plan": input.TextPlan, "text": batch.TextHits, "vector": batch.VectorHits, "order": recallCandidateIDs(candidates), "selected": selected, "known": input.KnownEvidenceIDs})
	if err != nil {
		logger.WarnContext(ctx, "diagnostic_body_unavailable", "reason_code", "diagnostic_encoding_failed")
		return
	}
	observability.LogDiagnosticBody(ctx, logger, r.protector, "recall_ranked_candidates", body, modelprovider.MaxProviderDiagnosticBodyBytes, slog.String("team_id", input.TeamID), slog.String("space_id", input.SpaceID), slog.String("diagnostic_capture_id", uuid.NewString()))
}
