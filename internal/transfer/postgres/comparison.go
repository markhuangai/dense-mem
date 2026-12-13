package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type comparisonCursor struct {
	Team        uuid.UUID       `json:"team"`
	Section     int             `json:"section"`
	Fingerprint string          `json:"fingerprint"`
	Challenge   string          `json:"challenge"`
	Key         json.RawMessage `json:"key"`
	Expires     time.Time       `json:"expires"`
}

func rowKey(row json.RawMessage, columns []string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(row, &fields); err != nil {
		return nil, err
	}
	key := map[string]json.RawMessage{}
	for _, column := range columns {
		value, ok := fields[column]
		if !ok {
			return nil, transfer.ErrIntegrity
		}
		key[column] = value
	}
	return json.Marshal(key)
}

func comparisonTag(challenge, name, kind, value string) string {
	return transfer.Digest([]byte(challenge + ":" + name + ":" + kind + ":" + value))
}

func tagsForRow(challenge string, item relation, row json.RawMessage, columns []string, source bool) ([]string, error) {
	for _, column := range columns {
		if column == "team_id" {
			return nil, nil
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(row, &fields); err != nil {
		return nil, err
	}
	values := make([]string, len(columns))
	for index, column := range columns {
		value, ok := fields[column]
		if !ok {
			return nil, transfer.ErrIntegrity
		}
		values[index] = string(value)
	}
	result := []string{comparisonTag(challenge, item.Name, "primary", "["+strings.Join(values, ", ")+"]")}
	if item.Name == "sso_providers" || item.Name == "sso_identities" || item.Name == "identity_external_links" || item.Name == "embedding_contracts" {
		return nil, nil
	}
	if item.Name == "actor_identities" && source && string(fields["kind"]) == `"human"` {
		return nil, nil
	}
	if item.Name == "credentials" {
		var fields struct {
			Prefix string `json:"key_prefix"`
			Kind   string `json:"kind"`
		}
		if err := json.Unmarshal(row, &fields); err != nil {
			return nil, err
		}
		if fields.Kind != "api_key" {
			return result, nil
		}
		if len(fields.Prefix) != 12 && len(fields.Prefix) != 24 {
			return nil, transfer.ErrIntegrity
		}
		result = append(result, comparisonTag(challenge, "credentials", "lookup_exact", fields.Prefix))
		kind := "lookup_with_legacy"
		if (source && len(fields.Prefix) == 12) || (!source && len(fields.Prefix) == 24) {
			kind = "lookup_with_current"
		}
		result = append(result, comparisonTag(challenge, "credentials", kind, fields.Prefix[:12]))
	}
	return result, nil
}

func (r *store) CompareSource(ctx context.Context, team uuid.UUID, challenge string, page transfer.Comparison) (*transfer.Comparison, error) {
	if page.Section < 0 || page.Section >= len(inventory) || len(page.Fingerprint) != 64 {
		return nil, transfer.ErrInvalid
	}
	identity, err := r.Identity(ctx)
	if err != nil {
		return nil, err
	}
	cursor := comparisonCursor{Team: team, Section: page.Section, Fingerprint: page.Fingerprint, Challenge: challenge, Key: json.RawMessage(`{}`), Expires: time.Now().UTC().Add(transfer.GrantTTL)}
	if page.Cursor != "" {
		raw, err := transfer.Decrypt(identity, page.Cursor)
		if err != nil {
			return nil, err
		}
		if err := transfer.Verify(identity.Public, string(raw), &cursor); err != nil {
			return nil, err
		}
		if cursor.Team != team || cursor.Section != page.Section || cursor.Fingerprint != page.Fingerprint || cursor.Challenge != challenge || !cursor.Expires.After(time.Now().UTC()) {
			return nil, transfer.ErrStale
		}
	}
	result := &transfer.Comparison{Section: page.Section, Cursor: page.Cursor, Fingerprint: page.Fingerprint, Tags: []string{}, Identities: []transfer.IdentityComparison{}}
	err = r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		item := inventory[page.Section]
		columns, err := primaryColumns(tx, item.Name)
		if err != nil {
			return err
		}
		for _, column := range columns {
			if column == "team_id" {
				return nil
			}
		}
		query, args, err := rowQuery(tx, item, cursor.Key, transfer.ComparisonPageRows)
		if err != nil {
			return err
		}
		rows, err := tx.Raw(query, append([]any{team}, args...)...).Rows()
		if err != nil {
			return err
		}
		count := 0
		identities := []json.RawMessage{}
		groups := []json.RawMessage{}
		for rows.Next() {
			var projected, full string
			if err := rows.Scan(&projected, &full); err != nil {
				rows.Close()
				return err
			}
			tags, err := tagsForRow(challenge, item, json.RawMessage(full), columns, true)
			if err != nil {
				rows.Close()
				return err
			}
			result.Tags = append(result.Tags, tags...)
			if item.Name == "sso_identities" {
				identities = append(identities, json.RawMessage(full))
			}
			if item.Name == "sso_group_mappings" {
				groups = append(groups, json.RawMessage(full))
			}
			cursor.Key, err = rowKey(json.RawMessage(full), columns)
			if err != nil {
				rows.Close()
				return err
			}
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		type sourceIdentity struct {
			ID         uuid.UUID `json:"id"`
			ProviderID uuid.UUID `json:"provider_id"`
			Subject    string    `json:"subject"`
			ExternalID string    `json:"external_id"`
		}
		sourceIdentities := make([]sourceIdentity, len(identities))
		sourceIDs := make([]string, len(identities))
		for index, raw := range identities {
			if err := json.Unmarshal(raw, &sourceIdentities[index]); err != nil {
				return err
			}
			sourceIDs[index] = sourceIdentities[index].ID.String()
		}
		memberships := []uuid.UUID{}
		if len(sourceIDs) > 0 {
			if err := tx.Raw("SELECT membership.actor_identity_id FROM team_memberships membership JOIN actor_identities actor ON actor.id=membership.actor_identity_id JOIN sso_providers provider ON provider.id=membership.sso_provider_id WHERE membership.team_id=? AND membership.actor_identity_id=ANY(?::uuid[]) AND membership.status='active' AND NOT membership.transfer_access_denied AND membership.sso_entitlement_status='active' AND actor.active AND provider.enabled AND provider.retired_at IS NULL", team, pq.Array(sourceIDs)).Scan(&memberships).Error; err != nil {
				return err
			}
		}
		incomingMemberships := map[uuid.UUID]bool{}
		for _, id := range memberships {
			incomingMemberships[id] = true
		}
		bindings := map[uuid.UUID]string{}
		for _, item := range sourceIdentities {
			binding, ok := bindings[item.ProviderID]
			if !ok {
				binding, err = providerBindingTx(tx, challenge, item.ProviderID)
				if err != nil {
					return err
				}
				bindings[item.ProviderID] = binding
			}
			result.Identities = append(result.Identities, transfer.IdentityComparison{IncomingMembership: incomingMemberships[item.ID], IdentityTag: comparisonTag(challenge, "sso_identities", "identity", item.ID.String()), SubjectTag: comparisonTag(challenge, binding, "subject", item.Subject), ExternalTag: comparisonTag(challenge, binding, "external", item.ExternalID), ProviderID: item.ProviderID, ProviderBinding: binding})
		}
		for _, raw := range groups {
			var group struct {
				ProviderID uuid.UUID  `json:"provider_id"`
				GroupID    string     `json:"group_id"`
				Enabled    bool       `json:"enabled"`
				RetiredAt  *time.Time `json:"retired_at"`
			}
			if err := json.Unmarshal(raw, &group); err != nil {
				return err
			}
			if !group.Enabled || group.RetiredAt != nil {
				continue
			}
			binding, err := providerBindingTx(tx, challenge, group.ProviderID)
			if err != nil {
				return err
			}
			result.Groups = append(result.Groups, transfer.GroupComparison{ProviderID: group.ProviderID, ProviderBinding: binding, GroupTag: comparisonTag(challenge, binding, "group", group.GroupID)})
		}
		if count == transfer.ComparisonPageRows {
			cursor.Expires = time.Now().UTC().Add(transfer.GrantTTL)
			signed, err := transfer.Sign(identity, cursor)
			if err != nil {
				return err
			}
			result.NextCursor, err = transfer.EncryptTo(identity.Public, []byte(signed))
			if err != nil {
				return err
			}
		}
		return nil
	})
	return result, storageError(err)
}

func (r *store) CompareDestination(ctx context.Context, challenge string, page transfer.Comparison) ([]transfer.Finding, error) {
	if page.Section < 0 || page.Section >= len(inventory) || len(page.Tags) > 3*transfer.ComparisonPageRows || len(page.Identities) > transfer.ComparisonPageRows || len(page.Groups) > transfer.ComparisonPageRows || (len(page.Groups) > 0 && inventory[page.Section].Name != "sso_group_mappings") || (len(page.Identities) > 0 && inventory[page.Section].Name != "sso_identities") {
		return nil, transfer.ErrInvalid
	}
	findings := []transfer.Finding{}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var pairingID uuid.UUID
		if err := tx.Raw("SELECT id FROM team_transfer_pairings WHERE direction='destination' AND body->'request'->>'challenge'=? AND NOT revoked AND expires_at>clock_timestamp()", challenge).Row().Scan(&pairingID); err != nil {
			return err
		}
		item := inventory[page.Section]
		wanted := map[string]bool{}
		for _, tag := range page.Tags {
			if len(tag) != 64 {
				return transfer.ErrInvalid
			}
			wanted[tag] = true
		}
		if len(wanted) > 0 {
			columns, err := primaryColumns(tx, item.Name)
			if err != nil {
				return err
			}
			rows, err := tx.Raw("SELECT " + comparisonProjection(item, columns) + " FROM " + pq.QuoteIdentifier(item.Name) + " t").Rows()
			if err != nil {
				return err
			}
			for rows.Next() {
				var body string
				if err := rows.Scan(&body); err != nil {
					rows.Close()
					return err
				}
				tags, err := tagsForRow(challenge, item, json.RawMessage(body), columns, false)
				if err != nil {
					rows.Close()
					return err
				}
				for _, tag := range tags {
					if wanted[tag] {
						findings = append(findings, transfer.Finding{Code: "identifier_conflict_" + item.Name, Level: "blocked", Message: "An incoming identifier conflicts with existing destination data.", Remedy: "Resolve the conflict without merging or overwriting existing records."})
						break
					}
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		for _, tag := range page.Tags {
			if err := tx.Exec("INSERT INTO team_transfer_comparisons(pairing_id,source_fingerprint,section,tag,expires_at) VALUES(?,?,?,?,clock_timestamp()+interval '24 hours') ON CONFLICT(pairing_id,source_fingerprint,section,tag) DO UPDATE SET expires_at=EXCLUDED.expires_at", pairingID, page.Fingerprint, page.Section, tag).Error; err != nil {
				return err
			}
		}
		matches, err := compareIdentityBatchTx(tx, challenge, page.Identities)
		if err != nil {
			return err
		}
		for index, identity := range page.Identities {
			id, conflict := matches[index].ID, matches[index].Conflict
			if identity.IncomingMembership && id != uuid.Nil {
				if r.accessOwner == nil {
					return transfer.ErrBlocked
				}
				ambiguous, err := r.accessOwner.TeamTransferOAuthAmbiguousTx(ctx, tx, id)
				if err != nil {
					return err
				}
				if ambiguous {
					findings = append(findings, transfer.Finding{Code: "oauth_team_claim_required", Level: "blocked", Message: "An existing external OAuth user would gain a second team without a signed team selector.", Remedy: "Configure and verify the destination provider's team claim, then repeat review."})
				}
			}
			if conflict {
				findings = append(findings, transfer.Finding{Code: "identity_conflict", Level: "blocked", Message: "An existing identity has inconsistent provider, subject or external identity links.", Remedy: "Resolve the identity links locally and repeat compatibility review."})
			}
			if err := tx.Exec("INSERT INTO team_transfer_identity_mappings(pairing_id,source_fingerprint,identity_tag,subject_tag,external_tag,provider_binding,source_provider_id,destination_id,incoming_membership) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(pairing_id,source_fingerprint,identity_tag) DO UPDATE SET subject_tag=EXCLUDED.subject_tag,external_tag=EXCLUDED.external_tag,provider_binding=EXCLUDED.provider_binding,source_provider_id=EXCLUDED.source_provider_id,destination_id=EXCLUDED.destination_id,incoming_membership=EXCLUDED.incoming_membership", pairingID, page.Fingerprint, identity.IdentityTag, identity.SubjectTag, identity.ExternalTag, identity.ProviderBinding, identity.ProviderID, nullableUUID(id), identity.IncomingMembership).Error; err != nil {
				return err
			}
		}
		for _, group := range page.Groups {
			fingerprint, conflict, err := r.compareGroupTx(ctx, tx, challenge, group)
			if err != nil {
				return err
			}
			if conflict {
				findings = append(findings, transfer.Finding{Code: "directory_mapping_conflict", Level: "blocked", Message: "An incoming group mapping would replace a destination directory binding.", Remedy: "Resolve the directory plan locally without changing existing teams, then repeat compatibility review."})
			}
			if err := tx.Exec("INSERT INTO team_transfer_group_comparisons(pairing_id,source_fingerprint,provider_binding,source_provider_id,group_tag,destination_fingerprint) VALUES(?,?,?,?,?,?) ON CONFLICT(pairing_id,source_fingerprint,provider_binding,group_tag) DO UPDATE SET destination_fingerprint=EXCLUDED.destination_fingerprint", pairingID, page.Fingerprint, group.ProviderBinding, group.ProviderID, group.GroupTag, fingerprint).Error; err != nil {
				return err
			}
		}
		saved, err := comparisonProgressTx(tx, pairingID, page.Fingerprint, page.Section)
		if err != nil {
			return err
		}
		if saved.Context != page.Context || page.Cursor == "" {
			saved = &transfer.ComparisonCheckpoint{}
		}
		found := map[string]bool{}
		combined := []transfer.Finding{}
		for _, finding := range append(saved.Findings, findings...) {
			if !found[finding.Code] {
				found[finding.Code] = true
				combined = append(combined, finding)
			}
		}
		checkpoint := transfer.ComparisonCheckpoint{Cursor: page.NextCursor, Complete: page.NextCursor == "", Findings: combined, Context: page.Context}
		body, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		return tx.Exec("INSERT INTO team_transfer_comparison_progress(pairing_id,source_fingerprint,section,body,expires_at) VALUES(?,?,?,?::jsonb,clock_timestamp()+interval '24 hours') ON CONFLICT(pairing_id,source_fingerprint,section) DO UPDATE SET body=EXCLUDED.body,expires_at=EXCLUDED.expires_at", pairingID, page.Fingerprint, page.Section, string(body)).Error
	})
	return findings, storageError(err)
}

func providerBindingTx(tx *gorm.DB, challenge string, id uuid.UUID) (string, error) {
	var binding string
	err := tx.Raw(`SELECT jsonb_build_array(kind,issuer_url,tenant_id,identity_claim,client_id)::text FROM sso_providers WHERE id=?`, id).Row().Scan(&binding)
	return comparisonTag(challenge, "sso_providers", "binding", binding), err
}

func compareIdentityTx(tx *gorm.DB, challenge string, incoming transfer.IdentityComparison) (uuid.UUID, bool, error) {
	matches, err := compareIdentityBatchTx(tx, challenge, []transfer.IdentityComparison{incoming})
	if err != nil {
		return uuid.Nil, false, err
	}
	return matches[0].ID, matches[0].Conflict, nil
}

func (r *store) recheckIdentityMappingsTx(tx *gorm.DB, pairing uuid.UUID, challenge, fingerprint string) error {
	rows, err := tx.Raw("SELECT identity_tag,subject_tag,external_tag,provider_binding,source_provider_id,destination_id,incoming_membership FROM team_transfer_identity_mappings WHERE pairing_id=? AND source_fingerprint=? ORDER BY identity_tag", pairing, fingerprint).Rows()
	if err != nil {
		return err
	}
	type saved struct {
		comparison transfer.IdentityComparison
		id         uuid.NullUUID
	}
	values := []saved{}
	for rows.Next() {
		var value saved
		if err := rows.Scan(&value.comparison.IdentityTag, &value.comparison.SubjectTag, &value.comparison.ExternalTag, &value.comparison.ProviderBinding, &value.comparison.ProviderID, &value.id, &value.comparison.IncomingMembership); err != nil {
			rows.Close()
			return err
		}
		values = append(values, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	comparisons := make([]transfer.IdentityComparison, len(values))
	for index, value := range values {
		comparisons[index] = value.comparison
	}
	matches, err := compareIdentityBatchTx(tx, challenge, comparisons)
	if err != nil {
		return err
	}
	for index, value := range values {
		id, conflict := matches[index].ID, matches[index].Conflict
		if conflict || id != value.id.UUID {
			return transfer.ErrStale
		}
		if value.comparison.IncomingMembership && id != uuid.Nil {
			if r.accessOwner == nil {
				return transfer.ErrBlocked
			}
			ambiguous, err := r.accessOwner.TeamTransferOAuthAmbiguousTx(tx.Statement.Context, tx, id)
			if err != nil {
				return err
			}
			if ambiguous {
				return transfer.ErrStale
			}
		}
	}
	return r.recheckGroupsTx(tx, pairing, challenge, fingerprint)
}

func compareReservedTx(tx *gorm.DB, pairing uuid.UUID, challenge, fingerprint string) error {
	findings, err := reservedComparisonFindingsTx(tx, pairing, challenge, fingerprint)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return transfer.ErrStale
	}
	return nil
}

func reservedComparisonFindingsTx(tx *gorm.DB, pairing uuid.UUID, challenge, fingerprint string) ([]transfer.Finding, error) {
	findings := []transfer.Finding{}
	for section, item := range inventory {
		var tags []string
		if err := tx.Raw("SELECT tag FROM team_transfer_comparisons WHERE pairing_id=? AND source_fingerprint=? AND section=? AND expires_at>clock_timestamp()", pairing, fingerprint, section).Scan(&tags).Error; err != nil {
			return nil, err
		}
		if len(tags) == 0 {
			continue
		}
		wanted := map[string]bool{}
		for _, tag := range tags {
			wanted[tag] = true
		}
		columns, err := primaryColumns(tx, item.Name)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Raw("SELECT " + comparisonProjection(item, columns) + " FROM " + pq.QuoteIdentifier(item.Name) + " t").Rows()
		if err != nil {
			return nil, err
		}
		conflict := false
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				rows.Close()
				return nil, err
			}
			local, err := tagsForRow(challenge, item, json.RawMessage(body), columns, false)
			if err != nil {
				rows.Close()
				return nil, err
			}
			for _, tag := range local {
				if wanted[tag] {
					conflict = true
					break
				}
			}
			if conflict {
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if conflict {
			findings = append(findings, transfer.Finding{Code: "identifier_conflict_" + item.Name, Level: "blocked", Message: "An incoming identifier conflicts with existing destination data.", Remedy: "Resolve the conflict without merging or overwriting existing records."})
		}
	}
	return findings, nil
}

func (r *store) ReviewComparisons(ctx context.Context, pairing uuid.UUID, challenge, fingerprint string) ([]transfer.Finding, error) {
	var findings []transfer.Finding
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		findings, err = reservedComparisonFindingsTx(tx, pairing, challenge, fingerprint)
		return err
	})
	return findings, storageError(err)
}

func comparisonProjection(item relation, columns []string) string {
	fields := append([]string(nil), columns...)
	if item.Name == "credentials" {
		fields = append(fields, "kind", "key_prefix")
	}
	if item.Name == "actor_identities" {
		fields = append(fields, "kind")
	}
	values := make([]string, 0, 2*len(fields))
	for _, column := range fields {
		values = append(values, "'"+column+"'", "t."+pq.QuoteIdentifier(column))
	}
	return "jsonb_build_object(" + strings.Join(values, ",") + ")::text"
}

func lockTransferReservationsTx(tx *gorm.DB) error {
	if err := tx.Exec("SELECT set_config('lock_timeout','5s',true)").Error; err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(28130002)").Error
}

func (r *store) compareGroupTx(ctx context.Context, tx *gorm.DB, challenge string, group transfer.GroupComparison) (string, bool, error) {
	if group.ProviderID == uuid.Nil || len(group.ProviderBinding) != 64 || len(group.GroupTag) != 64 {
		return "", false, transfer.ErrInvalid
	}
	if r.accessOwner == nil {
		return "", false, transfer.ErrBlocked
	}
	var providers []uuid.UUID
	if err := tx.Raw("SELECT id FROM sso_providers WHERE retired_at IS NULL ORDER BY id").Scan(&providers).Error; err != nil {
		return "", false, err
	}
	matched := uuid.Nil
	for _, provider := range providers {
		binding, err := providerBindingTx(tx, challenge, provider)
		if err != nil {
			return "", false, err
		}
		if binding == group.ProviderBinding {
			if matched != uuid.Nil {
				return transfer.Digest([]byte("ambiguous_provider")), true, nil
			}
			matched = provider
		}
	}
	if matched == uuid.Nil {
		return transfer.Digest([]byte("new_provider")), false, nil
	}
	return r.accessOwner.CheckTeamTransferDirectoryTx(ctx, tx, matched, func(value string) bool {
		return comparisonTag(challenge, group.ProviderBinding, "group", value) == group.GroupTag
	})
}

func (r *store) recheckGroupsTx(tx *gorm.DB, pairing uuid.UUID, challenge, fingerprint string) error {
	type saved struct {
		SourceProviderID                                  uuid.UUID
		ProviderBinding, GroupTag, DestinationFingerprint string
	}
	groups := []saved{}
	if err := tx.Raw("SELECT source_provider_id,provider_binding,group_tag,destination_fingerprint FROM team_transfer_group_comparisons WHERE pairing_id=? AND source_fingerprint=? ORDER BY provider_binding,group_tag", pairing, fingerprint).Scan(&groups).Error; err != nil {
		return err
	}
	for _, group := range groups {
		current, conflict, err := r.compareGroupTx(tx.Statement.Context, tx, challenge, transfer.GroupComparison{ProviderID: group.SourceProviderID, ProviderBinding: group.ProviderBinding, GroupTag: group.GroupTag})
		if err != nil {
			return err
		}
		if conflict || current != group.DestinationFingerprint {
			return transfer.ErrStale
		}
	}
	return nil
}

func comparisonProgressTx(tx *gorm.DB, pairing uuid.UUID, fingerprint string, section int) (*transfer.ComparisonCheckpoint, error) {
	var body []byte
	err := tx.Raw("SELECT body FROM team_transfer_comparison_progress WHERE pairing_id=? AND source_fingerprint=? AND section=? AND expires_at>clock_timestamp()", pairing, fingerprint, section).Row().Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return &transfer.ComparisonCheckpoint{}, nil
	}
	if err != nil {
		return nil, err
	}
	var checkpoint transfer.ComparisonCheckpoint
	if json.Unmarshal(body, &checkpoint) != nil {
		return nil, transfer.ErrIntegrity
	}
	return &checkpoint, nil
}

func (r *store) ComparisonProgress(ctx context.Context, pairing uuid.UUID, fingerprint, destination string, section int) (*transfer.ComparisonCheckpoint, error) {
	if section < 0 || section >= len(inventory) || len(fingerprint) != 64 {
		return nil, transfer.ErrInvalid
	}
	var result *transfer.ComparisonCheckpoint
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		result, err = comparisonProgressTx(tx, pairing, fingerprint, section)
		return err
	})
	if err == nil && (result.Context != destination || len(result.Findings) > 0) {
		return &transfer.ComparisonCheckpoint{}, nil
	}
	return result, storageError(err)
}
