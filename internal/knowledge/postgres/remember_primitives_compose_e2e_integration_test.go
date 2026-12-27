//go:build integration

package postgres

import (
	"os"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestComposeRememberPrimitives(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if baseDSN == "" {
		t.Skip("DATABASE_URL is required for the Compose primitive driver")
	}
	t.Setenv("DATABASE_URL", testfixture.IsolatedDatabase(t, baseDSN))
	t.Setenv("DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS", "1")
	runRememberEvidenceOnlyAtomicScenario(t)
}
