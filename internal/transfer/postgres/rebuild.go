package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type protectedRebuildDocument struct {
	ID       uuid.UUID               `json:"id"`
	CopyID   string                  `json:"copy_id"`
	Document search.TransferDocument `json:"document"`
}

type protectedRebuildVector struct {
	ID             uuid.UUID `json:"id"`
	CopyID         string    `json:"copy_id"`
	ConsentVersion string    `json:"consent_version"`
	Vector         []float32 `json:"vector"`
}

func (r *store) planTransferSearchTx(ctx context.Context, tx *gorm.DB, config transfer.RebuildConfiguration, job transfer.Job) ([]protectedRebuildDocument, error) {
	if len(r.searchOwners) != 2 {
		return nil, transfer.ErrBlocked
	}
	reuseCurrent := job.Review.Inventory.Search.Contract.Fingerprint == config.Contract.Fingerprint &&
		(!job.SearchPlanned || job.SearchContractFingerprint == config.Contract.Fingerprint)
	result := []protectedRebuildDocument{}
	for _, owner := range r.searchOwners {
		documents, err := owner.TransferSearchPlanTx(ctx, tx, job.Review.Inventory.TeamID.String(), config.ActiveContract)
		if err != nil {
			return nil, err
		}
		for _, document := range documents {
			if document.Current && reuseCurrent {
				continue
			}
			hash := storage.SearchDocumentHash(document.Text)
			if document.SourceTable == "recall_heading_vectors" {
				hash = knowledge.HeadingInputHash(document.Text)
			}
			if document.TeamID != job.Review.Inventory.TeamID.String() || (document.SourceTable != "evidence_fragments" && document.SourceTable != "topics" && document.SourceTable != "recall_heading_vectors") || document.Text == "" || document.Hash != hash {
				return nil, transfer.ErrIntegrity
			}
			columns, err := primaryColumns(tx, document.SourceTable)
			if err != nil {
				return nil, err
			}
			var copyID string
			query := "SELECT " + rowCopyIDSQL("source", document.SourceTable, columns) + " FROM jsonb_populate_record(NULL::" + pq.QuoteIdentifier(document.SourceTable) + ",?::jsonb) source"
			if err := tx.Raw(query, string(document.SourceKey)).Row().Scan(&copyID); err != nil {
				return nil, err
			}
			result = append(result, protectedRebuildDocument{ID: uuid.New(), CopyID: copyID, Document: document})
		}
	}
	return result, nil
}

func (r *store) saveTransferSearchPlanTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job *transfer.Job, config transfer.RebuildConfiguration, documents []protectedRebuildDocument) error {
	if err := lockStagingCapacityTx(tx); err != nil {
		return err
	}
	review := transfer.RebuildReview{ID: uuid.New(), Contract: config.Contract, ProviderFingerprint: config.ProviderFingerprint, Disclosure: transfer.RebuildDisclosure}
	for _, document := range documents {
		raw, err := json.Marshal(document)
		if err != nil {
			return err
		}
		ciphertext, err := transfer.EncryptTo(identity.Public, raw)
		if err != nil {
			return err
		}
		space, err := uuid.Parse(document.Document.SpaceID)
		if err != nil {
			return transfer.ErrIntegrity
		}
		if err := tx.Exec("INSERT INTO team_transfer_rebuild_documents(job_id,id,copy_id,space_id,space_generation,bytes,kind,ciphertext) VALUES(?,?,?,?,?,?,?,?)", job.ID, document.ID, document.CopyID, space, document.Document.Generation, len(document.Document.Text), document.Document.Kind, ciphertext).Error; err != nil {
			return err
		}
		if document.Document.Kind == "topic" {
			review.TopicDocuments++
		} else if document.Document.Private {
			review.PrivateDocuments++
		} else {
			review.SharedDocuments++
		}
		review.InputBytes += int64(len(document.Document.Text))
		tokens, err := transfer.EstimateEmbeddingInputTokens(document.Document.Text)
		if err != nil {
			return err
		}
		review.InputTokens += tokens
	}
	job.SearchPlanned = true
	job.SearchContractFingerprint = config.Contract.Fingerprint
	if len(documents) > 0 {
		if err := r.priceReview(tx.Statement.Context, &review); err != nil {
			return err
		}
		version, err := transfer.RebuildReviewVersion(*job, review)
		if err != nil {
			return err
		}
		review.Version = version
		job.RebuildReview = &review
		job.Phase = transfer.AwaitingRebuild
	} else {
		job.SearchFingerprint = transfer.Digest([]byte("compatible:" + config.Contract.Fingerprint + ":" + config.ProviderFingerprint))
	}
	if err := enforceStagingCapacityTx(tx); err != nil {
		return err
	}
	return saveJobTx(tx, *job)
}

func readRebuildDocumentTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job, id uuid.UUID) (*protectedRebuildDocument, error) {
	var copyID, ciphertext, kind string
	var space uuid.UUID
	var generation, size int64
	if err := tx.Raw("SELECT copy_id,space_id,space_generation,bytes,kind,ciphertext FROM team_transfer_rebuild_documents WHERE job_id=? AND id=?", job, id).Row().Scan(&copyID, &space, &generation, &size, &kind, &ciphertext); err != nil {
		return nil, err
	}
	raw, err := transfer.Decrypt(identity, ciphertext)
	if err != nil {
		return nil, err
	}
	var result protectedRebuildDocument
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, transfer.ErrIntegrity
	}
	if result.ID != id || result.CopyID != copyID || result.Document.SpaceID != space.String() || result.Document.Generation != generation || result.Document.Kind != kind || int64(len(result.Document.Text)) != size {
		return nil, transfer.ErrIntegrity
	}
	return &result, nil
}

func (r *store) BeginRebuildBatch(ctx context.Context, claim transfer.Job, config transfer.RebuildConfiguration) (*transfer.RebuildBatch, error) {
	identity, err := r.Identity(ctx)
	if err != nil {
		return nil, err
	}
	var result *transfer.RebuildBatch
	unknown := false
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Phase != transfer.Rebuilding || job.RebuildReview == nil || job.RebuildApproved != job.RebuildReview.Version || config.Contract.Fingerprint != job.RebuildReview.Contract.Fingerprint || config.ProviderFingerprint != job.RebuildReview.ProviderFingerprint {
			return transfer.ErrStale
		}
		if err := r.checkReviewPricing(ctx, *job.RebuildReview); err != nil {
			return err
		}
		var uncertain bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_rebuild_documents WHERE job_id=? AND state IN ('started','ambiguous'))", job.ID).Row().Scan(&uncertain); err != nil {
			return err
		}
		if uncertain {
			if err := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='ambiguous' WHERE job_id=? AND state='started'", job.ID).Error; err != nil {
				return err
			}
			if err := tx.Raw("SELECT count(DISTINCT batch_id) FROM team_transfer_rebuild_documents WHERE job_id=? AND state='ambiguous'", job.ID).Row().Scan(&job.RebuildReview.UnknownBatches); err != nil {
				return err
			}
			job.ResumePhase = transfer.Rebuilding
			job.Phase = transfer.Attention
			job.LastReason = "provider_outcome_unknown"
			if err := saveJobTx(tx, *job); err != nil {
				return err
			}
			unknown = true
			return nil
		}
		var ids []uuid.UUID
		if err := tx.Raw("SELECT id FROM team_transfer_rebuild_documents WHERE job_id=? AND state='pending' ORDER BY id LIMIT 8 FOR UPDATE", job.ID).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		result = &transfer.RebuildBatch{ID: uuid.New(), ConsentVersion: job.RebuildApproved, Plan: semantic.Plan{Fence: config.Fence, Timeout: config.Timeout, Documents: []semantic.Document{}}}
		for _, id := range ids {
			document, err := readRebuildDocumentTx(tx, identity, job.ID, id)
			if err != nil {
				return err
			}
			result.Plan.Documents = append(result.Plan.Documents, semantic.Document{Hash: id.String(), Text: document.Document.Text})
			tokens, err := transfer.EstimateEmbeddingInputTokens(document.Document.Text)
			if err != nil {
				return err
			}
			result.InputTokens += tokens
			if err := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='started',batch_id=?,consent_version=? WHERE job_id=? AND id=? AND state='pending'", result.ID, result.ConsentVersion, job.ID, id).Error; err != nil {
				return err
			}
		}
		result.EstimatedCost, result.CostCurrency, result.UnpricedReason, err = r.priceRebuild(ctx, config.Contract.Model, result.InputTokens)
		return err
	})
	if err == nil && unknown {
		return nil, transfer.ErrProviderOutcomeUnknown
	}
	return result, storageError(err)
}

