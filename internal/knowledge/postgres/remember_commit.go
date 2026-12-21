package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// SynchronousRememberCommitResult is the terminal, replayable result produced by
// the one request-owned Remember transaction. PublicResult is already safe to
// persist and replay; callers must not reconstruct it from placement rows.
type SynchronousRememberCommitResult = knowledgecontract.SynchronousRememberCommitResult

type rememberCommitStageError struct {
	stage string
	err   error
}

func (e *rememberCommitStageError) Error() string {
	return fmt.Sprintf("repository: commit Remember at %s: %v", e.stage, e.err)
}

func (e *rememberCommitStageError) Unwrap() error { return e.err }

func RememberCommitFailureStage(err error) string {
	var staged *rememberCommitStageError
	if errors.As(err, &staged) {
		return staged.stage
	}
	return ""
}

// CommitRememberWithEmbeddings persists one accepted Remember after
// provider work has completed. No knowledge-ingest, evidence, placement, or
// attempt row exists before this transaction starts.
func (r *Store) CommitRememberWithEmbeddings(
	ctx context.Context,
	input SynchronousRememberCommitInput,
	embeddings []InlineEmbeddingResult,
) (*SynchronousRememberCommitResult, error) {
	input = normalizeSynchronousRememberCommitInput(input)
	if err := validateSynchronousRememberCommitInput(input); err != nil {
		return nil, err
	}
	if input.AssessmentID == "" || len(input.AssessmentJSON) == 0 {
		return nil, errors.New("remember assessment response is required for an accepted commit")
	}
	if err := validateRememberEmbeddingContractFence(embeddings); err != nil {
		return nil, err
	}
	var result *SynchronousRememberCommitResult
	stage := "transaction_setup"
	err := r.withTeamProfileTx(ctx, input.TeamID, input.OwnerProfileID, func(tx *gorm.DB) error {
		var err error
		result, err = r.commitRememberInTx(ctx, tx, input, embeddings)
		stage = "transaction_commit"
		return err
	})
	if err != nil {
		var staged *rememberCommitStageError
		if !errors.As(err, &staged) {
			err = &rememberCommitStageError{stage: stage, err: err}
		}
	}
	return result, err
}

func (r *Store) CommitEvidenceTx(ctx context.Context, tx *gorm.DB, input SynchronousRememberCommitInput, inline []InlineEmbeddingResult) (*SynchronousRememberCommitResult, error) {
	return r.commitRememberInTx(ctx, tx, input, inline)
}

