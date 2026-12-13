package postgres

import (
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type identityMatch struct {
	ID       uuid.UUID
	Conflict bool
}

func compareIdentityBatchTx(tx *gorm.DB, challenge string, incoming []transfer.IdentityComparison) ([]identityMatch, error) {
	result := make([]identityMatch, len(incoming))
	if len(incoming) == 0 {
		return result, nil
	}
	identities, subjects, externals := map[string][]int{}, map[string][]int{}, map[string][]int{}
	for index, item := range incoming {
		if len(item.IdentityTag) != 64 || len(item.SubjectTag) != 64 || len(item.ExternalTag) != 64 || len(item.ProviderBinding) != 64 || item.ProviderID == uuid.Nil {
			return nil, transfer.ErrInvalid
		}
		identities[item.IdentityTag] = append(identities[item.IdentityTag], index)
		subjects[item.ProviderBinding+item.SubjectTag] = append(subjects[item.ProviderBinding+item.SubjectTag], index)
		externals[item.ProviderBinding+item.ExternalTag] = append(externals[item.ProviderBinding+item.ExternalTag], index)
	}
	bindings := map[uuid.UUID]string{}
	counts := map[string]int{}
	rows, err := tx.Raw("SELECT id,jsonb_build_array(kind,issuer_url,tenant_id,identity_claim,client_id)::text FROM sso_providers WHERE retired_at IS NULL ORDER BY id").Rows()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			rows.Close()
			return nil, err
		}
		binding := comparisonTag(challenge, "sso_providers", "binding", value)
		bindings[id] = binding
		counts[binding]++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for index, item := range incoming {
		if counts[item.ProviderBinding] > 1 {
			result[index].Conflict = true
		}
	}
	rows, err = tx.Raw(`SELECT identity.id,identity.provider_id,identity.subject,identity.external_id,
        COALESCE(actor.kind='human' AND actor.provider=identity.provider_id::text AND actor.subject=identity.subject AND
            EXISTS(SELECT 1 FROM identity_external_links link WHERE link.identity_id=identity.id AND link.provider=identity.provider_id::text AND link.external_id=identity.external_id),false)
        FROM sso_identities identity LEFT JOIN actor_identities actor ON actor.id=identity.id ORDER BY identity.id`).Rows()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, provider uuid.UUID
		var subject, external string
		var consistent bool
		if err := rows.Scan(&id, &provider, &subject, &external, &consistent); err != nil {
			rows.Close()
			return nil, err
		}
		binding := bindings[provider]
		identityTag := comparisonTag(challenge, "sso_identities", "identity", id.String())
		subjectTag := comparisonTag(challenge, binding, "subject", subject)
		externalTag := comparisonTag(challenge, binding, "external", external)
		candidates := map[int]bool{}
		for _, index := range identities[identityTag] {
			candidates[index] = true
		}
		for _, index := range subjects[binding+subjectTag] {
			candidates[index] = true
		}
		for _, index := range externals[binding+externalTag] {
			candidates[index] = true
		}
		for index := range candidates {
			item := incoming[index]
			sameID := identityTag == item.IdentityTag
			if binding != item.ProviderBinding {
				if sameID {
					result[index].Conflict = true
				}
				continue
			}
			sameSubject, sameExternal := subjectTag == item.SubjectTag, externalTag == item.ExternalTag
			if sameSubject != sameExternal || sameID && !sameSubject {
				result[index].Conflict = true
				continue
			}
			if sameSubject {
				if result[index].ID != uuid.Nil && result[index].ID != id {
					result[index].Conflict = true
				}
				result[index].ID = id
				if !consistent {
					result[index].Conflict = true
				}
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.Raw("SELECT id FROM actor_identities ORDER BY id").Rows()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		for _, index := range identities[comparisonTag(challenge, "sso_identities", "identity", id.String())] {
			if result[index].ID == uuid.Nil {
				result[index].Conflict = true
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return result, nil
}
