package postgres

import (
	"context"
	"encoding/json"

	search "github.com/markhuangai/dense-mem/internal/search/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func (s *Store) TransferSearchPlanTx(ctx context.Context, tx *gorm.DB, team string, contract search.ActiveSearchContract) ([]search.TransferDocument, error) {
	rows, err := tx.WithContext(ctx).Raw(`SELECT topic.team_id::text,topic.shared_space_id::text,topic.space_generation,topic.topic_id::text,topic.definition_version,
        concat_ws(' ',topic.topic_key,topic.label,topic.description,array_to_string(topic.aliases,' ')),
        jsonb_build_object('team_id',topic.team_id,'shared_space_id',topic.shared_space_id,'space_generation',topic.space_generation,'topic_id',topic.topic_id),
        COALESCE(embedding.topic_version,0),COALESCE(embedding.embedding::text,'')
        FROM topics topic JOIN memory_spaces space ON space.team_id=topic.team_id AND space.id=topic.shared_space_id AND space.generation=topic.space_generation AND space.lifecycle_state='active'
        LEFT JOIN topic_embeddings embedding ON embedding.team_id=topic.team_id AND embedding.shared_space_id=topic.shared_space_id AND embedding.space_generation=topic.space_generation AND embedding.topic_id=topic.topic_id AND embedding.embedding_contract_id=?::uuid
        WHERE topic.team_id=?::uuid AND NOT topic.retired ORDER BY topic.topic_id`, contract.EmbeddingContractID, team).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []search.TransferDocument{}
	for rows.Next() {
		var item search.TransferDocument
		var version int64
		var vector string
		if err := rows.Scan(&item.TeamID, &item.SpaceID, &item.Generation, &item.SourceID, &item.SourceVersion, &item.Text, &item.SourceKey, &version, &vector); err != nil {
			return nil, err
		}
		item.Kind = "topic"
		item.SourceTable = "topics"
		item.Hash = storage.SearchDocumentHash(item.Text)
		var embedding []float32
		valid := json.Unmarshal([]byte(vector), &embedding) == nil && len(embedding) == contract.EmbeddingDimensions
		if valid {
			_, err := storage.VectorLiteral(embedding)
			valid = err == nil
		}
		item.Current = version == item.SourceVersion && valid
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) PublishTransferSearchTx(ctx context.Context, tx *gorm.DB, contract search.ActiveSearchContract, item search.TransferDocument, vector []float32) error {
	if item.Kind != "topic" || item.SourceTable != "topics" || len(vector) != contract.EmbeddingDimensions {
		return topic.ErrSourceStale
	}
	literal, err := storage.VectorLiteral(vector)
	if err != nil {
		return err
	}
	result := tx.WithContext(ctx).Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,embedding_contract_id,embedding_dimensions,embedding)
        SELECT topic.team_id,topic.shared_space_id,topic.space_generation,topic.topic_id,topic.definition_version,?::uuid,?,?::vector
        FROM topics topic WHERE topic.team_id=?::uuid AND topic.shared_space_id=?::uuid AND topic.space_generation=? AND topic.topic_id=?::uuid AND topic.definition_version=? AND NOT topic.retired
        ON CONFLICT(team_id,shared_space_id,space_generation,topic_id,embedding_contract_id) DO UPDATE SET
        topic_version=EXCLUDED.topic_version,embedding_dimensions=EXCLUDED.embedding_dimensions,embedding=EXCLUDED.embedding,updated_at=clock_timestamp()
        WHERE topic_embeddings.topic_version<=EXCLUDED.topic_version`, contract.EmbeddingContractID, contract.EmbeddingDimensions, literal, item.TeamID, item.SpaceID, item.Generation, item.SourceID, item.SourceVersion)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return topic.ErrSourceStale
	}
	return nil
}
