package testfixture

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/testcontainers/testcontainers-go"
	postgrescontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Cluster belongs to the package test process. Only the empty migrated schema
// is shared. Each Clone owns its own role, database and connection pools.
type Cluster struct {
	mu      sync.Mutex
	server  *postgrescontainer.PostgresContainer
	control *sql.DB
	base    url.URL
}

type Clone struct {
	Admin, App     *gorm.DB
	Database, Role string
	control        *sql.DB // Bound to this generation even if the cluster restarts.
	appURL         url.URL
}

func fixtureID() string { return "fixture_" + strings.ReplaceAll(uuid.NewString(), "-", "") }

func FixtureDiagnostic(ctx context.Context, phase, fixture string, started time.Time, err error) {
	level, parseErr := observability.ParseLevel(os.Getenv("LOG_LEVEL"))
	if parseErr != nil {
		return
	}
	logger := observability.New(level).With(
		observability.String("fixture", fixture), observability.String("phase", phase),
		observability.String("run_id", os.Getenv("DENSE_MEM_CI_PRECHECK_RUN_ID")),
		observability.String("project", os.Getenv("DENSE_MEM_CI_PRECHECK_PROJECT")),
		observability.Int("elapsed_ms", int(time.Since(started).Milliseconds()))).(observability.ContextLogProvider)
	if err != nil {
		cause, reason := observability.NewCredentialProtector("testpass").ProtectErrorText(err, 8192, observability.AuthenticationSecretsFromContext(ctx)...)
		if reason != observability.CredentialProtectionAvailable {
			cause = "fixture error unavailable"
		}
		logger.ErrorContext(ctx, "postgres_fixture_failed", errors.New(cause), observability.String("action", "inspect the failing fixture and its cleanup before retrying"))
		return
	}
	logger.InfoContext(ctx, "postgres_fixture_phase")
}

func closePool(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	return pool.Close()
}

func (c *Cluster) start(ctx context.Context, migrate func(context.Context, *gorm.DB) error) (err error) {
	if c.server != nil {
		if err := c.control.PingContext(ctx); err != nil {
			return errors.Join(err, c.stop())
		}
		return nil
	}
	alias := strings.ReplaceAll(fixtureID(), "_", "-")
	var dsn string
	c.server, dsn, err = startServer(ctx, alias)
	defer func() {
		if err != nil {
			err = errors.Join(err, c.stop())
		}
	}()
	if err != nil {
		return err
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return err
	}
	c.base = *u
	c.base.Path = "/postgres"
	db, err := gorm.Open(gormpostgres.Open(c.base.String()), &gorm.Config{})
	if err != nil {
		return err
	}
	c.control, err = db.DB()
	if err != nil {
		return err
	}
	template, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	if err != nil {
		return err
	}
	started := time.Now()
	err = errors.Join(migrate(ctx, template), closePool(template))
	FixtureDiagnostic(ctx, "migration", alias, started, err)
	if err != nil {
		return err
	}
	_, err = c.control.ExecContext(ctx, `ALTER DATABASE ontology_test ALLOW_CONNECTIONS false;
 REVOKE CONNECT ON DATABASE postgres,template1,ontology_test FROM PUBLIC`)
	return err
}

// PrecheckLabels binds disposable services to the controller cleanup scope.
func PrecheckLabels() map[string]string {
	labels := map[string]string{}
	for _, pair := range [][2]string{{"contract", "CONTRACT"}, {"repository", "REPOSITORY"}, {"run-id", "RUN_ID"}, {"run-attempt", "RUN_ATTEMPT"}, {"image-digest", "IMAGE_DIGEST"}} {
		if value := os.Getenv("DENSE_MEM_CI_PRECHECK_" + pair[1]); value != "" {
			labels["io.dense-mem.ci."+pair[0]] = value
		}
	}
	if project := os.Getenv("DENSE_MEM_CI_PRECHECK_PROJECT"); project != "" {
		labels["com.docker.compose.project"] = project
		labels["io.dense-mem.ci.phase"] = "precheck"
		labels["io.dense-mem.ci.scenario"] = "precheck"
		labels["io.dense-mem.ci.created-at"] = time.Now().UTC().Format(time.RFC3339)
	}
	return labels
}

