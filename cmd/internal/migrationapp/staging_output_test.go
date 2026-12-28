//go:build staging_rehearsal

package migrationapp_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/cmd/internal/migrationapp"
	"github.com/stretchr/testify/require"
)

type retentionComparison struct {
	Before, After migrationapp.RetentionInventory
}

type rehearsalResult struct {
	Stage        string
	Measurements *retentionComparison
}

// The workflow streams both test output and diagnostics. Run the real
// rehearsal privately, including preflight, database loggers and assertion
// failures. Only the typed result on descriptor 3 goes back to the parent.
func protectRehearsal(t *testing.T, run func(*rehearsalResult)) {
	t.Helper()
	var result rehearsalResult
	if slices.Equal(flag.Args(), []string{"rehearsal-worker"}) {
		report := os.NewFile(3, "rehearsal")
		defer report.Close()
		info, err := report.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			t.Fatal("missing private result channel")
		}
		result.Stage = "target"
		defer func() {
			if t.Failed() {
				result.Measurements = nil
			}
			if err := json.NewEncoder(report).Encode(result); err != nil {
				t.Fail()
			}
		}()
		run(&result)
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	report, err := os.CreateTemp(t.TempDir(), "result")
	require.NoError(t, err)
	defer report.Close()
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.timeout=38m", "--", "rehearsal-worker")
	cmd.ExtraFiles = []*os.File{report}
	// nil stdout/stderr discard all child output, even on panic or timeout.
	runErr := cmd.Run()
	_, err = report.Seek(0, io.SeekStart)
	require.NoError(t, err)
	if json.NewDecoder(report).Decode(&result) != nil {
		t.Fatal("staging rehearsal did not produce a result")
	}
	if runErr != nil || result.Stage != "validated" {
		t.Fatalf("staging migration rehearsal failed during %s", result.Stage)
	}
	if result.Measurements != nil {
		data, err := json.Marshal(result.Measurements)
		require.NoError(t, err)
		t.Logf("v3_retention_inventory %s", data)
	}
	t.Log("staging migrations and startup migration state validation completed")
}

func retentionReportAuthorized() bool {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("GITHUB_REPOSITORY") != "markhuangai/dense-mem" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_REF") != "refs/heads/main" ||
		os.Getenv("GITHUB_WORKFLOW") != "Staging migration rehearsal" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("GITHUB_ACTOR") != "Z-M-Huang" || os.Getenv("GITHUB_TRIGGERING_ACTOR") != "Z-M-Huang" {
		return false
	}
	var event struct{ Inputs struct{ Revision string } }
	body, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil || json.Unmarshal(body, &event) != nil {
		return false
	}
	sha := event.Inputs.Revision
	if !regexp.MustCompile("^[0-9a-f]{40}$").MatchString(sha) || sha != os.Getenv("EXPECTED_REVISION") {
		return false
	}
	out, err := exec.Command("git", "log", "-1", "--format=%H%n%(trailers:key=Dense-Mem-Report)", "HEAD").Output()
	return err == nil && strings.TrimSpace(string(out)) == sha+"\nDense-Mem-Report: 1181"
}