func (r *Store) commitRememberInTx(ctx context.Context, tx *gorm.DB, input SynchronousRememberCommitInput, embeddings []InlineEmbeddingResult) (*SynchronousRememberCommitResult, error) {
	input = normalizeSynchronousRememberCommitInput(input)
	if err := validateSynchronousRememberCommitInput(input); err != nil {
		return nil, err
	}
	if input.AssessmentID == "" || len(input.AssessmentJSON) == 0 {
		return nil, errors.New("remember assessment response is required for an accepted commit")
	}
	if err := validateRememberEmbeddingContractFence(embeddings); err != nil {
		return nil, err
	}
	ctx = WithInlineEmbeddingResults(ctx, embeddings)
	result := &SynchronousRememberCommitResult{IngestID: input.IngestID, AssessmentID: input.AssessmentID, Outcome: "completed"}
	stage := "transaction_setup"
	run := func() error {
		stage = "memory_authorization"
		if err := storagepostgres.AuthorizeMemoryMutationTx(ctx, tx, input.TeamID, input.OwnerProfileID, input.SpaceID, input.SpaceGeneration); err != nil {
			return err
		}
		if err := storagepostgres.CheckPrivateMemoryRetryTx(ctx, tx, input.TeamID, input.OwnerProfileID, "remember", input.IdempotencyKey); err != nil {
			return err
		}

		stage = "idempotency_fence"
		if err := lockRememberIdempotencyKeyInTx(ctx, tx, input.TeamID, input.OwnerProfileID, input.IdempotencyKey); err != nil {
			return err
		}
		if err := validateRememberFailureRetryInTx(ctx, tx, input.TeamID, input.OwnerProfileID, input.IdempotencyKey, input.RequestHash); err != nil && !errors.Is(err, ErrRememberReplay) {
			return err
		}
		if replay, err := loadRememberAttemptInTx(ctx, tx, input); err != nil {
			return err
		} else if replay != nil {
			body, err := json.Marshal(replay.PublicResult)
			if err != nil {
				return err
			}
			result.Receipt = new(knowledgecontract.RememberReceipt)
			if err := json.Unmarshal(body, result.Receipt); err != nil {
				return err
			}
			result.Outcome = replay.Outcome
			return ErrRememberReplay
		}
		stage = "duplicate_fence"
		if err := lockRememberDuplicateKeysInTx(ctx, tx, input); err != nil {
			return err
		}
		stage = "embedding_contract_fence"
		contract, err := loadActiveSearchContractInTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := validateRememberEmbeddingContractAgainstActive(embeddings, contract); err != nil {
			return err
		}
		stage = "embeddings"
		vectors, err := inlineEmbeddingVectorsByHash(embeddings, contract.EmbeddingDimensions)
		if err != nil {
			return err
		}
		ctx = withInlineEmbeddingVectors(ctx, vectors)
		stage = "ingest"
		createInput := rememberCreateIngestInput(input)
		if err := validateCreateIngestInput(createInput); err != nil {
			return err
		}
		created, err := insertRememberKnowledgeIngest(ctx, tx, createInput)
		if err != nil {
			return err
		}
		if !created {
			return ErrRememberReplay
		}
		stage = "evidence"
		sources := make(map[string]SourceRevisionResult, len(input.Evidence))
		sourcesByIndex := make(map[int]*SourceRevisionResult, len(input.Evidence))
		for index, item := range createInput.Evidence {
			var source *SourceRevisionResult
			if item.SourceKey != "" {
				advanced, err := advanceSourceRevisionInTx(ctx, tx, AdvanceSourceRevisionInput{
					TeamID: input.TeamID, OwnerProfileID: input.OwnerProfileID, IngestID: input.IngestID,
					SpaceID: input.SpaceID, SpaceGeneration: input.SpaceGeneration,
					SourceKey: item.SourceKey, SourceKind: sourceKindForEvidence(item.SourceType), Authority: item.Authority,
					RevisionToken: item.SourceRevisionToken, ExpectedPreviousRevisionToken: item.ExpectedPreviousRevisionToken,
					ContentHash: item.SourceRevisionContentHash, Envelope: item.SourceRevisionEnvelope,
				}, sources)
				if err != nil {
					if errors.Is(err, ErrSourceRevisionConflict) {
						submittedIndex := index
						if item.Partition != nil {
							submittedIndex = item.Partition.SubmittedIndex
						}
						return &knowledgecontract.RememberSourceRevisionConflictError{EvidenceIndex: submittedIndex, Cause: err}
					}
					return err
				}
				source = advanced
			}
			if source != nil {
				copySource := *source
				sourcesByIndex[index] = &copySource
			}
		}
		evidence, err := resolveRememberEvidenceInTx(ctx, tx, input, createInput, contract, sourcesByIndex)
		if err != nil {
			return err
		}
		stage = "partition_provenance"
		if err := insertRememberPartitions(ctx, tx, input, evidence); err != nil {
			return err
		}
		for index, item := range createInput.Evidence {
			if item.InitialEvent == nil {
				continue
			}
			eventInput := SecurityEventInput{
				TeamID: input.TeamID, OwnerProfileID: input.OwnerProfileID, IngestID: input.IngestID,
				FragmentID: evidence[index].FragmentID, OccurrenceID: evidence[index].OccurrenceID,
				EvidenceOwnerProfileID: evidence[index].CanonicalOwnerID,
				SecurityEventDraft:     *item.InitialEvent,
			}
			if _, err := insertSecurityEvent(ctx, tx, eventInput); err != nil {
				return err
			}
			if item.InitialEvent.Decision == "quarantine" {
				if err := insertEvidenceQuarantine(ctx, tx, createInput, input.IngestID, evidence[index].FragmentID, item.InitialEvent.Reason); err != nil {
					return err
				}
			}
		}
		if err := validateRememberSubmissionSupersessionTargets(ctx, tx, createInput, input.IngestID); err != nil {
			return err
		}
		if err := applyEvidenceSupersessions(ctx, tx, createInput, input.IngestID, evidence); err != nil {
			return err
		}
		stage = "known_evidence_fence"
		if err := reauthorizeSubmissionKnownEvidence(ctx, tx, input.Commit); err != nil {
			return err
		}
		stage = "evidence_conflicts"
		if err := r.commitEvidenceConflictsInTx(ctx, tx, input, evidence); err != nil {
			return err
		}

		stage = "assessment_history"
		if err := insertRememberSemanticAssessment(ctx, tx, input); err != nil {
			return err
		}
		semanticResult := &submissionSemanticCommitState{}
		common := RememberCommitScope{TeamID: input.TeamID, OwnerProfileID: input.OwnerProfileID, IngestID: input.IngestID}

		stage = "search_documents"
		searchStarted := time.Now()
		for _, item := range evidence {
			if item.FragmentID != item.SubmittedFragmentID {
				continue
			}
			commit := common
			document, err := upsertSemanticEvidenceSearchDocumentWithContract(ctx, tx, commit, item.FragmentID, map[string]any{"remember_synchronous": true}, contract)
			if err != nil {
				return err
			}
			// Required foreground embeddings must be committed with the
			// document; a pending or failed row means its rendered hash had no
			// validated provider vector.
			if document.SearchState == string(domain.SearchProjectionPending) || document.SearchState == string(domain.SearchProjectionFailed) {
				stage = "embeddings"
				return fmt.Errorf("%w: rendered search document %s was not embedded", ErrInlineEmbeddingPlanMismatch, document.SearchDocumentID)
			}
			appendSemanticSearchDocument(semanticResult, document)
		}
		stage = "heading_embeddings"
		if err := commitRememberHeadings(ctx, tx, input, contract, vectors); err != nil {
			return err
		}
		result.SearchDocumentsDuration = time.Since(searchStarted)
		publicResult := rememberPublicResult(input, evidence, semanticResult)
		stage = "topic_assignment"
		if err := r.commitTopicAssignments(ctx, tx, input, evidence); err != nil {
			return err
		}
		stage = "terminal_attempt"
		if err := insertRememberAttemptInTx(ctx, tx, RememberAttemptRecordInput{
			TeamID: input.TeamID, OwnerProfileID: input.OwnerProfileID, AttemptID: input.IngestID,
			SpaceID: input.SpaceID, SpaceGeneration: input.SpaceGeneration, IdempotencyKey: input.IdempotencyKey,
			RequestHash: input.RequestHash, ContractVersion: domain.ContractVersion, SubmissionKind: "remember",
			Outcome: "completed", CorrelationID: rememberCorrelationID(input.Metadata), Receipt: publicResult,
			RetryabilitySet: true, AssessorDiagnostics: input.AssessorDiagnostics,
			EvidenceCount: len(evidence),
			DocumentCount: len(semanticResult.SearchDocuments), AssessorTurns: input.AssessorTurns, Duration: rememberAttemptDuration(input),
		}); err != nil {
			return err
		}
		result.Receipt = publicResult
		result.SearchDocuments = append([]SearchDocumentResult(nil), semanticResult.SearchDocuments...)
		stage = "transaction_commit"
		return nil
	}
	err := run()
	if err != nil {
		return result, &rememberCommitStageError{stage: stage, err: err}
	}
	return result, nil
}