func startServer(ctx context.Context, alias string) (*postgrescontainer.PostgresContainer, string, error) {
	options := []testcontainers.ContainerCustomizer{postgrescontainer.WithDatabase("ontology_test"), postgrescontainer.WithUsername("testuser"), postgrescontainer.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute))}
	if name := os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"); name != "" {
		options = append(options, network.WithNetworkName([]string{alias}, name))
	}
	started := time.Now()
	container, err := Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", options...)
	identity := alias
	if container != nil {
		identity += "/" + container.GetContainerID()
	}
	FixtureDiagnostic(ctx, "startup", identity, started, err)
	if err != nil {
		return nil, "", err
	}

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return container, "", err
	}
	if os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK") != "" {
		dsn = "postgres://testuser:testpass@" + alias + ":5432/ontology_test?sslmode=disable"
	}
	return container, dsn, nil
}

func StartDedicated(ctx context.Context) (*postgrescontainer.PostgresContainer, string, error) {
	return startServer(ctx, strings.ReplaceAll(fixtureID(), "_", "-"))
}

// Identifiers and passwords interpolated in utility commands consist solely
// of internally generated lowercase hexadecimal digits and a fixed prefix.
func (c *Cluster) New(ctx context.Context, migrate func(context.Context, *gorm.DB) error) (result *Clone, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = c.start(ctx, migrate); err != nil {
		return nil, err
	}
	x := &Clone{Database: fixtureID(), Role: fixtureID(), control: c.control}
	started := time.Now()
	password := fixtureID()
	ctx = observability.WithAuthenticationSecrets(ctx, password)
	defer func() {
		if err != nil {
			err = errors.Join(err, x.Close())
		}
		FixtureDiagnostic(ctx, "clone", x.Database, started, err)
	}()
	statements := []string{
		"CREATE DATABASE " + x.Database + " TEMPLATE ontology_test ALLOW_CONNECTIONS false",
		"REVOKE CONNECT ON DATABASE " + x.Database + " FROM PUBLIC",
		"CREATE ROLE " + x.Role + " LOGIN PASSWORD '" + password + "' NOSUPERUSER NOBYPASSRLS",
		"GRANT CONNECT ON DATABASE " + x.Database + " TO " + x.Role,
		"ALTER DATABASE " + x.Database + " ALLOW_CONNECTIONS true",
	}
	for _, stmt := range statements {
		if _, err = c.control.ExecContext(ctx, stmt); err != nil {
			return nil, err
		}
	}
	u := c.base
	u.Path = "/" + x.Database
	x.Admin, err = gorm.Open(gormpostgres.Open(u.String()), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	err = x.Admin.WithContext(ctx).Exec(fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %[1]s;
 GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO %[1]s;
 ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT,INSERT,UPDATE,DELETE ON TABLES TO %[1]s;
 GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO %[1]s;
 ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE,SELECT ON SEQUENCES TO %[1]s;
 GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID,UUID) TO %[1]s;
 GRANT EXECUTE ON FUNCTION dense_mem_lock_memory_space(UUID,UUID) TO %[1]s`, x.Role)).Error
	if err != nil {
		return nil, err
	}
	u.User = url.UserPassword(x.Role, password)
	x.appURL = u
	x.App, err = gorm.Open(gormpostgres.Open(u.String()), &gorm.Config{})
	return x, err
}

// ConnectTo checks actual server authorization with this clone's credentials.
func (x *Clone) ConnectTo(ctx context.Context, other *Clone) error {
	u := x.appURL
	u.Path = "/" + other.Database
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

func (x *Clone) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	err := errors.Join(closePool(x.App), closePool(x.Admin))
	_, drop := x.control.ExecContext(ctx, "DROP DATABASE IF EXISTS "+x.Database+" WITH (FORCE)")
	_, role := x.control.ExecContext(ctx, "DROP ROLE IF EXISTS "+x.Role)
	err = errors.Join(err, drop, role)
	FixtureDiagnostic(ctx, "teardown", x.Database, started, err)
	return err
}

func (c *Cluster) stop() error {
	var err error
	if c.control != nil {
		err = c.control.Close()
		c.control = nil
	}
	if c.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = errors.Join(err, c.server.Terminate(ctx))
		c.server = nil
	}
	return err
}

func (c *Cluster) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stop()
}
