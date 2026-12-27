package testfixture

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
)

// LedgerDSN keeps fixed-role and historical fixtures on dedicated servers.
// Callers supply the repository's test DSN so this package stays independent of its parent.
func LedgerDSN(t testing.TB, dsn string) (string, func()) {
	t.Helper()
	if dsn != "" {
		if os.Getenv("DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS") != "1" {
			t.Skip("set DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS=1 to run destructive ledger PostgreSQL integration tests against DATABASE_URL")
		}
		return dsn, func() {}
	}
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 to run disposable ledger PostgreSQL integration tests")
	}

	ctx := context.Background()
	networkAlias := "postgres-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	containerOptions := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("testuser"),
		tcpostgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30 * time.Second),
		),
	}
	containerOptions = append(containerOptions, precheckNetworkOptions(networkAlias)...)
	container, err := Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", containerOptions...)
	if err != nil {
		// Run reports startup diagnostics. Its returned error can also contain
		// Docker headers and credentials, which must stay out of test output.
		t.Fatalf("start ledger fixture %s failed (check LOG_LEVEL and postgres_fixture_failed)", networkAlias)
	}
	// The caller normally tears down after closing both pools. Also cover
	// Fatal/Skip during setup before its cleanup function can be returned.
	cleanup := sync.OnceFunc(func() {
		if err := container.Terminate(ctx); err != nil {
			t.Errorf("terminate ledger fixture %s failed", networkAlias)
			return
		}
		t.Logf("ledger fixture %s removed", networkAlias)
	})
	t.Cleanup(cleanup)
	t.Logf("ledger fixture %s container=%s", networkAlias, container.GetContainerID())
	dsn, err = postgresContainerDSN(ctx, container, networkAlias)
	if err != nil {
		t.Fatalf("resolve connection for ledger fixture %s failed", networkAlias)
	}
	return dsn, cleanup
}

func postgresContainerDSN(ctx context.Context, container *tcpostgres.PostgresContainer, networkAlias string) (string, error) {
	host := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"))
	if host == "" {
		return container.ConnectionString(ctx, "sslmode=disable")
	}
	if strings.TrimSpace(networkAlias) == "" {
		return "", fmt.Errorf("postgres test container network alias is required")
	}
	connectionURL := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword("testuser", "testpass"),
		Host:   networkAlias + ":5432",
		Path:   "/testdb",
	}
	query := connectionURL.Query()
	query.Set("sslmode", "disable")
	connectionURL.RawQuery = query.Encode()
	return connectionURL.String(), nil
}

func precheckNetworkOptions(networkAlias string) []testcontainers.ContainerCustomizer {
	networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"))
	if networkName == "" {
		return nil
	}
	return []testcontainers.ContainerCustomizer{tcnetwork.WithNetworkName([]string{networkAlias}, networkName)}
}

// LedgerAppDSN replaces only the login on the selected fixture.
func LedgerAppDSN(t testing.TB, dsn, role, password string) string {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		t.Skip("ledger RLS integration tests require DATABASE_URL in URL form")
	}
	parsed.User = url.UserPassword(role, password)
	return parsed.String()
}

// VerifyLedgerFixture registers the package's teardown before inspecting the
// restricted connection. An external database has no container cleanup fallback.
// Return the same once-only cleanup for callers that close the fixture early.
func VerifyLedgerFixture(t testing.TB, app *gorm.DB, want string, cleanup func()) func() {
	t.Helper()
	cleanup = sync.OnceFunc(cleanup)
	t.Cleanup(cleanup)
	var role string
	var superuser, bypass bool
	if err := app.Raw("SELECT rolname, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user").Row().Scan(&role, &superuser, &bypass); err != nil {
		t.Fatal("inspect ledger application role failed")
	}
	if role != want || superuser || bypass {
		t.Fatal("ledger application connection requires the restricted fixture role")
	}
	t.Log("ledger application role NOSUPERUSER NOBYPASSRLS")
	return cleanup
}

// ResetLedgerFixtures clears the shared ledger and any package-specific tables.
func ResetLedgerFixtures(tx *gorm.DB, extra ...string) error {
	tables := []string{
		"private_memory_retention_runs", "private_memory_erasure_operations",
		"private_memory_legal_holds", "telemetry_first_disposition_backfill_state",
		"predicate_registration_events",
		"recall_feedback_events", "dream_evidence_target_attempts", "dream_evidence_target_evaluations", "hypothesis_evidence_derivation_sources",
		"remember_attempt_diagnostics", "remember_attempt_events",
		"remember_attempts", "semantic_assessments", "search_documents",
		"search_index_generations", "embedding_contracts", "community_sources",
		"community_memberships", "community_records", "community_snapshot_runs",
		"hypotheses", "dream_cycle_runs", "review_tasks", "relationship_cross_references",
		"entity_correction_events", "entity_resolution_events", "relationship_transition_events",
		"relationship_support_decision_events", "relationship_evidence_supports",
		"evidence_conflict_events", "evidence_conflict_positions", "evidence_conflict_cases",
		"verification_events", "relationship_observations", "relationship_records",
		"value_records", "entity_names", "entity_records", "evidence_exact_aliases",
		"evidence_occurrences", "evidence_quarantines",
		"evidence_security_signals", "evidence_security_events", "evidence_fragments",
		"evidence_source_revisions", "evidence_sources", "knowledge_ingests",
		"ownership_aliases", "membership_grants", "credentials", "team_memberships",
		"identity_external_links", "actor_identities", "teams",
	}
	return TruncateLedgerTables(tx, append(tables, extra...)...)
}

// TruncateLedgerTables resets the package's fixtures in its system transaction.
// Historical schemas have different tables. Keep installer receipts with Goose.
func TruncateLedgerTables(tx *gorm.DB, names ...string) error {
	var tables string
	var hasHeadings bool
	if err := tx.Raw(`SELECT string_agg(format('public.%I', tablename), ',' ORDER BY tablename),
		to_regclass('public.heading_maintenance') IS NOT NULL
		FROM pg_tables WHERE schemaname = 'public' AND tablename IN ?`, names).Row().Scan(&tables, &hasHeadings); err != nil {
		return err
	}
	if err := tx.Exec("TRUNCATE TABLE " + tables + " CASCADE").Error; err != nil {
		return err
	}
	// The cursor and retry foreign keys to remember_submitted_items cascade
	// through TRUNCATE, removing the singleton required on the next startup.
	if hasHeadings {
		return tx.Exec("INSERT INTO public.heading_maintenance DEFAULT VALUES").Error
	}
	return nil
}

// IsolatedDatabase gives a schema-changing fixture its own empty database
// on the caller's test server. The caller must authorize the server first.
func IsolatedDatabase(t testing.TB, dsn string) string {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		t.Fatal("isolated fixture requires a PostgreSQL URL")
	}
	parent, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("open fixture server failed")
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error("close isolated fixture server connection failed")
		}
	})
	name := fixtureID()
	if _, err := parent.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal("create isolated fixture database failed")
	}
	t.Cleanup(func() {
		if _, err := parent.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop isolated fixture database %s failed", name)
		}
	})
	parsed.Path, parsed.RawPath = "/"+name, ""
	query := parsed.Query()
	query.Del("database")
	query.Del("dbname")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
