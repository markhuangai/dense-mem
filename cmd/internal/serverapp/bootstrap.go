package serverapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/cmd/internal/migrationapp"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/observability"
	operations "github.com/markhuangai/dense-mem/internal/operations"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
	operationspostgres "github.com/markhuangai/dense-mem/internal/operations/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const cutoverMarkerVersion = operations.CutoverMarkerVersion

const authorityActive = operations.AuthorityActive

type authorityBootstrap = operations.AuthorityBootstrap
type authorityBootstrapStore = operationscontract.AuthorityReader

func ClassifyAuthority(ctx context.Context, store authorityBootstrapStore) (authorityBootstrap, error) {
	return operations.ClassifyAuthority(ctx, store)
}

func checkActiveAuthority(authority authorityBootstrap) error {
	return operations.CheckActiveAuthority(authority)
}

const DefaultStartupTimeout = 5 * time.Minute

// RunMigrationControlRetirement runs the explicitly authorized destructive
// migration without starting the application runtime or ordinary migrations.
func RunMigrationControlRetirement(processCtx context.Context) (err error) {
	if processCtx == nil {
		processCtx = context.Background()
	}
	cfg, log, err := prepareCommand(processCtx, "migration-control-retirement", nil)
	if err != nil {
		return err
	}
	defer log.protectFailure(&err)
	logger := log.Logger
	retirementTimeout := time.Duration(cfg.GetPostgresMigrationTimeoutSeconds()) * time.Second
	retirementCtx, cancel := migrationapp.WithTimeout(processCtx, retirementTimeout)
	defer cancel()
	pgDB, err := postgres.OpenWithClientAndLogger(retirementCtx, &cfg, logger)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pgDB.Close()
	if err := postgres.ValidateSinglePrimaryTopology(retirementCtx, pgDB.GetDB()); err != nil {
		return fmt.Errorf("validate postgres topology: %w", err)
	}
	if err := migrationapp.RunMigrationControlRetirement(retirementCtx, pgDB.GetDB(), retirementTimeout, logger.Slog()); err != nil {
		logMigrationFailure(retirementCtx, logger, "migration-control-retirement", err)
		return fmt.Errorf("run migration-control retirement: %w", err)
	}
	return nil
}

// RunFromEnvironment performs the common release bootstrap and starts the
// active server. The command owns process cancellation; this function owns
// initialization and database cleanup.
func RunFromEnvironment(processCtx context.Context, options RuntimeOptions) (err error) {
	if processCtx == nil {
		processCtx = context.Background()
	}
	validateStartup := options.ValidateStartup
	if validateStartup == nil {
		validateStartup = (*config.Config).ValidateServerStartup
	}
	cfg, log, err := prepareCommand(processCtx, "serve", validateStartup)
	if err != nil {
		return err
	}
	defer log.protectFailure(&err)
	logger, level := log.Logger, cfg.GetLogLevel()

	startupCtx, startupCancel := context.WithTimeout(processCtx, DefaultStartupTimeout)
	defer startupCancel()
	pgDB, err := postgres.OpenWithClientAndLogger(startupCtx, &cfg, logger)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	closePostgres := true
	defer func() {
		if closePostgres {
			_ = pgDB.Close()
		}
	}()
	if err := postgres.ValidateSinglePrimaryTopology(startupCtx, pgDB.GetDB()); err != nil {
		return fmt.Errorf("validate postgres topology: %w", err)
	}

	migrationTimeout := time.Duration(cfg.GetPostgresMigrationTimeoutSeconds()) * time.Second
	if err := migrationapp.RunUp(processCtx, pgDB.GetDB(), migrationTimeout, logger.Slog()); err != nil {
		logMigrationFailure(processCtx, logger, "up", err)
		return fmt.Errorf("run postgres migrations: %w", err)
	}
	postMigrationCtx, postMigrationCancel := context.WithTimeout(processCtx, DefaultStartupTimeout)
	defer postMigrationCancel()
	sqlDB, err := pgDB.GetDB().DB()
	if err != nil {
		return fmt.Errorf("access postgres sql client: %w", err)
	}
	if err := postgres.ValidateStartupMigrationState(postMigrationCtx, sqlDB, postgres.MigrationsDir()); err != nil {
		return fmt.Errorf("validate postgres migration state: %w", err)
	}
	if err := postgres.CheckPGVectorExtension(postMigrationCtx, pgDB.GetDB()); err != nil {
		return fmt.Errorf("check pgvector extension: %w", err)
	}

	rlsHelper := postgres.NewRLS()
	authorityRepo := operationspostgres.NewAuthorityRepository(pgDB.GetDB(), rlsHelper)
	authority, err := ClassifyAuthority(postMigrationCtx, authorityRepo)
	if err != nil {
		return fmt.Errorf("bootstrap authority: %w", err)
	}
	if err := RunActiveServer(processCtx, postMigrationCtx, cfg, pgDB, logger, level, authority, options); err != nil {
		if errors.Is(err, ErrRuntimeShutdownTimeout) {
			// A live worker may still be using PostgreSQL. Leave the adapter open
			// for the terminating process instead of closing it underneath work.
			closePostgres = false
		}
		return fmt.Errorf("active server runtime: %w", err)
	}
	return nil
}

