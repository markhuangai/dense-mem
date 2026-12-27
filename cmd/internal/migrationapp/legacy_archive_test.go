package migrationapp

import (
	"os"
	"testing"

	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func TestMain(m *testing.M) {
	os.Exit(storage.RunLegacyMigrationTests(m.Run))
}