func validateRememberEmbeddingContractFence(embeddings []InlineEmbeddingResult) error {
	if len(embeddings) == 0 {
		return nil
	}
	first := embeddings[0]
	if _, err := uuid.Parse(strings.TrimSpace(first.EmbeddingContractID)); err != nil {
		return fmt.Errorf("%w: embedding contract fence is invalid", ErrSearchContractMismatch)
	}
	if first.EmbeddingDimensions < 1 || strings.TrimSpace(first.EmbeddingModel) == "" || first.IndexGeneration < 1 {
		return fmt.Errorf("%w: embedding contract fence is incomplete", ErrSearchContractMismatch)
	}
	if _, err := uuid.Parse(strings.TrimSpace(first.SearchIndexGenerationID)); err != nil {
		return fmt.Errorf("%w: search generation fence is invalid", ErrSearchContractMismatch)
	}
	for _, embedding := range embeddings[1:] {
		if embedding.EmbeddingContractID != first.EmbeddingContractID ||
			embedding.EmbeddingDimensions != first.EmbeddingDimensions ||
			embedding.EmbeddingModel != first.EmbeddingModel ||
			embedding.SearchIndexGenerationID != first.SearchIndexGenerationID ||
			embedding.IndexGeneration != first.IndexGeneration {
			return fmt.Errorf("%w: embedding results carry mixed contract fences", ErrSearchContractMismatch)
		}
	}
	return nil
}

