package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

func (r *Store) TransferSearchPlanTx(ctx context.Context, tx *gorm.DB, team string, contract search.ActiveSearchContract) ([]search.TransferDocument, error) {
	rows, err := tx.WithContext(ctx).Raw(`SELECT fragment.team_id::text,fragment.owner_profile_id::text,fragment.space_id::text,fragment.space_generation,
        fragment.fragment_id::text,fragment.content,space.kind='private',jsonb_build_object('team_id',fragment.team_id,'fragment_id',fragment.fragment_id),
        COALESCE(document.search_document_id::text,''),COALESCE(document.source_version,0),COALESCE(document.projection_format_version,0),
        COALESCE(document.projection_generation_id::text,''),COALESCE(document.document_text,''),COALESCE(document.document_hash,''),COALESCE(document.space_id::text,''),COALESCE(document.space_generation,0),
        COALESCE(document.search_state,''),COALESCE(document.embedding::text,'')
        FROM (SELECT fragment.* `+storage.CanonicalTransferSearchEvidenceQuery()+` AND fragment.team_id=?::uuid) fragment
        JOIN memory_spaces space ON space.team_id=fragment.team_id AND space.id=fragment.space_id
        LEFT JOIN search_documents document ON document.team_id=fragment.team_id AND document.source_kind='evidence' AND document.source_id=fragment.fragment_id AND document.embedding_contract_id=?::uuid
        ORDER BY fragment.fragment_id`, team, contract.EmbeddingContractID).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []search.TransferDocument{}
	for rows.Next() {
		var item search.TransferDocument
		var stored knowledge.SearchDocumentForEmbedding
		var state, vector string
		if err := rows.Scan(&item.TeamID, &item.OwnerID, &item.SpaceID, &item.Generation, &item.SourceID, &item.Text, &item.Private, &item.SourceKey,
			&item.SearchDocumentID, &stored.SourceVersion, &stored.ProjectionFormat, &stored.ProjectionGenerationID, &stored.DocumentText, &stored.DocumentHash, &stored.SpaceID, &stored.SpaceGeneration, &state, &vector); err != nil {
			return nil, err
		}
		item.Kind = "evidence"
		item.SourceVersion = 1
		item.SourceTable = "evidence_fragments"
		expected := storage.CanonicalEvidenceSearchDocument(stored, item.Text, item.SpaceID, item.Generation)
		item.Text, item.Hash = expected.DocumentText, expected.DocumentHash
		var embedding []float32
		vectorValid := json.Unmarshal([]byte(vector), &embedding) == nil && len(embedding) == contract.EmbeddingDimensions
		if vectorValid {
			_, err := storage.VectorLiteral(embedding)
			vectorValid = err == nil
		}
		item.Current = state == "current" && vectorValid && storage.SearchDocumentMatchesCanonical(stored, expected)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (r *Store) PublishTransferSearchTx(ctx context.Context, tx *gorm.DB, contract search.ActiveSearchContract, item search.TransferDocument, vector []float32) error {
	if item.Kind != "evidence" || item.SourceTable != "evidence_fragments" || len(vector) != contract.EmbeddingDimensions {
		return ErrSearchStaleVersion
	}
	document := knowledge.SearchDocumentEmbedding{TeamID: item.TeamID, OwnerProfileID: item.OwnerID, SpaceID: item.SpaceID, SpaceGeneration: item.Generation, SourceKind: "evidence", SourceID: item.SourceID, SourceVersion: item.SourceVersion, ProjectionFormat: storage.EvidenceSearchProjectionFormat, EmbeddingContractID: contract.EmbeddingContractID, EmbeddingDimensions: contract.EmbeddingDimensions, SearchDocumentID: item.SearchDocumentID, DocumentText: item.Text, DocumentHash: item.Hash, Embedding: vector}
	completed, err := completeMissingCanonicalSearchDocument(ctx, tx, &contract, document)
	if err != nil {
		return err
	}
	if !completed {
		return fmt.Errorf("%w: transfer search publication", ErrSearchStaleVersion)
	}
	return nil
}
