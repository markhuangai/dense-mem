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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	headings, err := transferHeadingDocuments(ctx, tx, team, contract)
	return append(result, headings...), err
}

func (r *Store) PublishTransferSearchTx(ctx context.Context, tx *gorm.DB, contract search.ActiveSearchContract, item search.TransferDocument, vector []float32) error {
	if item.Kind == "evidence" && item.SourceTable == "recall_heading_vectors" && len(vector) == contract.EmbeddingDimensions {
		return publishTransferHeading(ctx, tx, contract, item, vector)
	}
	if item.Kind != "evidence" || item.SourceTable != "evidence_fragments" || len(vector) != contract.EmbeddingDimensions {
		return ErrSearchStaleVersion
	}
	document := knowledge.SearchDocumentEmbedding{TeamID: item.TeamID, OwnerProfileID: item.OwnerID, SpaceID: item.SpaceID, SpaceGeneration: item.Generation, SourceKind: "evidence", SourceID: item.SourceID, SourceVersion: item.SourceVersion, ProjectionFormat: storage.EvidenceSearchProjectionFormat, EmbeddingContractID: contract.EmbeddingContractID, EmbeddingDimensions: contract.EmbeddingDimensions, SearchDocumentID: item.SearchDocumentID, DocumentText: item.Text, DocumentHash: item.Hash, Embedding: vector}
	completed, err := completeCanonicalSearchDocument(ctx, tx, &contract, document, true)
	if err != nil {
		return err
	}
	if !completed {
		return fmt.Errorf("%w: transfer search publication", ErrSearchStaleVersion)
	}
	return nil
}

// The Evidence owner also prices and publishes contextual inputs. Use the
// vector's own copy key so erasure and consent cover each rendered document.
func transferHeadingDocuments(ctx context.Context, tx *gorm.DB, team string, c search.ActiveSearchContract) ([]search.TransferDocument, error) {
	rows, err := tx.WithContext(ctx).Raw(`SELECT v.team_id,v.owner_profile_id,v.space_id,v.space_generation,v.fragment_id,
 v.document_version,s.kind='private',jsonb_build_object('team_id',v.team_id,'source_item_id',v.source_item_id,'partition_index',v.partition_index),
 h.heading,o.content,v.input_hash,v.partition_index,
 COALESCE(v.embedding_contract_id=?::uuid AND v.search_index_generation_id=?::uuid AND v.embedding_dimensions=?
 AND d.document_version=v.document_version AND d.document_hash=v.document_hash AND d.search_state='current',false)
 FROM recall_heading_vectors v JOIN remember_headings h USING(team_id,source_item_id,decision_id)
 JOIN memory_spaces s ON s.team_id=v.team_id AND s.id=v.space_id AND s.generation=v.space_generation AND s.lifecycle_state='active'
 JOIN evidence_occurrences o ON o.team_id=v.team_id AND o.occurrence_id=v.occurrence_id AND o.canonical_fragment_id=v.fragment_id
 LEFT JOIN search_documents d ON d.team_id=v.team_id AND d.source_kind='evidence' AND d.source_id=v.fragment_id AND d.embedding_contract_id=?::uuid
 WHERE v.team_id=? AND h.policy_version=? AND h.status='ready' AND v.occurrence_id=v.fragment_id
 AND NOT EXISTS(SELECT FROM evidence_occurrences x WHERE x.team_id=v.team_id AND x.canonical_fragment_id=v.fragment_id AND x.occurrence_id<>v.occurrence_id)
 AND NOT EXISTS(SELECT FROM remember_item_partitions p WHERE p.team_id=v.team_id AND p.source_item_id=v.source_item_id
 AND NOT EXISTS(SELECT FROM evidence_occurrences sibling WHERE sibling.team_id=p.team_id AND sibling.occurrence_id=p.occurrence_id
 AND EXISTS(SELECT 1 `+storage.CanonicalTransferSearchEvidenceQuery()+` AND fragment.team_id=sibling.team_id AND fragment.fragment_id=sibling.canonical_fragment_id
 AND fragment.space_id=v.space_id AND fragment.space_generation=v.space_generation)))
 ORDER BY v.source_item_id,v.partition_index`, c.EmbeddingContractID, c.SearchIndexGenerationID, c.EmbeddingDimensions, c.EmbeddingContractID, team, knowledge.HeadingPolicy).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var documents []search.TransferDocument
	for rows.Next() {
		item := search.TransferDocument{Kind: "evidence", SourceTable: "recall_heading_vectors"}
		var h knowledge.Heading
		var body string
		var index int
		if err := rows.Scan(&item.TeamID, &item.OwnerID, &item.SpaceID, &item.Generation, &item.SourceID, &item.SourceVersion, &item.Private, &item.SourceKey, &h.Text, &body, &item.Hash, &index, &item.Current); err != nil {
			return nil, err
		}
		text, ok := h.Render(index, body)
		if !ok || knowledge.HeadingInputHash(text) != item.Hash {
			return nil, ErrSearchStaleVersion
		}
		item.Text = text
		documents = append(documents, item)
	}
	return documents, rows.Err()
}

func publishTransferHeading(ctx context.Context, tx *gorm.DB, c search.ActiveSearchContract, item search.TransferDocument, vector []float32) error {
	literal, err := storage.VectorLiteral(vector)
	if err != nil {
		return err
	}
	updated := tx.WithContext(ctx).Exec(`UPDATE recall_heading_vectors v SET embedding=?::vector,embedding_contract_id=?::uuid,embedding_dimensions=?,
 search_index_generation_id=?::uuid, document_version=d.document_version,document_hash=d.document_hash
 FROM search_documents d WHERE v.team_id=? AND v.fragment_id=? AND v.input_hash=? AND v.space_id=? AND v.space_generation=?
 AND d.team_id=v.team_id AND d.source_kind='evidence' AND d.source_id=v.fragment_id AND d.search_state='current'
 AND d.embedding_contract_id=?::uuid`, literal, c.EmbeddingContractID, c.EmbeddingDimensions, c.SearchIndexGenerationID, item.TeamID, item.SourceID, item.Hash, item.SpaceID, item.Generation, c.EmbeddingContractID)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrSearchStaleVersion
	}
	return nil
}
