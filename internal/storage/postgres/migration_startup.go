package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
)

// Versions used to verify retained receipts, selected images and restored seeds.
const (
	evidenceOnlyMigrationVersion  int64 = 20261110010000
	FeatureStorageDataVersion     int64 = 20261113010001
	FeatureStorageCutoverVersion  int64 = 20261113010002
	FeatureStorageLayout                = "feature-storage-v1"
	TopicStorageDataVersion       int64 = 20261124010001
	topicStorageCutoverVersion    int64 = 20261124010002
	RelationalTopicDataVersion    int64 = 20261125010001
	RelationalTopicCutoverVersion int64 = 20261125010002
	PublicBaseURLCutoverVersion   int64 = 20261211010000
)

type MigrationStateKind string

const (
	MigrationStateFresh   MigrationStateKind = "fresh"
	MigrationStateLegacy  MigrationStateKind = "legacy"
	MigrationStateBridge  MigrationStateKind = "identity_bridge_v2_5"
	MigrationStateClean   MigrationStateKind = "clean_v2_5"
	MigrationStateInvalid MigrationStateKind = "invalid"
)

type MigrationState struct {
	Kind             MigrationStateKind
	DatabaseLatest   int64
	RepositoryLatest int64
	Reason           string
}

var ErrInvalidMigrationState = errors.New("postgres migration state is invalid")