// Exercise the same test binary boundary as the workflow. Neither the parent
// nor the failure output may receive the worker's diagnostics.
func TestStagingRetentionOutput(t *testing.T) {
	if scenario := os.Getenv("DENSE_MEM_TEST_OUTPUT_CASE"); scenario != "" {
		protectRehearsal(t, func(result *rehearsalResult) {
			fmt.Println("private_canary_stdout")
			fmt.Fprintln(os.Stderr, "private_canary_stderr")
			if retentionReportAuthorized() {
				result.Measurements = &retentionComparison{}
			}
			switch scenario {
			case "fingerprints":
				result.Stage = "fingerprints"
				checkEvidenceFingerprints(t, map[string]string{"private_canary_table": "private_canary_hash"}, nil)
			case "database":
				result.Stage = "setup"
				db, _ := stagingMigrationTestDatabase(t, t.Context())
				require.NoError(t, db.Debug().Exec("SELECT pg_sleep(0.25) /* private_canary_slow */").Error)
				result.Stage = "validation"
				require.NoError(t, db.Debug().Exec("SELECT * FROM private_canary_relation").Error)
			case "authorized":
				db, dsn := stagingMigrationTestDatabase(t, t.Context())
				rehearseStagingMigrations(t, t.Context(), db, dsn)
				runRehearsal(t, t.Context(), db, dsn, result)
				return
			}
			result.Stage = "validated"
		})
		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)
	// A detached fixture commit exercises the actual Git trailer parser without
	// consulting or updating the developer's checkout.
	dir := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(dir, "fixture.git"))
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.invalid")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	git("init", "--bare", "--quiet", os.Getenv("GIT_DIR"))
	tree := git("mktree")
	sha := git("commit-tree", tree, "-m", "fixture", "-m", "Dense-Mem-Report: 1181")
	git("update-ref", "HEAD", sha)
	event := filepath.Join(dir, "event.json")
	writeEvent := func(revision string) {
		require.NoError(t, os.WriteFile(event, []byte(fmt.Sprintf(`{"inputs":{"revision":%q}}`, revision)), 0600))
	}
	writeEvent(sha)
	for k, v := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "markhuangai/dense-mem",
		"GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": "workflow_dispatch",
		"GITHUB_WORKFLOW": "Staging migration rehearsal", "GITHUB_RUN_ATTEMPT": "1",
		"GITHUB_ACTOR": "Z-M-Huang", "GITHUB_TRIGGERING_ACTOR": "Z-M-Huang",
		"EXPECTED_REVISION": sha, "GITHUB_EVENT_PATH": event,
	} {
		t.Setenv(k, v)
	}
	capture := func(test, scenario string, fail, report bool, want string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, "-test.v", "-test.run=^"+test+"$")
		cmd.Env = append(os.Environ(), "DENSE_MEM_TEST_OUTPUT_CASE="+scenario)
		output, err := cmd.CombinedOutput()
		require.NotContains(t, string(output), "private_canary")
		require.Equal(t, fail, err != nil, "%s", output)
		require.Contains(t, string(output), want)
		require.Equal(t, report, strings.Contains(string(output), "v3_retention_inventory"))
	}
	const success = "staging migrations and startup migration state validation completed"
	capture(t.Name(), "authorized", false, true, `"After":{"Tables":{"data_migration_checkpoints"`)
	for key, value := range map[string]string{
		"GITHUB_EVENT_NAME": "workflow_run", "GITHUB_EVENT_PATH": "", "GITHUB_RUN_ATTEMPT": "2",
		"GITHUB_ACTOR": "other", "GITHUB_TRIGGERING_ACTOR": "other", "GITHUB_REF": "refs/heads/other",
		"GITHUB_WORKFLOW": "other", "GITHUB_REPOSITORY": "other", "GITHUB_ACTIONS": "", "EXPECTED_REVISION": strings.Repeat("0", 40),
	} {
		old := os.Getenv(key)
		t.Setenv(key, value)
		capture(t.Name(), "suppressed", false, false, success)
		t.Setenv(key, old)
	}
	capture(t.Name(), "fingerprints", true, false, "failed during fingerprints")
	capture(t.Name(), "database", true, false, "failed during validation")
	t.Setenv("DENSE_MEM_STAGE_POSTGRES_DSN", "postgres://user:private_canary@127.0.0.1:15433/dense-mem")
	capture("TestStagingMigrationRehearsal", "target", true, false, "failed during target")
	unsigned := git("commit-tree", tree, "-m", "fixture")
	git("update-ref", "HEAD", unsigned)
	capture(t.Name(), "wrong-head", false, false, success)
	writeEvent(unsigned)
	t.Setenv("EXPECTED_REVISION", unsigned)
	capture(t.Name(), "ungated", false, false, success)
}
