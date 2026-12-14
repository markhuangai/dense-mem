package postgres

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func embeddingDefinitionTx(tx *gorm.DB, id uuid.UUID) (transfer.EmbeddingDefinition, error) {
	var value transfer.EmbeddingDefinition
	err := tx.Raw(`SELECT embedding_contract_id,contract_key,version,provider,model,dimensions,distance_metric,vector_normalization,document_format_version,query_format_version
        FROM embedding_contracts WHERE embedding_contract_id=?`, id).Row().Scan(&value.ID, &value.Key, &value.Version, &value.Provider, &value.Model, &value.Dimensions, &value.Metric, &value.Normalization, &value.DocumentVersion, &value.QueryVersion)
	return value, err
}

func sameEmbeddingDefinition(a, b transfer.EmbeddingDefinition) bool {
	a.ID = uuid.Nil
	b.ID = uuid.Nil
	return a == b
}

func inspectEmbeddingMappingsTx(tx *gorm.DB, source transfer.Inventory, challenge string) (string, []transfer.Finding, error) {
	findings := []transfer.Finding{}
	var pairing uuid.UUID
	if err := tx.Raw("SELECT id FROM team_transfer_pairings WHERE direction='destination' AND body->'request'->>'challenge'=? AND NOT revoked", challenge).Row().Scan(&pairing); err != nil {
		return "", nil, err
	}
	hash := ""
	for _, incoming := range source.EmbeddingContracts {
		destination := incoming.ID
		existing, err := embeddingDefinitionTx(tx, incoming.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", nil, err
		}
		if err == nil && !sameEmbeddingDefinition(incoming, existing) {
			findings = append(findings, transfer.Finding{Code: "embedding_contract_conflict", Level: "blocked", Message: "An embedding-contract identifier has a different definition on B.", Remedy: "Resolve the conflicting installation history before moving this team."})
		}
		if errors.Is(err, sql.ErrNoRows) {
			var id uuid.UUID
			err := tx.Raw("SELECT embedding_contract_id FROM embedding_contracts WHERE contract_key=? AND version=?", incoming.Key, incoming.Version).Row().Scan(&id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", nil, err
			}
			if err == nil {
				matched, err := embeddingDefinitionTx(tx, id)
				if err != nil {
					return "", nil, err
				}
				if !sameEmbeddingDefinition(incoming, matched) {
					findings = append(findings, transfer.Finding{Code: "embedding_contract_conflict", Level: "blocked", Message: "An embedding-contract version has a different definition on B.", Remedy: "Resolve the conflicting contract history before moving this team."})
				} else {
					destination = id
				}
			}
		}
		raw, err := json.Marshal(incoming)
		if err != nil {
			return "", nil, err
		}
		if err := tx.Exec("INSERT INTO team_transfer_embedding_mappings(pairing_id,source_fingerprint,source_id,destination_id,definition) VALUES(?,?,?,?,?::jsonb) ON CONFLICT(pairing_id,source_fingerprint,source_id) DO UPDATE SET destination_id=EXCLUDED.destination_id,definition=EXCLUDED.definition", pairing, source.Fingerprint, incoming.ID, destination, string(raw)).Error; err != nil {
			return "", nil, err
		}
		hash += fmt.Sprintf("%s/%s/%s\n", incoming.ID, destination, transfer.Digest(raw))
	}
	return transfer.Digest([]byte(hash)), findings, nil
}

func mappedEmbeddingTx(tx *gorm.DB, job transfer.Job, source uuid.UUID) (uuid.UUID, error) {
	var destination uuid.UUID
	err := tx.Raw("SELECT (body->>'destination_id')::uuid FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='embedding' AND key=?", job.ID, job.Review.ID, source.String()).Row().Scan(&destination)
	return destination, err
}

func mapSearchRecordTx(tx *gorm.DB, job transfer.Job, name string, fields map[string]json.RawMessage) error {
	var source uuid.UUID
	if json.Unmarshal(fields["embedding_contract_id"], &source) != nil {
		return transfer.ErrIntegrity
	}
	destination, err := mappedEmbeddingTx(tx, job, source)
	if err != nil {
		return err
	}
	if name != "topic_consolidation_assessments" && source == job.Review.Inventory.ActiveContractID {
		active, err := inspectSearchTx(tx)
		if err != nil {
			return err
		}
		expected := job.Review.DestinationSearch.Contract
		if job.RebuildReview != nil {
			expected = job.RebuildReview.Contract
		}
		reviewedFingerprint := expected.Fingerprint
		expected.Fingerprint = ""
		expected.DeploymentFingerprint = ""
		active.Fingerprint = ""
		if active != expected {
			return transfer.ErrStale
		}
		if reviewedFingerprint == job.Review.Inventory.Search.Contract.Fingerprint {
			if err := tx.Raw("SELECT embedding_contract_id FROM embedding_contracts WHERE lifecycle_state='active'").Row().Scan(&destination); err != nil {
				return err
			}
		}
	}
	encoded, err := json.Marshal(destination)
	if err != nil {
		return err
	}
	fields["embedding_contract_id"] = encoded
	return nil
}
