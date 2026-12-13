package postgres

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func freezeMappingsTx(tx *gorm.DB, job transfer.Job) error {
	for _, mapping := range []struct{ kind, table, key string }{
		{"identity", "team_transfer_identity_mappings", "identity_tag"},
		{"group", "team_transfer_group_comparisons", "group_tag"},
		{"embedding", "team_transfer_embedding_mappings", "source_id"},
	} {
		if err := tx.Exec("INSERT INTO team_transfer_mapping_snapshots(job_id,review_id,kind,key,body) SELECT ?,?,?,mapping."+mapping.key+"::text,to_jsonb(mapping)-'pairing_id'-'source_fingerprint' FROM "+mapping.table+" mapping WHERE pairing_id=? AND source_fingerprint=? ON CONFLICT DO NOTHING", job.ID, job.Review.ID, mapping.kind, job.PairingID, job.Review.Inventory.Fingerprint).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *store) recheckJobMappingsTx(tx *gorm.DB, job transfer.Job, challenge string) error {
	type saved struct {
		Kind string
		Body json.RawMessage
	}
	mappings := []saved{}
	if err := tx.Raw("SELECT kind,body FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? ORDER BY kind,key", job.ID, job.Review.ID).Scan(&mappings).Error; err != nil {
		return err
	}
	comparisons := []transfer.IdentityComparison{}
	for _, mapping := range mappings {
		if mapping.Kind != "identity" {
			continue
		}
		var value struct {
			IdentityTag        string    `json:"identity_tag"`
			SubjectTag         string    `json:"subject_tag"`
			ExternalTag        string    `json:"external_tag"`
			ProviderBinding    string    `json:"provider_binding"`
			SourceProviderID   uuid.UUID `json:"source_provider_id"`
			IncomingMembership bool      `json:"incoming_membership"`
		}
		if json.Unmarshal(mapping.Body, &value) != nil {
			return transfer.ErrIntegrity
		}
		comparisons = append(comparisons, transfer.IdentityComparison{IdentityTag: value.IdentityTag, SubjectTag: value.SubjectTag, ExternalTag: value.ExternalTag, ProviderBinding: value.ProviderBinding, ProviderID: value.SourceProviderID, IncomingMembership: value.IncomingMembership})
	}
	compared, err := compareIdentityBatchTx(tx, challenge, comparisons)
	if err != nil {
		return err
	}
	matches := map[string]identityMatch{}
	for index, value := range comparisons {
		matches[value.IdentityTag] = compared[index]
	}
	for _, mapping := range mappings {
		switch mapping.Kind {
		case "identity":
			var expected struct {
				IdentityTag        string     `json:"identity_tag"`
				SubjectTag         string     `json:"subject_tag"`
				ExternalTag        string     `json:"external_tag"`
				ProviderBinding    string     `json:"provider_binding"`
				SourceProviderID   uuid.UUID  `json:"source_provider_id"`
				DestinationID      *uuid.UUID `json:"destination_id"`
				IncomingMembership bool       `json:"incoming_membership"`
			}
			if json.Unmarshal(mapping.Body, &expected) != nil {
				return transfer.ErrIntegrity
			}
			matched, ok := matches[expected.IdentityTag]
			if !ok {
				return transfer.ErrIntegrity
			}
			current, conflict := matched.ID, matched.Conflict
			destination := uuid.Nil
			if expected.DestinationID != nil {
				destination = *expected.DestinationID
			}
			if conflict || current != destination {
				return transfer.ErrStale
			}
			if current != uuid.Nil && expected.IncomingMembership {
				if r.accessOwner == nil {
					return transfer.ErrBlocked
				}
				ambiguous, err := r.accessOwner.TeamTransferOAuthAmbiguousTx(tx.Statement.Context, tx, current)
				if err != nil {
					return err
				}
				if ambiguous {
					return transfer.ErrStale
				}
			}
		case "group":
			var expected struct {
				ProviderBinding        string    `json:"provider_binding"`
				SourceProviderID       uuid.UUID `json:"source_provider_id"`
				GroupTag               string    `json:"group_tag"`
				DestinationFingerprint string    `json:"destination_fingerprint"`
			}
			if json.Unmarshal(mapping.Body, &expected) != nil {
				return transfer.ErrIntegrity
			}
			fingerprint, conflict, err := r.compareGroupTx(tx.Statement.Context, tx, challenge, transfer.GroupComparison{ProviderID: expected.SourceProviderID, ProviderBinding: expected.ProviderBinding, GroupTag: expected.GroupTag})
			if err != nil {
				return err
			}
			if conflict || fingerprint != expected.DestinationFingerprint {
				return transfer.ErrStale
			}
		case "embedding":
			var expected struct {
				SourceID      uuid.UUID                    `json:"source_id"`
				DestinationID uuid.UUID                    `json:"destination_id"`
				Definition    transfer.EmbeddingDefinition `json:"definition"`
			}
			if json.Unmarshal(mapping.Body, &expected) != nil {
				return transfer.ErrIntegrity
			}
			current, err := embeddingDefinitionTx(tx, expected.DestinationID)
			if errors.Is(err, sql.ErrNoRows) {
				if expected.DestinationID != expected.SourceID {
					return transfer.ErrStale
				}
				continue
			}
			if err != nil {
				return err
			}
			if !sameEmbeddingDefinition(current, expected.Definition) {
				return transfer.ErrStale
			}
		default:
			return transfer.ErrIntegrity
		}
	}
	return nil
}

func lockPublicationMappingsTx(tx *gorm.DB, job transfer.Job) error {
	for _, relation := range []struct {
		table, query string
		reviewScoped bool
	}{
		{"sso_providers", `SELECT COALESCE(NULLIF(mapping->>'destination_id','00000000-0000-0000-0000-000000000000'),mapping->>'source_id')::uuid FROM team_transfer_jobs job CROSS JOIN LATERAL jsonb_array_elements(job.body->'review'->'mappings') mapping WHERE job.id=?`, false},
		{"sso_identities", `SELECT (body->>'destination_id')::uuid FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='identity' AND body->>'destination_id' IS NOT NULL`, true},
		{"actor_identities", `SELECT (body->>'destination_id')::uuid FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='identity' AND body->>'destination_id' IS NOT NULL`, true},
	} {
		var ids []uuid.UUID
		args := []any{job.ID}
		if relation.reviewScoped {
			args = append(args, job.Review.ID)
		}
		if err := tx.Raw("SELECT id FROM "+relation.table+" WHERE id IN ("+relation.query+") ORDER BY id FOR KEY SHARE", args...).Scan(&ids).Error; err != nil {
			return err
		}
	}
	return nil
}