func (r *store) CompleteRebuildBatch(ctx context.Context, claim transfer.Job, batch transfer.RebuildBatch, result semantic.Result) error {
	if result.Fence != batch.Plan.Fence || result.Model != batch.Plan.Fence.Model || len(result.Embeddings) != len(batch.Plan.Documents) {
		return transfer.ErrIntegrity
	}
	identity, err := r.Identity(ctx)
	if err != nil {
		return err
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.RebuildReview == nil || job.RebuildApproved != batch.ConsentVersion || job.RebuildReview.ProviderFingerprint != config.ProviderFingerprint || job.RebuildReview.Contract.Fingerprint != config.Contract.Fingerprint {
			return transfer.ErrStale
		}
		if err := lockStagingCapacityTx(tx); err != nil {
			return err
		}
		for index, embedding := range result.Embeddings {
			if embedding.DocumentHash != batch.Plan.Documents[index].Hash || len(embedding.Vector) != batch.Plan.Fence.Dimensions {
				return transfer.ErrIntegrity
			}
			if _, err := storage.VectorLiteral(embedding.Vector); err != nil {
				return transfer.ErrIntegrity
			}
			id, err := uuid.Parse(embedding.DocumentHash)
			if err != nil {
				return transfer.ErrIntegrity
			}
			document, err := readRebuildDocumentTx(tx, identity, job.ID, id)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(protectedRebuildVector{ID: id, CopyID: document.CopyID, ConsentVersion: batch.ConsentVersion, Vector: embedding.Vector})
			if err != nil {
				return err
			}
			ciphertext, err := transfer.EncryptTo(identity.Public, raw)
			if err != nil {
				return err
			}
			updated := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='complete',vector_ciphertext=? WHERE job_id=? AND id=? AND batch_id=? AND consent_version=? AND state='started'", ciphertext, job.ID, id, batch.ID, batch.ConsentVersion)
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return transfer.ErrLeaseLost
			}
		}
		if err := enforceStagingCapacityTx(tx); err != nil {
			return err
		}
		job.ProgressVersion++
		return saveJobTx(tx, *job)
	}))
}

func (r *store) MarkRebuildAmbiguous(ctx context.Context, claim transfer.Job, batch transfer.RebuildBatch) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='ambiguous' WHERE job_id=? AND batch_id=? AND state='started'", job.ID, batch.ID).Error; err != nil {
			return err
		}
		job.ResumePhase = transfer.Rebuilding
		job.Phase = transfer.Attention
		job.LastReason = "provider_outcome_unknown"
		if job.RebuildReview != nil {
			if err := tx.Raw("SELECT count(DISTINCT batch_id) FROM team_transfer_rebuild_documents WHERE job_id=? AND state='ambiguous'", job.ID).Row().Scan(&job.RebuildReview.UnknownBatches); err != nil {
				return err
			}
		}
		return saveJobTx(tx, *job)
	}))
}

