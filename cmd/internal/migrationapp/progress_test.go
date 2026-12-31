package migrationapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
)

func TestMigrationFailureRealLogger(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"constraint", &pgconn.PgError{Code: "23505", Detail: "private-memory-canary"}, "database operation failed (SQLSTATE 23505)"},
		{"lock timeout", &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout", Where: "private-memory-canary"}, "lock timeout"},
		{"unknown", errors.New("private-memory-canary migration-credential-canary"), "migration operation failed; database payload omitted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := observability.NewWithHandler(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo}))
			ctx := observability.WithAuthenticationSecrets(context.Background(), "migration-credential-canary")
			reason := postgres.MigrationFailureReason(test.err)
			failure := &postgres.MigrationFailure{Cause: test.err, Reason: reason}
			logger.Slog().ErrorContext(ctx, "postgres migrations failed", "error", reason, "credential_probe", "migration-credential-canary")
			logger.ErrorContext(ctx, "startup failed", failure, observability.String("credential_probe", "migration-credential-canary"))
			require.NotContains(t, output.String(), "private-memory-canary")
			require.NotContains(t, output.String(), "migration-credential-canary")
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			require.Len(t, lines, 2)
			for _, line := range lines {
				var event map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &event))
				require.Equal(t, "ERROR", event["level"])
				require.Equal(t, test.want, event["error"])
			}
		})
	}
}
