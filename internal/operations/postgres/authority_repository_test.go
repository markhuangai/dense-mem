package postgres

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const testCutoverMarkerVersion = domain.V3AuthorityVersion

func TestAuthorityRepositoryGetLatestMarkerReturnsMarker(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()

	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	id := uuid.NewString()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT marker_id::text")).WithArgs(domain.V3Fresh, domain.V3Upgrade).WillReturnRows(sqlmock.NewRows([]string{
		"marker_id", "marker_kind", "version", "status", "run_id", "corpus_hash", "gate_report_hash", "metadata", "created_at",
	}).AddRow(id, domain.V3Fresh, testCutoverMarkerVersion, domain.MigrationMarkerCompatible, "", "corpus", "gates", `{"source":"test","fresh_install":true}`, now))
	mock.ExpectQuery("SELECT id,version_id,is_applied").WillReturnRows(sqlmock.NewRows([]string{"id", "version_id", "is_applied"}).AddRow(1, 0, true).AddRow(2, 20261226010001, true).AddRow(3, 20261228010000, true).AddRow(4, 20261229031632, true).AddRow(5, 20261229032116, true).AddRow(6, 20261229180059, true).AddRow(7, 20261230121500, true).AddRow(8, 20261231135819, true).AddRow(9, 20270102155427, true).AddRow(10, 20270102191700, true).AddRow(11, 20270102191701, true).AddRow(12, 20270102191702, true))
	mock.ExpectQuery("SELECT last_value,is_called").WillReturnRows(sqlmock.NewRows([]string{"last_value", "is_called"}).AddRow(12, true))
	mock.ExpectQuery("SELECT bool_and").WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
	mock.ExpectQuery("SELECT .*SELECT metadata FROM v2_compatibility_markers").WillReturnRows(sqlmock.NewRows([]string{"proof", "valid"}).AddRow(`{"origin":"v3_fresh","step":20261228010000,"retained":[],"ownership_mappings":[],"mappings":{"digest":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}}`, true))
	mock.ExpectQuery("SELECT EXISTS.*team_deletions").WillReturnRows(sqlmock.NewRows([]string{"invalid"}).AddRow(false))
	mock.ExpectQuery("WITH missing AS .*detached_memory_links").WillReturnRows(sqlmock.NewRows([]string{"invalid"}).AddRow(false))
	mock.ExpectQuery("FROM private_memory_migration_records m.*SELECT m[.]record_id,m[.]source_space_id,m[.]source_table,m[.]source_key,m[.]destination_space_id").WillReturnRows(sqlmock.NewRows([]string{"record_id", "source_space_id", "source_table", "source_key", "destination_space_id", "original", "destination", "valid"}))

	mock.ExpectQuery("SELECT fingerprint FROM").WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}))
	mock.ExpectQuery("SELECT EXISTS.*v3_local_history").WillReturnRows(sqlmock.NewRows([]string{"valid"}).AddRow(true))
	mock.ExpectQuery("SELECT sha256").WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}))
	mock.ExpectQuery("SELECT version, status").WillReturnRows(sqlmock.NewRows([]string{"version", "compatible", "size", "present", "digest"}))
	marker, err := NewAuthorityRepository(db, passthroughRLS{}).GetLatestMarker(context.Background())
	require.NoError(t, err)
	require.NotNil(t, marker)
	require.Equal(t, id, marker.MarkerID)
	require.Equal(t, domain.V3Fresh, marker.MarkerKind)
	require.Equal(t, testCutoverMarkerVersion, marker.Version)
	require.Equal(t, domain.MigrationMarkerCompatible, marker.Status)
	require.Equal(t, now, marker.CreatedAt)
	require.Equal(t, "test", marker.Metadata["source"])
	require.Equal(t, true, marker.Metadata["fresh_install"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAuthorityRepositoryGetLatestMarkerTreatsMissingMarkerAsEmpty(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT marker_id::text")).WithArgs(domain.V3Fresh, domain.V3Upgrade).WillReturnError(sql.ErrNoRows)

	marker, err := NewAuthorityRepository(db, passthroughRLS{}).GetLatestMarker(context.Background())
	require.NoError(t, err)
	require.Nil(t, marker)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAuthorityRepositoryGetLatestMarkerWrapsUnexpectedReadError(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT marker_id::text")).WithArgs(domain.V3Fresh, domain.V3Upgrade).WillReturnError(errors.New("database unavailable"))

	_, err := NewAuthorityRepository(db, passthroughRLS{}).GetLatestMarker(context.Background())
	require.ErrorContains(t, err, "authority repository: get marker")
	require.ErrorContains(t, err, "database unavailable")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAuthorityRepositoryWithSystemTxUsesDatabaseTransactionWithoutRLS(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	mock.ExpectBegin()
	mock.ExpectCommit()

	repo := NewAuthorityRepository(db, nil)
	require.NoError(t, repo.withSystemTx(context.Background(), func(*gorm.DB) error { return nil }))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAuthorityRepositoryHelpersHandleNotFound(t *testing.T) {
	require.True(t, isAuthorityRowNotFound(sql.ErrNoRows))
	require.True(t, isAuthorityRowNotFound(gorm.ErrRecordNotFound))
	require.False(t, isAuthorityRowNotFound(errors.New("other")))
	var metadata map[string]any
	require.NoError(t, unmarshalAuthorityJSON("null", &metadata))
	require.Empty(t, metadata)
}

func TestAuthorityRepositoryGetLatestMarkerRejectsInvalidMetadata(t *testing.T) {
	sqlDB, mock, db := newOperationsMockDB(t)
	defer sqlDB.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT marker_id::text")).WithArgs(domain.V3Fresh, domain.V3Upgrade).WillReturnRows(sqlmock.NewRows([]string{
		"marker_id", "marker_kind", "version", "status", "run_id", "corpus_hash", "gate_report_hash", "metadata", "created_at",
	}).AddRow(uuid.NewString(), domain.V3Fresh, testCutoverMarkerVersion, domain.MigrationMarkerCompatible, "", "", "", "[]", time.Now().UTC()))

	_, err := NewAuthorityRepository(db, passthroughRLS{}).GetLatestMarker(context.Background())
	require.ErrorContains(t, err, "decode json")
	require.NoError(t, mock.ExpectationsWereMet())
}
