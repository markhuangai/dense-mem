//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

var evidenceOnlyRetainedTables = []string{"evidence_sources", "evidence_source_revisions", "evidence_exact_aliases", "evidence_occurrences", "evidence_fragments", "evidence_security_events", "evidence_security_signals", "evidence_quarantines", "evidence_lifecycle_operations", "evidence_lifecycle_events", "evidence_conflict_cases", "evidence_conflict_positions", "evidence_conflict_events"}

var evidenceOnlyResetTables = []string{"ontology_catalog_heads", "ontology_publications", "ontology_record_heads", "ontology_record_revisions", "ontology_source_dependencies", "ontology_revision_dependencies", "ontology_assessments", "ontology_draft_heads", "ontology_draft_revisions", "ontology_maintenance_sources", "ontology_maintenance_markers"}

func assertEvidenceOnlyOntologyReset(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, table := range evidenceOnlyResetTables {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteMigrationIdentifier(table)).Scan(&count); err != nil {
				return err
			}
			require.Zero(t, count, table)
		}
		var receipt []byte
		if err := tx.QueryRowContext(ctx, `SELECT metadata->'reset_ontology_counts' FROM v2_compatibility_markers WHERE marker_kind='evidence_only'`).Scan(&receipt); err != nil {
			return err
		}
		var counts map[string]int64
		require.NoError(t, json.Unmarshal(receipt, &counts))
		require.Len(t, counts, len(evidenceOnlyResetTables))
		for _, table := range evidenceOnlyResetTables {
			require.Contains(t, counts, table)
		}
		return nil
	}))
}

type evidenceOnlyMigrationFixture struct {
	team, owner, space, ingest, evidence, source, revision, occurrence string
	generation                                                         int64
}

