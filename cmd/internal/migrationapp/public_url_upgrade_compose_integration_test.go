//go:build integration

package migrationapp

import (
	"os"
	"testing"

	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPublicURLUpgradeComposeSeed(t *testing.T) {
	if os.Getenv("DENSE_MEM_E2E_PUBLIC_URL_UPGRADE") != "1" {
		t.Skip("requires the dedicated public URL upgrade scenario")
	}
	dsn := os.Getenv("DATABASE_URL")
	require.NotEmpty(t, dsn)
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	ctx := t.Context()
	require.NoError(t, storage.RunV2Fixture(ctx, db, "v2.8.1"))
}
