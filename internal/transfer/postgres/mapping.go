package postgres

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func mapRecordTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job, name string, raw json.RawMessage) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false, err
	}
	set := func(field string, value any) error {
		encoded, err := json.Marshal(value)
		if err == nil {
			fields[field] = encoded
		}
		return err
	}
	identifier := func(field string) uuid.UUID { var id uuid.UUID; _ = json.Unmarshal(fields[field], &id); return id }
	providerID := func(source uuid.UUID) uuid.UUID {
		for _, mapping := range job.Review.Mappings {
			if mapping.SourceID == source {
				if mapping.DestinationID != uuid.Nil {
					return mapping.DestinationID
				}
				return source
			}
		}
		return uuid.Nil
	}
	pairing, err := pairingTx(tx, job.PairingID, false)
	if err != nil {
		return nil, false, err
	}
	identityID := func(source uuid.UUID) (uuid.UUID, error) {
		if source == uuid.Nil {
			return uuid.Nil, nil
		}
		var destination uuid.NullUUID
		err := tx.Raw("SELECT (body->>'destination_id')::uuid FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='identity' AND key=?", job.ID, job.Review.ID, comparisonTag(pairing.Request.Challenge, "sso_identities", "identity", source.String())).Row().Scan(&destination)
		if errors.Is(err, sql.ErrNoRows) {
			return source, nil
		}
		if err != nil {
			return uuid.Nil, err
		}
		if destination.Valid {
			return destination.UUID, nil
		}
		return source, nil
	}
	if name == "team_memberships" {
		var status, entitlement string
		var inherited bool
		if json.Unmarshal(fields["status"], &status) != nil || json.Unmarshal(fields["transfer_access_denied"], &inherited) != nil {
			return nil, false, transfer.ErrIntegrity
		}
		if raw, ok := fields["sso_entitlement_status"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &entitlement); err != nil {
				return nil, false, transfer.ErrIntegrity
			}
		}
		actor, err := stagedSourceFieldsTx(tx, identity, job.ID, "actor_identities", identifier("actor_identity_id"))
		if err != nil {
			return nil, false, err
		}
		var active bool
		if json.Unmarshal(actor["active"], &active) != nil {
			return nil, false, transfer.ErrIntegrity
		}
		denied := inherited || status != "active" || !active
		provider := identifier("sso_provider_id")
		if provider != uuid.Nil {
			source, err := stagedSourceFieldsTx(tx, identity, job.ID, "sso_providers", provider)
			if err != nil {
				return nil, false, err
			}
			var enabled bool
			if json.Unmarshal(source["enabled"], &enabled) != nil {
				return nil, false, transfer.ErrIntegrity
			}
			denied = denied || !enabled || entitlement == "denied"
		}
		if err := set("transfer_access_denied", denied); err != nil {
			return nil, false, err
		}
	}
	if name == "embedding_contracts" {
		source := identifier("embedding_contract_id")
		mapped, err := mappedEmbeddingTx(tx, job, source)
		if err != nil {
			return nil, false, err
		}
		var exists bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM embedding_contracts WHERE embedding_contract_id=?)", mapped).Row().Scan(&exists); err != nil {
			return nil, false, err
		}
		if exists {
			return nil, true, nil
		}
		if mapped != source {
			return nil, false, transfer.ErrStale
		}
		if err := set("lifecycle_state", "retired"); err != nil {
			return nil, false, err
		}
	}
	if name == "sso_providers" {
		id := identifier("id")
		mapped := providerID(id)
		if mapped == uuid.Nil {
			return nil, false, transfer.ErrIntegrity
		}
		for _, mapping := range job.Review.Mappings {
			if mapping.SourceID == id && mapping.DestinationID != uuid.Nil {
				return nil, true, nil
			}
		}
		if err := set("enabled", false); err != nil {
			return nil, false, err
		}
		if err := set("client_secret_env", ""); err != nil {
			return nil, false, err
		}
		if err := set("protected_resource_config", map[string]any{}); err != nil {
			return nil, false, err
		}
		if err := set("entitlement_lookup", nil); err != nil {
			return nil, false, err
		}
	}
	if name == "sso_identities" || name == "actor_identities" {
		id := identifier("id")
		mapped, err := identityID(id)
		if err != nil {
			return nil, false, err
		}
		var existing bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='identity' AND key=? AND body->>'destination_id' IS NOT NULL)", job.ID, job.Review.ID, comparisonTag(pairing.Request.Challenge, "sso_identities", "identity", id.String())).Row().Scan(&existing); err != nil {
			return nil, false, err
		}
		if mapped != id || existing {
			return nil, true, nil
		}
	}
	if name == "identity_external_links" {
		source := identifier("identity_id")
		mapped, err := identityID(source)
		if err != nil {
			return nil, false, err
		}
		var existing bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_mapping_snapshots WHERE job_id=? AND review_id=? AND kind='identity' AND key=? AND body->>'destination_id' IS NOT NULL)", job.ID, job.Review.ID, comparisonTag(pairing.Request.Challenge, "sso_identities", "identity", source.String())).Row().Scan(&existing); err != nil {
			return nil, false, err
		}
		if mapped != source || existing {
			return nil, true, nil
		}
	}
	for _, field := range []string{"actor_identity_id", "owner_identity_id", "canonical_identity_id", "identity_id"} {
		if _, ok := fields[field]; !ok {
			continue
		}
		source := identifier(field)
		mapped, err := identityID(source)
		if err != nil {
			return nil, false, err
		}
		if source != mapped {
			if err := set(field, mapped); err != nil {
				return nil, false, err
			}
		}
	}
	for _, field := range []string{"provider_id", "sso_provider_id"} {
		if _, ok := fields[field]; !ok {
			continue
		}
		source := identifier(field)
		if source == uuid.Nil {
			continue
		}
		mapped := providerID(source)
		if mapped == uuid.Nil {
			return nil, false, transfer.ErrIntegrity
		}
		if err := set(field, mapped); err != nil {
			return nil, false, err
		}
	}
	if name == "actor_identities" || name == "identity_external_links" {
		source := identifier("provider")
		if source != uuid.Nil {
			mapped := providerID(source)
			if mapped == uuid.Nil {
				return nil, false, transfer.ErrIntegrity
			}
			if err := set("provider", mapped.String()); err != nil {
				return nil, false, err
			}
		}
	}
	if name == "teams" {
		if err := set("name", job.Review.DestinationName); err != nil {
			return nil, false, err
		}
		if err := set("directory_managed", false); err != nil {
			return nil, false, err
		}
		for _, field := range []string{"directory_connector_id", "directory_group_id"} {
			if err := set(field, nil); err != nil {
				return nil, false, err
			}
		}
	}
	if name == "sso_group_mappings" {
		if err := set("origin", "manual"); err != nil {
			return nil, false, err
		}
		mappedProvider := identifier("provider_id")
		for _, mapping := range job.Review.Mappings {
			if mapping.SourceID == mappedProvider && mapping.DestinationID == uuid.Nil {
				if err := set("enabled", false); err != nil {
					return nil, false, err
				}
			}
		}
	}
	if name == "team_memberships" && identifier("sso_provider_id") != uuid.Nil {
		if err := set("sso_entitlement_status", "denied"); err != nil {
			return nil, false, err
		}
		if err := set("sso_last_entitlement_checked_at", nil); err != nil {
			return nil, false, err
		}
	}
	if name == "recall_heading_vectors" || name == "search_documents" || name == "topic_embeddings" || name == "topic_consolidation_assessments" {
		if err := mapSearchRecordTx(tx, job, name, fields); err != nil {
			return nil, false, err
		}
	}
	if name == "recall_heading_vectors" {
		var generation uuid.UUID
		if err := tx.Raw("SELECT COALESCE((SELECT search_index_generation_id FROM search_index_generations WHERE activation_state='active' AND embedding_contract_id=?),?::uuid)", identifier("embedding_contract_id"), identifier("search_index_generation_id")).Row().Scan(&generation); err != nil {
			return nil, false, err
		}
		if err := set("search_index_generation_id", generation); err != nil {
			return nil, false, err
		}
	}
	result, err := json.Marshal(fields)
	return result, false, err
}

func stagedSourceFieldsTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job uuid.UUID, name string, id uuid.UUID) (map[string]json.RawMessage, error) {
	var copyID string
	if err := tx.Raw("SELECT dense_mem_transfer_copy_key(?,jsonb_build_array(?::uuid))", name, id).Row().Scan(&copyID); err != nil {
		return nil, err
	}
	record, _, err := readStagedRecordTx(tx, identity, job, copyID)
	if err != nil {
		return nil, err
	}
	if record.Section != sectionFor(name) {
		return nil, transfer.ErrIntegrity
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(record.Row, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}