func insertEvidenceOnlyMigrationFixture(t *testing.T, ctx context.Context, db *sql.DB, private bool) evidenceOnlyMigrationFixture {
	t.Helper()
	team, owner := insertMigrationTeamProfile(t, ctx, db)
	fixture := evidenceOnlyMigrationFixture{team: team, owner: owner, ingest: uuid.NewString(), evidence: uuid.NewString(), source: uuid.NewString(), revision: uuid.NewString()}
	fixture.occurrence = fixture.evidence
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		kind := "team_shared"
		if private {
			kind = "private"
		}
		if err := tx.QueryRowContext(ctx, `SELECT id::text,generation FROM memory_spaces WHERE team_id=$1::uuid AND kind=$2 ORDER BY id LIMIT 1`, team, kind).Scan(&fixture.space, &fixture.generation); err != nil {
			return err
		}
		digest := sha256.Sum256([]byte("Exact migration Evidence. 🧭"))
		hash := "sha256:" + hex.EncodeToString(digest[:])
		statements := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,space_generation,idempotency_key,request_hash,status,proposal,metadata) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,'legacy-remember-key','original-request-hash','completed','{"relationship_hints":[{"ref":"retired"}]}','{"contract_version":"dense-mem.v2.7.0"}')`, []any{team, fixture.ingest, owner, fixture.space, fixture.generation}},
			{`INSERT INTO evidence_sources(team_id,source_id,owner_profile_id,space_id,space_generation,source_key,source_kind,authority,metadata) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,'document://original','document','primary','{"source":"original"}')`, []any{team, fixture.source, owner, fixture.space, fixture.generation}},
			{`INSERT INTO evidence_source_revisions(team_id,source_revision_id,source_id,owner_profile_id,space_id,space_generation,revision_token,content_hash,envelope) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,'revision-1',$7,'{"exact":"original source envelope"}')`, []any{team, fixture.revision, fixture.source, owner, fixture.space, fixture.generation, hash}},
			{`UPDATE evidence_sources SET current_revision_id=$1::uuid,current_revision_token='revision-1' WHERE team_id=$2::uuid AND source_id=$3::uuid`, []any{fixture.revision, team, fixture.source}},
			{`INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,space_id,space_generation,source_id,source_revision_id,evidence_index,content,content_hash,source_type,authority,metadata) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7::uuid,$8::uuid,0,'Exact migration Evidence. 🧭',$9,'document','primary','{"original":"provenance"}')`, []any{team, fixture.evidence, fixture.ingest, owner, fixture.space, fixture.generation, fixture.source, fixture.revision, hash}},
			{`INSERT INTO evidence_security_events(team_id,fragment_id,ingest_id,owner_profile_id,occurrence_id,evidence_owner_profile_id,event_kind,decision,reason,space_id,space_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$4::uuid,'deterministic_scan','pass','original security admission',$6::uuid,$7)`, []any{team, fixture.evidence, fixture.ingest, owner, fixture.occurrence, fixture.space, fixture.generation}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	return fixture
}

func evidenceOnlyFingerprints(t *testing.T, ctx context.Context, db *sql.DB) map[string]string {
	t.Helper()
	result := map[string]string{}
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, table := range evidenceOnlyRetainedTables {
			var hash string
			query := fmt.Sprintf(`SELECT encode(sha256(convert_to(COALESCE(jsonb_agg(to_jsonb(row_value) ORDER BY to_jsonb(row_value)::text)::text,'[]'),'UTF8')),'hex') FROM %s row_value`, quoteMigrationIdentifier(table))
			if err := tx.QueryRowContext(ctx, query).Scan(&hash); err != nil {
				return err
			}
			result[table] = hash
		}
		return nil
	}))
	return result
}

func assertEvidenceOnlyCatalog(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT relname FROM pg_class WHERE relnamespace='public'::regnamespace
 AND relname ~ '^(entity_|value_|relationship_|predicate_|team_predicate_|hypothes|dream_|community_)'
 AND relname NOT IN ('community_placement_outcomes','community_placement_outcomes_pkey','community_placement_operation_idx','community_placement_topic_idx')
 ORDER BY relname`)
	require.NoError(t, err)
	var remaining []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		remaining = append(remaining, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Empty(t, remaining)
	var receipt []byte
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT metadata FROM v2_compatibility_markers WHERE marker_kind='evidence_only' AND version='dense-mem.v2.8.0' AND status='compatible'`).Scan(&receipt)
	}))
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(receipt, &metadata))
	require.Equal(t, true, metadata["retained_fingerprints_verified"])
	require.Equal(t, "committed", metadata["transaction_outcome"])
	var temporary int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_policy WHERE polname IN ('evidence_only_inventory_read','evidence_only_migration_repair','evidence_only_marker_insert')`).Scan(&temporary))
	require.Zero(t, temporary)
	var deleteAction string
	var deferrable, initiallyDeferred bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT confdeltype::text,condeferrable,condeferred FROM pg_constraint
 WHERE conrelid='evidence_sources'::regclass AND conname='evidence_sources_current_revision_fk'`).Scan(&deleteAction, &deferrable, &initiallyDeferred))
	require.Equal(t, "a", deleteAction)
	require.True(t, deferrable)
	require.False(t, initiallyDeferred)
}

func seedEvidenceOnlyOntology(t *testing.T, ctx context.Context, db *sql.DB, fixture evidenceOnlyMigrationFixture) {
	t.Helper()
	topic := topiccontract.Record{ID: uuid.NewString(), Version: 1, Kind: topiccontract.Topic,
		Definition: &topiccontract.Definition{Key: "retained-topic", Label: "Retained topic", Description: "Evidence organization survives graph removal"}}
	fingerprint, err := topiccontract.RecordFingerprintWithAcceptedSources(topic, nil)
	require.NoError(t, err)
	topic.Fingerprint = fingerprint
	source := topiccontract.SourceHandle{Kind: topiccontract.EvidenceSource, ID: fixture.evidence, Version: 1}
	assignment := topiccontract.Record{ID: uuid.NewString(), Version: 1, Kind: topiccontract.AssignmentKind,
		Assignment:   &topiccontract.Assignment{Source: source, DefinitionID: topic.ID},
		Sources:      []topiccontract.SourceDependency{{SourceHandle: source, Fingerprint: "sha256:" + strings.Repeat("a", 64)}},
		Dependencies: []topiccontract.RevisionRef{{ID: topic.ID, Version: 1}}}
	assignment.Fingerprint, err = topiccontract.RecordFingerprintWithAcceptedSources(assignment, map[string]topiccontract.Record{topic.ID: topic})
	require.NoError(t, err)
	publicationID := uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO ontology_catalog_heads(team_id,shared_space_id,space_generation,revision) VALUES($1::uuid,$2::uuid,$3,1)`, fixture.team, fixture.space, fixture.generation); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ontology_publications(team_id,shared_space_id,space_generation,publication_id,revision,operation_key,request_hash,origin,reason,result) VALUES($1::uuid,$2::uuid,$3,$4::uuid,1,'retained-topic-publication',$5,'automatic','Retained Evidence topic','{}')`, fixture.team, fixture.space, fixture.generation, publicationID, topic.Fingerprint); err != nil {
			return err
		}
		for _, record := range []topiccontract.Record{topic, assignment} {
			require.NoError(t, topiccontract.ValidateRecord(record))
			body, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ontology_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,body,fingerprint) VALUES($1::uuid,$2::uuid,$3,$4::uuid,1,$5,$6::uuid,false,$7::jsonb,$8)`, fixture.team, fixture.space, fixture.generation, record.ID, string(record.Kind), publicationID, string(body), record.Fingerprint); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ontology_record_heads(team_id,shared_space_id,space_generation,record_id,version,kind,retired) VALUES($1::uuid,$2::uuid,$3,$4::uuid,1,$5,false)`, fixture.team, fixture.space, fixture.generation, record.ID, string(record.Kind)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ontology_source_dependencies(team_id,shared_space_id,space_generation,record_id,record_version,source_kind,source_id,source_version,fingerprint) VALUES($1::uuid,$2::uuid,$3,$4::uuid,1,'evidence',$5,1,$6)`, fixture.team, fixture.space, fixture.generation, assignment.ID, source.ID, assignment.Sources[0].Fingerprint); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO ontology_revision_dependencies(team_id,shared_space_id,space_generation,record_id,record_version,dependency_id,dependency_version) VALUES($1::uuid,$2::uuid,$3,$4::uuid,1,$5::uuid,1)`, fixture.team, fixture.space, fixture.generation, assignment.ID, topic.ID)
		return err
	}))
}

func evidenceOnlyOntologySnapshot(t *testing.T, ctx context.Context, db *sql.DB) map[string]string {
	t.Helper()
	result := map[string]string{}
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		for _, table := range evidenceOnlyResetTables {
			var body string
			relation := table
			if view := map[string]string{"ontology_record_revisions": "ontology_revision_records", "ontology_draft_heads": "ontology_draft_head_records", "ontology_draft_revisions": "ontology_draft_revision_records"}[table]; view != "" {
				var available sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, view).Scan(&available); err != nil {
					return err
				}
				if available.Valid {
					relation = view
				}
			}
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(row_value) ORDER BY to_jsonb(row_value)::text),'[]'::jsonb)::text FROM `+quoteMigrationIdentifier(relation)+` row_value`).Scan(&body); err != nil {
				return err
			}
			result[table] = body
		}
		return nil
	}))
	return result
}