func validateRememberEmbeddingContractAgainstActive(embeddings []InlineEmbeddingResult, contract *ActiveSearchContract) error {
	if len(embeddings) == 0 {
		return nil
	}
	if contract == nil || embeddings[0].EmbeddingContractID != contract.EmbeddingContractID ||
		embeddings[0].EmbeddingDimensions != contract.EmbeddingDimensions ||
		embeddings[0].EmbeddingModel != contract.EmbeddingModel ||
		embeddings[0].SearchIndexGenerationID != contract.SearchIndexGenerationID ||
		embeddings[0].IndexGeneration != contract.IndexGeneration {
		return fmt.Errorf("%w: active embedding contract changed after provider work", ErrSearchContractMismatch)
	}
	return nil
}

// inlineEmbeddingVectorsByHash validates a provider batch once, before any
// search document is written: every result needs a document hash and a vector
// of the active contract's dimensions, hashes are unique, and one Remember
// embeds at most 256 rendered documents.
func inlineEmbeddingVectorsByHash(embeddings []InlineEmbeddingResult, dimensions int) (map[string]string, error) {
	if len(embeddings) > 256 {
		return nil, fmt.Errorf("%w: more than 256 rendered search documents", ErrInlineEmbeddingPlanMismatch)
	}
	vectors := make(map[string]string, len(embeddings))
	for _, embedding := range embeddings {
		hash := strings.TrimSpace(embedding.DocumentHash)
		if hash == "" || len(embedding.Embedding) == 0 {
			return nil, fmt.Errorf("%w: provider result has no document hash or vector", ErrInlineEmbeddingPlanMismatch)
		}
		if _, exists := vectors[hash]; exists {
			return nil, fmt.Errorf("%w: duplicate provider result for document hash", ErrInlineEmbeddingPlanMismatch)
		}
		if len(embedding.Embedding) != dimensions {
			return nil, fmt.Errorf("%w: vector dimensions do not match rendered document", ErrInlineEmbeddingPlanMismatch)
		}
		nonzero := false
		for _, v := range embedding.Embedding {
			nonzero = nonzero || v != 0
		}
		if !nonzero {
			return nil, fmt.Errorf("%w: zero-norm embedding", ErrInlineEmbeddingPlanMismatch)
		}
		literal, err := storagepostgres.VectorLiteral(embedding.Embedding)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInlineEmbeddingPlanMismatch, err)
		}
		vectors[hash] = literal
	}
	return vectors, nil
}