func logMigrationFailure(ctx context.Context, logger *observability.Logger, direction string, err error) {
	if logger == nil || err == nil {
		return
	}
	attrs := []observability.LogAttr{observability.String("direction", direction)}
	var cutover *postgres.PublicBaseURLCutoverError
	if errors.As(err, &cutover) {
		attrs = append(attrs, observability.String("stage", "public_base_url_cutover"),
			observability.String("reason_code", cutover.ReasonCode), observability.String("setting", cutover.Setting),
			observability.String("repair", cutover.Repair), observability.LogAttr{Key: "migration_version", Value: postgres.PublicBaseURLCutoverVersion})
	}
	logger.ErrorContext(context.WithoutCancel(ctx), "postgres migrations failed", err, attrs...)
}

func newRootProtector(cfg config.Config) (*observability.CredentialProtector, error) {
	secrets, err := cfg.OperationalSecrets()
	if err != nil {
		return nil, err
	}
	return observability.NewCredentialProtector(secrets...), nil
}

type commandLog struct {
	*observability.Logger
	protector *observability.CredentialProtector
}

func newRootLogger(cfg config.Config, level slog.Level) (*commandLog, error) {
	protector, err := newRootProtector(cfg)
	if err != nil {
		return nil, err
	}
	return &commandLog{observability.NewWithProtector(level, protector), protector}, nil
}

type commandError struct {
	cause     error
	message   string
	rejection []observability.LogAttr
}

func (e *commandError) Error() string { return e.message }
func (e *commandError) Unwrap() error { return e.cause }

// The CLI reports returned errors after the command's protected logger goes out of scope.
func (log *commandLog) protectFailure(err *error) {
	if *err == nil || log.protector == nil {
		return
	}
	text, reason := log.protector.ProtectErrorText(*err, observability.MaxOperationMetadataBytes)
	if reason != observability.CredentialProtectionAvailable {
		text = "command failed, error detail unavailable: " + reason.Code()
	}
	*err = &commandError{cause: *err, message: text}
}

func prepareCommand(ctx context.Context, command string, validate func(*config.Config) error) (config.Config, *commandLog, error) {
	start := time.Now()
	cfg, err := config.Load()
	if err != nil {
		return cfg, nil, configurationFailure(cfg, command, "load", start, err)
	}
	if validate != nil {
		if err := validate(&cfg); err != nil {
			return cfg, nil, configurationFailure(cfg, command, "validate", start, err)
		}
	}
	if command == "private-memory-preflight" || command == "private-memory-migrate" {
		if cfg.Sources == nil {
			logger := observability.NewConsoleWithHandler(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
			return cfg, &commandLog{Logger: logger}, nil
		}
		protector, err := newRootProtector(cfg)
		if err != nil {
			return cfg, nil, configurationFailure(cfg, command, "protection", start, err)
		}
		return cfg, &commandLog{observability.NewConsoleWithProtector(slog.LevelWarn, protector, os.Stderr), protector}, nil
	}
	log, err := newRootLogger(cfg, cfg.GetLogLevel())
	if err != nil {
		return cfg, nil, configurationFailure(cfg, command, "protection", start, err)
	}
	if sources := cfg.Sources; sources != nil {
		level := cfg.GetLogLevel().String()
		switch cfg.GetLogLevel() {
		case observability.LevelTrace:
			level = "TRACE"
		case observability.LevelFatal:
			level = "FATAL"
		}
		log.InfoContext(ctx, "config.resolved",
			observability.String("command", command), observability.Int("version", 2),
			observability.String("log_level", level),
			observability.String("yaml_keys", strings.Join(sources.YAML, ",")),
			observability.String("environment_keys", strings.Join(sources.Environment, ",")),
			observability.String("yaml_overrides", strings.Join(sources.Overrides, ",")),
			observability.String("empty_keys", strings.Join(sources.Empty, ",")),
			observability.String("postgres_mode", sources.PostgresMode),
			observability.Int("verifier_max_concurrency", cfg.GetAIVerifierMaxConcurrency()),
			observability.Int("elapsed_ms", int(time.Since(start).Milliseconds())), observability.String("outcome", "resolved"))
	}
	return cfg, log, nil
}

func configurationFailure(cfg config.Config, command, stage string, start time.Time, err error) error {
	var validation *config.ValidationError
	if !errors.As(err, &validation) {
		return err
	}
	field := validation.Field
	source, line, column := cfg.Sources.Origin(field)
	if strings.HasPrefix(field, "AI_ASSESSOR_") {
		field = "AI_ASSESSOR_*"
	}
	if validation.Line > 0 {
		line, column = validation.Line, validation.Column
	}
	repair := "correct " + field + " before restarting"
	if field == "DENSE_MEM_CONFIG_FILE" {
		repair = validation.Message
	}
	if strings.Contains(validation.Message, "choose one credential source") || strings.Contains(validation.Message, "cannot be combined") {
		repair = "clear either the direct value or the file reference in YAML or the environment"
	}
	message := (&config.ValidationError{Field: field, Message: validation.Message}).Error()
	return &commandError{cause: err, message: message, rejection: []observability.LogAttr{
		observability.String("command", command), observability.String("source", source),
		observability.String("stage", stage), observability.String("field", field),
		observability.Int("line", line), observability.Int("column", column),
		observability.String("reason", message), observability.String("repair", repair),
		observability.Int("elapsed_ms", int(time.Since(start).Milliseconds())), observability.String("outcome", "rejected"),
	}}
}

func LogCommandFailure(ctx context.Context, err error) {
	logger := observability.NewConsoleWithProtector(observability.LevelFatal, observability.NewCredentialProtector(), os.Stderr)
	var failure *commandError
	if errors.As(err, &failure) && failure.rejection != nil {
		logger.FatalContext(ctx, "config.rejected", failure.rejection...)
		return
	}
	logger.FatalContext(ctx, "server runtime failed", observability.String("error", err.Error()))
}