func TestEvidenceOnlyPostgresPopulatedUpgradePreservesEvidenceAndLegacyIdentity(t *testing.T) {
	ctx := context.Background()
	db, dsn, cleanup := openMigrationTarget(t, ctx)
	defer cleanup()
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "raw-before-evidence"))
	fixture := insertEvidenceOnlyMigrationFixture(t, ctx, db, false)
	seedEvidenceOnlyOntology(t, ctx, db, fixture)
	before := evidenceOnlyFingerprints(t, ctx, db)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "raw-evidence"))
	require.Equal(t, before, evidenceOnlyFingerprints(t, ctx, db))
	assertEvidenceOnlyOntologyReset(t, ctx, db)
	assertEvidenceOnlyCatalog(t, ctx, db)
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		var legacyKeys int
		if err := tx.QueryRowContext(ctx, `SELECT (metadata->>'legacy_operation_keys')::int FROM v2_compatibility_markers WHERE marker_kind='evidence_only' AND version='dense-mem.v2.8.0'`).Scan(&legacyKeys); err != nil {
			return err
		}
		require.Equal(t, 1, legacyKeys)
		var key, hash, status, retired string
		if err := tx.QueryRowContext(ctx, `SELECT idempotency_key,request_hash,status,metadata->>'retired_payload' FROM knowledge_ingests WHERE team_id=$1::uuid AND ingest_id=$2::uuid`, fixture.team, fixture.ingest).Scan(&key, &hash, &status, &retired); err != nil {
			return err
		}
		require.Equal(t, "legacy-remember-key", key)
		require.Equal(t, "original-request-hash", hash)
		require.Equal(t, "completed", status)
		require.Equal(t, "true", retired)
		return nil
	}))
	seedEvidenceOnlyOntology(t, ctx, db, fixture)
	rebuilt := evidenceOnlyOntologySnapshot(t, ctx, db)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "raw-v2.8.1"))
	require.Equal(t, rebuilt, evidenceOnlyOntologySnapshot(t, ctx, db), "an applied cutover must preserve new organization")
	beforeTopicStorage := evidenceOnlyFingerprints(t, ctx, db)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "checkpoint"))
	require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
	require.Equal(t, beforeTopicStorage, evidenceOnlyFingerprints(t, ctx, db))
	require.Error(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE evidence_fragments SET content='forbidden rewrite' WHERE team_id=$1::uuid AND fragment_id=$2::uuid`, fixture.team, fixture.evidence)
		return err
	}))
}
