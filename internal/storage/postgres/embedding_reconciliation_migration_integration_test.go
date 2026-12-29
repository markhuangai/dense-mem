//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type legacyEmbeddingFailureFixture struct {
	jobID              string
	documentID         string
	sourceID           string
	status             string
	errorMessage       string
	attempts           int
	documentVersion    int
	jobDocumentVersion int
}

type migratedEmbeddingJobExpectation struct {
	status           string
	totalAttempts    int
	failureClass     string
	failureCode      string
	failedTimestamps bool
}

func assertMigratedEmbeddingJob(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	jobID string,
	want migratedEmbeddingJobExpectation,
) {
	t.Helper()
	var status, failureClass, failureCode string
	var totalAttempts int
	var failedTimestamps bool
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT status, total_attempts, failure_class, failure_code,
			       first_failed_at IS NOT NULL AND last_failed_at IS NOT NULL
			FROM embedding_jobs
			WHERE embedding_job_id = $1::uuid
		`, jobID).Scan(&status, &totalAttempts, &failureClass, &failureCode, &failedTimestamps)
	}))
	require.Equal(t, want.status, status)
	require.Equal(t, want.totalAttempts, totalAttempts)
	require.Equal(t, want.failureClass, failureClass)
	require.Equal(t, want.failureCode, failureCode)
	require.Equal(t, want.failedTimestamps, failedTimestamps)
}

func insertLegacyEmbeddingFailureFixture(
	ctx context.Context,
	tx *sql.Tx,
	teamID string,
	profileID string,
	contractID string,
	fixture legacyEmbeddingFailureFixture,
) error {
	documentVersion := fixture.documentVersion
	if documentVersion == 0 {
		documentVersion = 1
	}
	jobDocumentVersion := fixture.jobDocumentVersion
	if jobDocumentVersion == 0 {
		jobDocumentVersion = documentVersion
	}
	searchState := "pending"
	if fixture.status == "failed" {
		searchState = "failed"
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO search_documents (
			team_id, search_document_id, owner_profile_id, source_kind, source_id,
			source_version, document_version, embedding_contract_id,
			embedding_dimensions, search_state, document_text, document_hash,
			embedding_error
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'evidence', $4::uuid,
			1, $5, $6::uuid, 3, $7, $8, $9, $10
		)
	`, teamID, fixture.documentID, profileID, fixture.sourceID, documentVersion, contractID,
		searchState, "legacy embedding "+fixture.jobID,
		"sha256:"+strings.ReplaceAll(fixture.jobID, "-", ""), fixture.errorMessage); err != nil {
		return err
	}
	var completedAt any
	if fixture.status == "failed" {
		completedAt = time.Now().UTC()
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO embedding_jobs (
			team_id, embedding_job_id, search_document_id, owner_profile_id,
			source_kind, source_id, source_version, document_version,
			embedding_contract_id, embedding_dimensions, status, attempts,
			max_attempts, error, completed_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid,
			'evidence', $5::uuid, 1, $6, $7::uuid, 3,
			$8, $9, 20, $10, $11
		)
	`, teamID, fixture.jobID, fixture.documentID, profileID, fixture.sourceID,
		jobDocumentVersion, contractID, fixture.status, fixture.attempts, fixture.errorMessage, completedAt)
	return err
}
