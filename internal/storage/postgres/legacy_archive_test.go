package postgres

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(RunLegacyMigrationTests(m.Run))
}