func (r *store) publishTransferSearchTx(ctx context.Context, tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job, config transfer.RebuildConfiguration) error {
	if !job.SearchPlanned {
		return transfer.ErrIntegrity
	}
	var ids []uuid.UUID
	if err := tx.Raw("SELECT id FROM team_transfer_rebuild_documents WHERE job_id=? ORDER BY id", job.ID).Scan(&ids).Error; err != nil {
		return err
	}
	// Heading rows bind the published ordinary document version. Process
	// approved ordinary documents first without retaining a corpus of plaintext.
	var headings []uuid.UUID
	for phase := 0; phase < 2; phase++ {
		if phase == 1 {
			ids = headings
		}
		for _, id := range ids {
			document, err := readRebuildDocumentTx(tx, identity, job.ID, id)
			if err != nil {
				return err
			}
			if phase == 0 && document.Document.SourceTable == "recall_heading_vectors" {
				headings = append(headings, id)
				continue
			}
			var ciphertext, state, consent string
			if err := tx.Raw("SELECT state,consent_version,vector_ciphertext FROM team_transfer_rebuild_documents WHERE job_id=? AND id=?", job.ID, id).Row().Scan(&state, &consent, &ciphertext); err != nil {
				return err
			}
			if state != "complete" {
				return transfer.ErrIntegrity
			}
			var approved bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_rebuild_consents WHERE job_id=? AND version=? AND contract_fingerprint=?)", job.ID, consent, config.Contract.Fingerprint).Row().Scan(&approved); err != nil {
				return err
			}
			if !approved {
				return transfer.ErrIntegrity
			}
			raw, err := transfer.Decrypt(identity, ciphertext)
			if err != nil {
				return err
			}
			var vector protectedRebuildVector
			if json.Unmarshal(raw, &vector) != nil || vector.ID != id || vector.CopyID != document.CopyID || vector.ConsentVersion != consent || len(vector.Vector) != config.Fence.Dimensions {
				return transfer.ErrIntegrity
			}
			index := 0
			if document.Document.Kind == "topic" {
				index = 1
			}
			if len(r.searchOwners) != 2 {
				return transfer.ErrBlocked
			}
			if err := r.searchOwners[index].PublishTransferSearchTx(ctx, tx, config.ActiveContract, document.Document, vector.Vector); err != nil {
				return err
			}
		}
	}
	for _, owner := range r.searchOwners {
		documents, err := owner.TransferSearchPlanTx(ctx, tx, job.Review.Inventory.TeamID.String(), config.ActiveContract)
		if err != nil {
			return err
		}
		for _, document := range documents {
			if !document.Current {
				return fmt.Errorf("%w: search readiness incomplete", transfer.ErrIntegrity)
			}
		}
	}
	return nil
}

