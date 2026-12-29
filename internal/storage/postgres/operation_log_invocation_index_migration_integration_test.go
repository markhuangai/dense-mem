//go:build integration

package postgres

import (
	"context"
	"database/sql"
)

func runtimeMigrationUpTo(ctx context.Context, db *sql.DB, version int64) error {
	provider, err := newRuntimeMigrationProvider(LegacyMigrationsDir(), db, false)
	if err != nil {
		return err
	}
	_, err = provider.UpTo(ctx, version)
	return err
}

func runtimeMigrationDownTo(ctx context.Context, db *sql.DB, version int64) error {
	provider, err := newRuntimeMigrationProvider(LegacyMigrationsDir(), db, false)
	if err != nil {
		return err
	}
	_, err = provider.DownTo(ctx, version)
	return err
}
