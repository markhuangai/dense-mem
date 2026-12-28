//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const knownEvidenceSupportOwnershipMigrationBase int64 = 20260901020001

func insertKnownEvidenceSupportOwnershipFixture(t *testing.T, ctx context.Context, db *sql.DB, teamID, ownerID string) string {
	t.Helper()
	var spaceID string
	var generation int64
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id::text, generation
			FROM memory_spaces
			WHERE team_id = $1::uuid AND kind = 'team_shared'
			LIMIT 1
		`, teamID).Scan(&spaceID, &generation)
	}))
	entityA, entityB := uuid.NewString(), uuid.NewString()
	ingestID, fragmentID := uuid.NewString(), uuid.NewString()
	relationshipID, observationID, verificationID, supportID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	content := "Known evidence supports this relationship."
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO knowledge_ingests (team_id, ingest_id, owner_profile_id, space_id, space_generation, idempotency_key, request_hash, status, proposal, metadata) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, 'known-support-fixture', 'known-support-fixture', 'completed', '{}'::jsonb, '{}'::jsonb)`, []any{teamID, ingestID, ownerID, spaceID, generation}},
			{`INSERT INTO evidence_fragments (team_id, fragment_id, ingest_id, owner_profile_id, space_id, space_generation, evidence_index, content, content_hash, source_type, authority, source_ref, labels, metadata) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 0, $7, 'known-support-hash', 'manual', 'primary', '', ARRAY[]::text[], '{}'::jsonb)`, []any{teamID, fragmentID, ingestID, ownerID, spaceID, generation, content}},
			{`INSERT INTO entity_records (team_id, entity_id, entity_kind, identity_context, metadata, space_id, space_generation) VALUES ($1::uuid, $2::uuid, 'concept', '{}'::jsonb, '{}'::jsonb, $3::uuid, $4), ($1::uuid, $5::uuid, 'concept', '{}'::jsonb, '{}'::jsonb, $3::uuid, $4)`, []any{teamID, entityA, spaceID, generation, entityB}},
			{`INSERT INTO team_predicate_definitions (team_id, predicate_key, version, aliases, allowed_subject_kinds, allowed_object_kinds, relationship_kind, current_cardinality, lifecycle_state, origin, metadata) VALUES ($1::uuid, 'uses', 1, ARRAY[]::text[], ARRAY[]::text[], ARRAY[]::text[], 'state', 'many', 'active', 'built_in', '{}'::jsonb) ON CONFLICT DO NOTHING`, []any{teamID}},
			{`INSERT INTO relationship_records (team_id, relationship_id, owner_profile_id, semantic_group_key, subject_entity_id, predicate_key, predicate_version, object_entity_id, relationship_kind, current_cardinality, status, polarity, support_count, source_group_count, version, metadata, space_id, space_generation) VALUES ($1::uuid, $2::uuid, $3::uuid, 'known-support-group', $4::uuid, 'uses', 1, $5::uuid, 'state', 'many', 'active', '+', 1, 1, 1, '{}'::jsonb, $6::uuid, $7)`, []any{teamID, relationshipID, ownerID, entityA, entityB, spaceID, generation}},
			{`INSERT INTO relationship_observations (team_id, observation_id, relationship_id, ingest_id, owner_profile_id, subject_ref, original_predicate, object_ref, subject_entity_id, predicate_key, predicate_version, object_entity_id, polarity, evidence, metadata, space_id, space_generation) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'subject', 'uses', 'object', $6::uuid, 'uses', 1, $7::uuid, '+', '[]'::jsonb, '{}'::jsonb, $8::uuid, $9)`, []any{teamID, observationID, relationshipID, ingestID, ownerID, entityA, entityB, spaceID, generation}},
			{`INSERT INTO verification_events (team_id, verification_event_id, observation_id, owner_profile_id, evidence_verdict, rationale, metadata, space_id, space_generation) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'entailed', 'fixture', '{}'::jsonb, $5::uuid, $6)`, []any{teamID, verificationID, observationID, ownerID, spaceID, generation}},
			{`INSERT INTO relationship_evidence_supports (team_id, support_id, relationship_id, observation_id, verification_event_id, fragment_id, owner_profile_id, source_group_key, span_start, span_end, quote, authority, metadata, space_id, space_generation) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::uuid, 'known-support-fixture', 0, 5, 'Known', 'primary', '{}'::jsonb, $8::uuid, $9)`, []any{teamID, supportID, relationshipID, observationID, verificationID, fragmentID, ownerID, spaceID, generation}},
		} {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	return supportID
}
