package postgres

import (
	"context"
	"fmt"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"strings"

	"gorm.io/gorm"
)

// PlanRememberEmbeddings renders the exact document batch for a
// request-owned Remember. It performs reads only; no ingest, evidence,
// semantic, search, or attempt row is written before embedding succeeds.
func (r *Store) PlanRememberEmbeddings(
	ctx context.Context,
	input SynchronousRememberCommitInput,
) (*InlineEmbeddingPlan, error) {
	input = normalizeSynchronousRememberCommitInput(input)
	if err := validateSynchronousRememberCommitInput(input); err != nil {
		return nil, fmt.Errorf("%w: invalid synchronous Remember input: %w", ErrInlineEmbeddingPlanMismatch, err)
	}
	plan := &InlineEmbeddingPlan{Documents: []SearchDocumentForEmbedding{}}
	err := r.withTeamProfileTx(ctx, input.TeamID, input.OwnerProfileID, func(tx *gorm.DB) error {
		contract, err := loadActiveSearchContractInTx(ctx, tx)
		if err != nil {
			return err
		}
		plan.EmbeddingContractID = contract.EmbeddingContractID
		plan.EmbeddingDimensions = contract.EmbeddingDimensions
		plan.EmbeddingModel = contract.EmbeddingModel
		plan.SearchIndexGenerationID = contract.SearchIndexGenerationID
		plan.IndexGeneration = contract.IndexGeneration
		seenHashes := map[string]string{}
		add := func(sourceKind, sourceID, text string) error {
			if sourceKind != "heading" {
				text = strings.TrimSpace(text)
			}
			if text == "" {
				return fmt.Errorf("%w: empty %s document", ErrInlineEmbeddingPlanMismatch, sourceKind)
			}
			hash := storagepostgres.SearchDocumentHash(text)
			if sourceKind == "heading" {
				hash = knowledge.HeadingInputHash(text)
			}
			if previous, exists := seenHashes[hash]; exists {
				if previous != text {
					return fmt.Errorf("%w: rendered bytes differ for same hash", ErrInlineEmbeddingPlanMismatch)
				}
				return nil
			}
			seenHashes[hash] = text
			plan.Documents = append(plan.Documents, SearchDocumentForEmbedding{
				SearchDocumentResult: SearchDocumentResult{
					TeamID: input.TeamID, SearchDocumentID: "plan:" + sourceID,
					OwnerProfileID: input.OwnerProfileID, SourceKind: sourceKind, SourceID: sourceID,
					SourceVersion: 1, ProjectionFormat: defaultProjectionFormat(sourceKind),
					EmbeddingContractID: contract.EmbeddingContractID,
					EmbeddingDimensions: contract.EmbeddingDimensions,
				},
				DocumentText: text, DocumentHash: hash,
			})
			return nil
		}
		for index, evidence := range input.Evidence {
			if rememberEvidenceDuplicateWasPreassessed(input, index) {
				continue
			}
			if err := add("evidence", evidence.FragmentID, evidence.Content); err != nil {
				return err
			}
		}
		blocked := blockedHeadingItems(input)
		reused := make(map[int]bool)
		for _, resolution := range input.DuplicateResolutions {
			reused[resolution.EvidenceIndex] = resolution.Disposition == "reuse"
		}
		// Commit coalesces new exact bodies within a batch. Neither original
		// can supply a unique heading for the resulting shared fragment.
		batch := make(map[string]int)
		for index, evidence := range input.Evidence {
			if key := rememberDuplicateBatchCanonicalKey(evidence); key != "" && !reused[index] {
				batch[key]++
			}
		}
		for index, evidence := range input.Evidence {
			part := evidence.Partition
			if part == nil || reused[index] || blocked[part.SubmittedIndex] || batch[rememberDuplicateBatchCanonicalKey(evidence)] > 1 {
				continue
			}
			heading := input.SubmittedItems[part.SubmittedIndex].Heading
			if rendered, ok := heading.Render(part.Index, evidence.Content); ok {
				if err := add("heading", evidence.FragmentID, rendered); err != nil {
					return err
				}
			}
		}
		if len(plan.Documents) > 256 {
			return fmt.Errorf("%w: more than 256 unique search documents", ErrInlineEmbeddingPlanTooLarge)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("repository: plan Remember embeddings: %w", err)
	}
	return plan, nil
}

func rememberEvidenceDuplicateWasPreassessed(input SynchronousRememberCommitInput, evidenceIndex int) bool {
	for _, resolution := range input.DuplicateResolutions {
		if resolution.EvidenceIndex == evidenceIndex {
			if resolution.Exact {
				return true
			}
			if evidenceIndex < 0 || evidenceIndex >= len(input.Evidence) {
				return false
			}
			return rememberEvidenceRequiresDuplicateAssessment(input.Evidence[evidenceIndex])
		}
	}
	return false
}
