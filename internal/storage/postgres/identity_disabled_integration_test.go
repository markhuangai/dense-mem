//go:build integration

package postgres_test

import (
	"testing"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestIdentityCleanupDisablesCredentialDeletedDuringBridgeWindow(t *testing.T) {
	pool, id := storage.DeletedBridgeCredential(t)
	db, err := gorm.Open(pg.New(pg.Config{Conn: pool}), &gorm.Config{})
	require.NoError(t, err)
	repo := access.NewCredentialRepository(db, storage.NewRLS(), nil)
	active, err := repo.GetActiveByID(t.Context(), id)
	require.NoError(t, err)
	require.Nil(t, active, "a disabled bridge credential must not authorize a portal request after upgrade")
}
