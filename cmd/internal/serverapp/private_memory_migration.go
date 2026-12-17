package serverapp

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/cmd/internal/migrationapp"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func RunPrivateMemoryMigration(ctx context.Context, args []string, output io.Writer) (err error) {
	flags := flag.NewFlagSet("private-memory-migrate", flag.ContinueOnError)
	fingerprint := flags.String("source-fingerprint", "", "optional source_fingerprint constraint from preflight")
	flags.Bool("maintenance-confirmed", false, "deprecated; migration runs automatically before server startup")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*fingerprint != "" && (!strings.HasPrefix(*fingerprint, "sha256:") || len(*fingerprint) != 71)) {
		return fmt.Errorf("private-memory-migrate accepts only an optional --source-fingerprint=sha256:<64-character hash>")
	}
	cfg, log, err := prepareCommand(ctx, "private-memory-migrate", nil)
	if err != nil {
		return err
	}
	defer log.protectFailure(&err)
	ctx, cancel := migrationapp.WithTimeout(ctx, time.Duration(cfg.GetPostgresMigrationTimeoutSeconds())*time.Second)
	defer cancel()
	logger := log.Logger
	db, err := postgres.OpenWithClientAndLogger(ctx, &cfg, logger)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := migrationapp.RunPrivateMemoryMigration(ctx, db.GetDB(), *fingerprint, logger.Slog()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "{\"planner_version\":%q,\"status\":\"complete\"}\n", privacy.PrivateMemoryPlannerVersion)
	return err
}