func (r *store) RefreshRebuildReview(ctx context.Context, actor transfer.Actor, id uuid.UUID) (*transfer.Job, error) {
	if r.rebuildConfiguration == nil {
		return nil, transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	identity, err := r.Identity(ctx)
	if err != nil {
		return nil, err
	}
	var result *transfer.Job
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Manifest == nil || !job.SearchPlanned || (job.Phase != transfer.AwaitingRebuild && !(job.Phase == transfer.Attention && (job.LastReason == "provider_outcome_unknown" || job.LastReason == "review_changed"))) {
			return transfer.ErrConflict
		}
		var complete int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_rebuild_documents WHERE job_id=? AND state='complete'", id).Row().Scan(&complete); err != nil {
			return err
		}
		var unknown int
		if err := tx.Raw("SELECT count(DISTINCT batch_id) FROM team_transfer_rebuild_documents WHERE job_id=? AND state IN ('started','ambiguous')", id).Row().Scan(&unknown); err != nil {
			return err
		}
		contractChanged := job.SearchContractFingerprint != config.Contract.Fingerprint
		if contractChanged {
			if err := lockStagingCapacityTx(tx); err != nil {
				return err
			}
			job.RebuildReview = &transfer.RebuildReview{Contract: config.Contract, ProviderFingerprint: config.ProviderFingerprint}
			if err := tx.Exec("SAVEPOINT transfer_rebuild_replan").Error; err != nil {
				return err
			}
			if err := r.publishRowsTx(tx, identity, *job); err != nil {
				return err
			}
			documents, err := r.planTransferSearchTx(ctx, tx, config, *job)
			if err != nil {
				return err
			}
			if err := tx.Exec("ROLLBACK TO SAVEPOINT transfer_rebuild_replan").Error; err != nil {
				return err
			}
			if err := archiveRebuildPlanTx(tx, id); err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM team_transfer_rebuild_documents WHERE job_id=?", id).Error; err != nil {
				return err
			}
			job.SearchPlanned = false
			job.SearchFingerprint = ""
			job.RebuildApproved = ""
			if err := r.saveTransferSearchPlanTx(tx, identity, job, config, documents); err != nil {
				return err
			}
			if job.RebuildReview == nil {
				return transfer.ErrIntegrity
			}
		}
		review := transfer.RebuildReview{ID: uuid.New(), Contract: config.Contract, ProviderFingerprint: config.ProviderFingerprint, ContractChanged: contractChanged, UnknownBatches: unknown, Disclosure: transfer.RebuildDisclosure + " Completed results remain bound to their original approved provider deployment. Interrupted provider batches may have incurred charges; a new approval can incur additional charges."}
		if contractChanged {
			review.CompletedResultsToRebuild = complete
			review.Disclosure = transfer.RebuildDisclosure + " The destination embedding contract changed. Approval sends all listed documents again, including completed documents and the private subset. Earlier derived documents and accepted vectors remain retained supporting copies under their original consent; additional charges may apply."
		}
		if err := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='ambiguous' WHERE job_id=? AND state='started'", id).Error; err != nil {
			return err
		}
		rows, err := tx.Raw("SELECT kind,bytes,ciphertext FROM team_transfer_rebuild_documents WHERE job_id=? AND state<>'complete' ORDER BY id", id).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var kind, ciphertext string
			var size int64
			if err := rows.Scan(&kind, &size, &ciphertext); err != nil {
				rows.Close()
				return err
			}
			raw, err := transfer.Decrypt(identity, ciphertext)
			if err != nil {
				rows.Close()
				return err
			}
			var document protectedRebuildDocument
			if json.Unmarshal(raw, &document) != nil {
				rows.Close()
				return transfer.ErrIntegrity
			}
			if kind == "topic" {
				review.TopicDocuments++
			} else if document.Document.Private {
				review.PrivateDocuments++
			} else {
				review.SharedDocuments++
			}
			review.InputBytes += size
			tokens, err := transfer.EstimateEmbeddingInputTokens(document.Document.Text)
			if err != nil {
				rows.Close()
				return err
			}
			review.InputTokens += tokens
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if err := r.priceReview(ctx, &review); err != nil {
			return err
		}
		review.Version, err = transfer.RebuildReviewVersion(*job, review)
		if err != nil {
			return err
		}
		job.RebuildReview = &review
		job.RebuildApproved = ""
		job.Phase = transfer.AwaitingRebuild
		job.LastReason = "rebuild_review_required"
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func archiveRebuildPlanTx(tx *gorm.DB, job uuid.UUID) error {
	return tx.Exec(`INSERT INTO team_transfer_rebuild_history(job_id,document_id,copy_id,space_id,space_generation,consent_version,document_ciphertext,vector_ciphertext)
        SELECT job_id,id,copy_id,space_id,space_generation,consent_version,ciphertext,vector_ciphertext FROM team_transfer_rebuild_documents WHERE job_id=?
        ON CONFLICT(job_id,document_id,consent_version) DO NOTHING`, job).Error
}