// ClassifyMigrationState distinguishes empty, legacy, bridge, clean, and corrupt catalogs.
func ClassifyMigrationState(ctx context.Context, db *sql.DB, migrationsDir string) (MigrationState, error) {
	if db == nil {
		return MigrationState{}, errors.New("migration state: database is required")
	}
	repositoryLatest, err := latestMigrationVersion(migrationsDir)
	if err != nil {
		return MigrationState{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MigrationState{}, fmt.Errorf("migration state: begin read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		SELECT set_config('app.tx_mode', 'system', true),
		       set_config('app.current_team_id', '', true),
		       set_config('app.current_profile_id', '', true)
	`); err != nil {
		return MigrationState{}, fmt.Errorf("migration state: set system context: %w", err)
	}
	var teams, goose, teamProfiles, bridgeReceipt, identities, memberships, credentials, grants, externalLinks, aliases bool
	row := tx.QueryRowContext(ctx, `
		SELECT
			to_regclass('public.teams') IS NOT NULL,
			to_regclass('public.goose_db_version') IS NOT NULL,
			to_regclass('public.team_profiles') IS NOT NULL,
			to_regclass('public.identity_compatibility_state') IS NOT NULL,
			to_regclass('public.actor_identities') IS NOT NULL,
			to_regclass('public.team_memberships') IS NOT NULL,
			to_regclass('public.credentials') IS NOT NULL,
			to_regclass('public.membership_grants') IS NOT NULL,
			to_regclass('public.identity_external_links') IS NOT NULL,
			to_regclass('public.ownership_aliases') IS NOT NULL
	`)
	if err := row.Scan(&teams, &goose, &teamProfiles, &bridgeReceipt, &identities, &memberships, &credentials, &grants, &externalLinks, &aliases); err != nil {
		return MigrationState{}, fmt.Errorf("migration state: inspect schema: %w", err)
	}
	state := MigrationState{RepositoryLatest: repositoryLatest}
	if !teams && !goose {
		state.Kind = MigrationStateFresh
		return state, nil
	}
	if !teams || !goose {
		state.Kind = MigrationStateInvalid
		state.Reason = "application tables and Goose history are incomplete"
		return state, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&state.DatabaseLatest); err != nil {
		return MigrationState{}, fmt.Errorf("migration state: inspect Goose version: %w", err)
	}
	if state.DatabaseLatest > repositoryLatest {
		state.Kind = MigrationStateInvalid
		state.Reason = "database migration is newer than this binary"
		return state, nil
	}
	canonicalCount := 0
	for _, exists := range []bool{identities, memberships, credentials, grants, externalLinks, aliases} {
		if exists {
			canonicalCount++
		}
	}
	if canonicalCount == 0 && teamProfiles && !bridgeReceipt {
		state.Kind = MigrationStateLegacy
		return state, nil
	}
	if canonicalCount != 6 {
		state.Kind = MigrationStateInvalid
		state.Reason = "canonical identity tables are only partially installed"
		return state, nil
	}
	if teamProfiles && bridgeReceipt {
		var bridgeState string
		err := tx.QueryRowContext(ctx, `SELECT state FROM identity_compatibility_state WHERE singleton = true`).Scan(&bridgeState)
		if errors.Is(err, sql.ErrNoRows) {
			state.Kind = MigrationStateInvalid
			state.Reason = "identity bridge state row is missing"
			return state, nil
		}
		if err != nil {
			return MigrationState{}, fmt.Errorf("migration state: inspect identity bridge state: %w", err)
		}
		switch bridgeState {
		case "bridge_active", "reconciled", "cutover_ready", "cleanup_complete":
			state.Kind = MigrationStateBridge
			return state, nil
		default:
			state.Kind = MigrationStateInvalid
			state.Reason = "identity bridge state is not recognized"
			return state, nil
		}
	}
	if teamProfiles || bridgeReceipt {
		state.Kind = MigrationStateInvalid
		state.Reason = "legacy identity authority and bridge receipt disagree"
		return state, nil
	}
	var credentialLegacy, membershipLegacy, sessionMembership, sessionLegacy, profileTrigger, ssoTrigger bool
	if err := tx.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'credentials' AND column_name = 'legacy_profile_id'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'team_memberships' AND column_name = 'legacy_profile_id'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'sso_sessions' AND column_name = 'membership_id'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'sso_sessions' AND column_name = 'team_profile_id'),
			to_regprocedure('public.dense_mem_sync_legacy_profile_identity()') IS NOT NULL,
			to_regprocedure('public.dense_mem_sync_sso_identity()') IS NOT NULL
	`).Scan(&credentialLegacy, &membershipLegacy, &sessionMembership, &sessionLegacy, &profileTrigger, &ssoTrigger); err != nil {
		return MigrationState{}, fmt.Errorf("migration state: inspect clean identity catalog: %w", err)
	}
	if credentialLegacy || membershipLegacy || !sessionMembership || sessionLegacy || profileTrigger || ssoTrigger {
		state.Kind = MigrationStateInvalid
		state.Reason = "identity cleanup catalog is incomplete"
		return state, nil
	}
	state.Kind = MigrationStateClean
	return state, nil
}

func latestMigrationVersion(dir string) (int64, error) {
	sources, err := listMigrationSources(dir)
	if err != nil {
		return 0, err
	}
	if len(sources) == 0 {
		return 0, errors.New("migration history: no migrations")
	}
	return sources[len(sources)-1].version, nil
}

func latestRuntimeMigrationVersion(dir string) (int64, error) {
	sources, err := listMigrationSources(dir)
	if err != nil {
		return 0, err
	}
	for index := len(sources) - 1; index >= 0; index-- {
		if path.Base(sources[index].filename) != migrationControlRetirementFilename {
			return sources[index].version, nil
		}
	}
	return 0, errors.New("migration history: no runtime migrations")
}

// ValidateLegacyStartupMigrationState is called after Goose has finished. It keeps
// the application from starting on a partially applied identity bridge or on
// a database that was upgraded by a newer binary.
func ValidateLegacyStartupMigrationState(ctx context.Context, db *sql.DB, migrationsDir string) error {
	state, err := ClassifyMigrationState(ctx, db, migrationsDir)
	if err != nil {
		return err
	}
	if state.Kind == MigrationStateInvalid {
		return fmt.Errorf("%w: %s", ErrInvalidMigrationState, state.Reason)
	}
	if state.Kind != MigrationStateClean {
		return fmt.Errorf("%w: migration did not complete the v2.5 identity cleanup", ErrInvalidMigrationState)
	}
	runtimeLatest, err := latestRuntimeMigrationVersion(migrationsDir)
	if err != nil {
		return err
	}
	if state.DatabaseLatest != state.RepositoryLatest && state.DatabaseLatest != runtimeLatest {
		return fmt.Errorf("%w: database version %d does not match repository version %d", ErrInvalidMigrationState, state.DatabaseLatest, state.RepositoryLatest)
	}
	if state.DatabaseLatest >= evidenceOnlyMigrationVersion {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode','system',true)`); err != nil {
			return err
		}
		var compatible bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM v2_compatibility_markers WHERE marker_kind='evidence_only' AND version='dense-mem.v2.8.0' AND status='compatible' AND metadata->>'retained_fingerprints_verified'='true' AND metadata->>'transaction_outcome'='committed')`).Scan(&compatible); err != nil {
			return err
		}
		if !compatible {
			return fmt.Errorf("%w: Evidence-only migration receipt is missing or incompatible", ErrInvalidMigrationState)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if state.DatabaseLatest >= FeatureStorageCutoverVersion {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode','system',true)`); err != nil {
			return err
		}
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM v2_compatibility_markers marker JOIN data_migration_runs run ON run.migration_version=20261113010001 AND run.phase='complete' WHERE marker.marker_kind='feature_storage' AND marker.version='feature-storage-v1' AND marker.status='compatible' AND marker.metadata->>'source_fingerprint'=run.source_fingerprint AND marker.metadata->>'retained_fingerprints_verified'='true' AND marker.metadata->>'transaction_outcome'='committed')`).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: feature storage cutover receipt is missing or incompatible", ErrInvalidMigrationState)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if state.DatabaseLatest >= topicStorageCutoverVersion {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode','system',true)`); err != nil {
			return err
		}
		var valid bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM v2_compatibility_markers marker JOIN data_migration_runs run
			ON run.migration_version=$1 AND run.phase='complete'
			WHERE marker.marker_kind='topic_storage' AND marker.version='topic-storage-v1' AND marker.status='compatible'
			AND marker.metadata->>'source_fingerprint'=run.source_fingerprint AND marker.metadata->>'converted_units_verified'='true'
			AND marker.metadata->>'transaction_outcome'='committed')`, TopicStorageDataVersion).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: topic storage cutover receipt is missing or incompatible", ErrInvalidMigrationState)
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	if state.DatabaseLatest >= RelationalTopicCutoverVersion {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode','system',true)`); err != nil {
			return err
		}
		var valid bool
		err = tx.QueryRowContext(ctx, `SELECT
            EXISTS(SELECT 1 FROM data_migration_runs WHERE migration_version=$1 AND phase='complete' AND source_fingerprint IS NOT NULL)
            AND to_regclass('public.topics') IS NOT NULL AND to_regclass('public.topic_memberships') IS NOT NULL
            AND to_regclass('public.evidence_equivalences') IS NOT NULL
            AND NOT EXISTS(SELECT 1 FROM pg_trigger WHERE tgname IN ('offline_upgrade_fence','feature_storage_write_gate'))`,
			RelationalTopicDataVersion).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: relational Topic migration is incomplete", ErrInvalidMigrationState)
		}
		return tx.Commit()
	}

	return nil
}
