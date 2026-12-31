package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCLIValidatesPinnedFixturesAndRejectsIncompleteSetup(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	for name, value := range map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "123", "GITHUB_RUN_ATTEMPT": "1", "EVAL_SERVER_LOG_FILE": "", "DENSE_MEM_EVAL_API_KEY": ""} {
		t.Setenv(name, value)
	}
	registryHash, err := evalharness.FileHash("tests/eval/fixtures/datasets.json")
	require.NoError(t, err)
	manifest := evalharness.Manifest{Version: 1, RunID: "123-hotpotqa-off", Condition: "off", SeedImage: "sha256:" + strings.Repeat("d", 64), WorkflowRunID: "123", SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: registryHash, Dataset: "hotpotqa", Mode: "fixtures", Operation: "run", SeedDir: "seed", Model: "dense-mem-testing", ContextWindowTokens: 500000, EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ModelDeadline: time.Now().Add(time.Minute), DataDir: filepath.Join(root, "tests/eval/fixtures"), OutputDir: filepath.Join(t.TempDir(), "public")}
	path := filepath.Join(t.TempDir(), "manifest.json")
	writeManifest := func() {
		body, err := json.Marshal(manifest)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, body, 0o600))
	}
	writeManifest()
	var console bytes.Buffer
	logger := observability.NewConsoleWithHandler(slog.NewJSONHandler(&console, &slog.HandlerOptions{Level: slog.LevelDebug}))
	protector := evalharness.NewRunnerCredentialProtector("synthetic-cli-key", "https://provider-canary.example")
	require.NoError(t, execute(context.Background(), []string{"validate", path}, logger, protector, &console))
	require.Contains(t, console.String(), "evaluation_validated")
	require.NotContains(t, console.String(), "synthetic-cli-key")
	require.NotContains(t, console.String(), "provider-canary")
	t.Run("main emits validation through a pipe", func(t *testing.T) {
		read, write, err := os.Pipe()
		require.NoError(t, err)
		defer read.Close()
		defer write.Close()
		originalArgs := os.Args
		t.Cleanup(func() { os.Args = originalArgs })
		os.Args = []string{"eval-runner", "validate", path}
		originalStdout, err := unix.Dup(unix.Stdout)
		require.NoError(t, err)
		defer unix.Close(originalStdout)
		func() {
			require.NoError(t, unix.Dup3(int(write.Fd()), unix.Stdout, 0))
			defer func() { require.NoError(t, unix.Dup3(originalStdout, unix.Stdout, 0)) }()
			main()
		}()
		require.NoError(t, write.Close())
		data, err := io.ReadAll(read)
		require.NoError(t, err)
		require.Contains(t, string(data), `"msg":"evaluation_validated"`)
	})
	require.ErrorContains(t, execute(context.Background(), []string{"run", path}, logger, protector, &console), "required runner setting missing: DENSE_MEM_EVAL_API_KEY")
	manifest.ModelDeadline = time.Now().Add(-time.Second)
	writeManifest()
	require.ErrorContains(t, execute(context.Background(), []string{"run", path}, logger, protector, &console), "model deadline is expired")
	manifest.ModelDeadline = time.Now().Add(time.Minute)
	manifest.RegistryHash = strings.Repeat("d", 64)
	writeManifest()
	require.ErrorContains(t, execute(context.Background(), []string{"validate", path}, logger, protector, &console), "registry digest differs")

	manifest.RegistryHash = registryHash
	manifest.Operation, manifest.Dataset, manifest.RunID = "bootstrap", "bootstrap", "123-bootstrap"
	manifest.Condition, manifest.SeedImage = "", ""
	manifest.ImportWorkers, manifest.BaseRelease = 20, "v2.8.1-rc.5"
	manifest.SeedDir = t.TempDir()
	writeManifest()
	t.Setenv("EVAL_API_KEY", "synthetic-cli-bootstrap-key")
	t.Setenv("EVAL_TEAM_ID", "invalid-bootstrap-team")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorContains(t, execute(cancelled, []string{"bootstrap", path}, logger, protector, &console), "runner container identity cannot be verified")
	require.NoFileExists(t, filepath.Join(manifest.SeedDir, "scope.json"))

	manifest.Mode, manifest.Operation, manifest.Dataset, manifest.RunID = "intake", "intake", "intake", "123-intake"
	writeManifest()
	require.ErrorContains(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console), "invalid runner campaign mode")

	manifest.Mode, manifest.Operation, manifest.Dataset, manifest.RunID = "fixtures", "run", "hotpotqa", "123-hotpotqa-off"
	manifest.Condition, manifest.SeedImage = "off", "sha256:"+strings.Repeat("d", 64)
	manifest.ImportWorkers = 0
	writeManifest()
	logPath := filepath.Join(t.TempDir(), "server.log")
	require.NoError(t, os.WriteFile(logPath, []byte("startup failure at https://provider-canary.example with synthetic-cli-key\n"), 0o600))
	t.Setenv("EVAL_SERVER_LOG_FILE", logPath)
	console.Reset()
	require.NoError(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console))
	require.Contains(t, console.String(), "startup failure")
	require.NotContains(t, console.String(), "synthetic-cli-key")
	require.NotContains(t, console.String(), "provider-canary")
	t.Setenv("RUNNER_ENVIRONMENT", "self-hosted")
	require.ErrorContains(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console), "GitHub-hosted")

	require.ErrorContains(t, execute(t.Context(), []string{"freeze-intake-proof", t.TempDir()}, logger, protector, &console), "requires local Docker")
	t.Setenv("GITHUB_ACTIONS", "")
	require.ErrorIs(t, execute(t.Context(), []string{"freeze-intake-proof", t.TempDir()}, logger, protector, &console), os.ErrNotExist)

	localCheckout := t.TempDir()
	registryFile := filepath.Join(localCheckout, "tests/eval/datasets.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(registryFile), 0700))
	fixtureRegistry, err := os.ReadFile("tests/eval/fixtures/datasets.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(registryFile, fixtureRegistry, 0600))
	t.Chdir(localCheckout)
	t.Setenv("EVAL_SERVER_LOG_FILE", "")
	manifest.SeedBuildID = "local-" + strings.Repeat("a", 32)
	t.Setenv("EVAL_LOCAL_SEED_ID", manifest.SeedBuildID)
	manifest.RunID, manifest.WorkflowRunID = manifest.SeedBuildID+"-hotpotqa", ""
	manifest.Mode, manifest.Operation, manifest.ImportWorkers = "live", "prepare", 1
	manifest.Condition = ""
	manifest.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("c", 64)
	manifest.SkipAISecurityReview = true
	writeManifest()
	admissionPath := filepath.Join(filepath.Dir(path), "seed-admission.json")
	scopePath := filepath.Join(filepath.Dir(path), "seed-admission-scope.json")
	require.ErrorIs(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console), os.ErrNotExist)
	require.NoFileExists(t, admissionPath)
	scope := evalharness.Scope{TeamID: uuid.NewString(), CredentialID: uuid.NewString(), OwnerID: uuid.NewString(), SpaceID: uuid.NewString()}
	body, err := json.Marshal(scope)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(scopePath, body, 0600))
	require.ErrorContains(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console), "incomplete public seed admission manifest")
	require.NoFileExists(t, admissionPath)
	scope.Generation = 1
	body, err = json.Marshal(scope)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(scopePath, body, 0600))
	require.NoError(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console))
	admission, err := os.ReadFile(admissionPath)
	require.NoError(t, err)
	require.Contains(t, string(admission), scope.CredentialID)
	require.Contains(t, string(admission), "eval:hotpotqa:row:0")
	require.ErrorContains(t, execute(t.Context(), []string{"bake-ontology", path}, logger, protector, &console), "workflow-internal")

	manifest.IntakeProof, manifest.Image = true, "sha256:"+strings.Repeat("e", 64)
	manifest.DataDir = filepath.Join(root, "tests/eval/fixtures")
	writeManifest()
	require.ErrorIs(t, execute(t.Context(), []string{"validate", path}, logger, protector, &console), os.ErrNotExist)
}

func TestConsoleReportsAnUnavailableOutputDescriptor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "console")
	require.NoError(t, err)
	originalStdout := os.Stdout
	t.Cleanup(func() { os.Stdout = originalStdout })
	os.Stdout = file
	writer, closeConsole, err := evaluationConsole()
	require.NoError(t, err)
	defer closeConsole()
	require.Same(t, file, writer)
	require.NoError(t, file.Close())
	_, _, err = evaluationConsole()
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = (evaluationPipe{file: file}).Write([]byte("record after exit"))
	require.Error(t, err)
}

func TestCLIRecoversOnlyTheCurrentHostedDataset(t *testing.T) {
	for _, mode := range []string{"fixtures", "single", "single+multiple"} {
		t.Run(mode, func(t *testing.T) { testRecoverCurrentDataset(t, mode, false) })
	}
	t.Run("quick-100", func(t *testing.T) { testRecoverCurrentDataset(t, "single+multiple", true) })
}

func testRecoverCurrentDataset(t *testing.T, mode string, quick bool) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	parent := t.TempDir()
	for name, value := range map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "832", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_TEMP": parent} {
		t.Setenv(name, value)
	}
	const fixture = "tests/eval/fixtures"
	registry, err := evalharness.ReadRegistry(filepath.Join(fixture, "datasets.json"))
	require.NoError(t, err)
	dataset, err := registry.Dataset("hotpotqa")
	require.NoError(t, err)
	digest, err := evalharness.FileHash(filepath.Join(fixture, "datasets.json"))
	require.NoError(t, err)
	dir := filepath.Join(parent, "dense-mem-eval-832-hotpotqa-off")
	manifest := evalharness.Manifest{
		Version: 1, RunID: "832-hotpotqa-off", WorkflowRunID: "832", Dataset: "hotpotqa", Mode: "fixtures", Operation: "run",
		Condition: "off", SourceRevision: strings.Repeat("a", 40), RegistryHash: digest,
		Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), SeedImage: "sha256:" + strings.Repeat("c", 64),
		SeedDir: filepath.Join(dir, "seed"), DataDir: filepath.Join(dir, "data"), OutputDir: filepath.Join(dir, "public"),
		Model: "fixture", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 300_000,
		ModelDeadline: time.Now().Add(-time.Second),
	}
	private := filepath.Join(dir, "score-checkpoint")
	for _, name := range []string{manifest.DataDir, manifest.OutputDir, private} {
		require.NoError(t, os.MkdirAll(name, 0o700))
	}
	for _, name := range []string{dataset.Corpus.Path, dataset.Questions.Path} {
		bytes, err := os.ReadFile(filepath.Join(fixture, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(manifest.DataDir, name), bytes, 0o600))
	}
	readers := 2
	if quick {
		// Expand only the synthetic pack. Keep the last 100 IDs in reverse order
		// so the first recovered result cannot be read from source position zero.
		path := filepath.Join(manifest.DataDir, dataset.Questions.Path)
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		var rows []json.RawMessage
		require.NoError(t, json.Unmarshal(body, &rows))
		for len(rows) < 1000 {
			rows = append(rows, rows[0])
		}
		body, err = json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, body, 0600))
		dataset.Questions.Rows, dataset.Questions.SHA256 = len(rows), hashBytes(body)
		registry.Datasets[0] = dataset
	}
	if mode != "fixtures" {
		// Exercise live manifest binding against locked synthetic data only.
		checkout := t.TempDir()
		file := filepath.Join(checkout, "tests/eval/datasets.json")
		body, err := json.Marshal(registry)
		require.NoError(t, err)
		manifest.RegistryHash = hashBytes(body)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
		require.NoError(t, os.WriteFile(file, body, 0600))
		t.Chdir(checkout)
		manifest.Mode, manifest.Phase, manifest.ReaderMode = "live", "answers", mode
		manifest.DecisionProvider = "configured"
		t.Setenv("EVAL_DECISION_PROVIDER", "configured")
		manifest.MultiHop = new(false)
		manifest.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@" + manifest.SeedImage
		t.Setenv("EVAL_READER_MODE", mode)
		t.Setenv("EVAL_MULTI_HOP", "false")
		if mode == "single" {
			readers = 1
		}
	}
	corpus, questions, err := evalharness.LoadDataset(dataset, manifest.DataDir)
	require.NoError(t, err)
	if mode != "fixtures" {
		manifest.ScoringSet = "full"
		if quick {
			manifest.ScoringSet = "quick-100"
			selected := make([]evalharness.Question, 100)
			for i := range selected {
				selected[i] = questions[999-i]
			}
			questions = selected
		}
		for _, q := range questions {
			manifest.QuestionIDs = append(manifest.QuestionIDs, q.ID)
		}
		ids, err := json.Marshal(manifest.QuestionIDs)
		require.NoError(t, err)
		t.Setenv("EVAL_ROSTER_SHA256", hashBytes(ids))
		t.Setenv("EVAL_SCORING_SET", manifest.ScoringSet)
	}
	writeFixture := func(path string, value any) {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
	header := evalharness.NewReport(manifest, len(corpus), len(questions))
	header.ImportedRows = len(corpus)
	header.Identity.CanonicalHash = strings.Repeat("d", 64)
	if mode != "fixtures" {
		header.ServerSettings = &evalharness.ServerSettings{DecisionRoute: "openai/gpt-6-luna", DecisionConfigured: new(true), RecallReranking: new(true), MultiHop: new(false)}
		require.NoError(t, header.AssignInitial(questions))
	}
	headerPath := filepath.Join(private, "verified-seed.json")
	writeFixture(headerPath, header)
	headerDigest, err := evalharness.FileHash(headerPath)
	require.NoError(t, err)
	score := evalharness.CaseScore{QuestionID: questions[0].ID, Condition: "off", Policy: "single", Completed: true, EM: 1, F1: 1}
	if header.Initial != nil {
		outcome := header.Initial.Outcomes[0]
		outcome.Status, outcome.Digest = "validated", hashBytes([]byte("initial"))
		outcome.Attempts, outcome.Hits, outcome.ElapsedNS = 1, 1, int64(time.Millisecond)
		score.InitialDigest, score.InitialMS = outcome.Digest, 1
		body, err := json.Marshal(outcome)
		require.NoError(t, err)
		writeFixture(filepath.Join(private, "initial-000000.json"), map[string]any{
			"verified_seed_sha256": headerDigest, "outcome": outcome, "sha256": hashBytes(body),
		})
	}
	scoreBody, err := json.Marshal(score)
	require.NoError(t, err)
	writeFixture(filepath.Join(private, "0000-single.json"), map[string]any{
		"verified_seed_sha256": headerDigest, "question_ordinal": 0, "score": score, "score_sha256": hashBytes(scoreBody),
	})
	path := filepath.Join(dir, "manifest.json")
	writeFixture(path, manifest)
	foreign := filepath.Join(parent, "manifest.json")
	writeFixture(foreign, manifest)
	var output bytes.Buffer
	protector := evalharness.NewRunnerCredentialProtector("private-roster-canary")
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
	require.ErrorContains(t, execute(t.Context(), []string{"recover", foreign}, logger, protector, &output), "current hosted dataset directory")
	require.NoFileExists(t, filepath.Join(manifest.OutputDir, "scores.json"))
	recoverCurrent := func() error { return execute(t.Context(), []string{"recover", path}, logger, protector, &output) }
	outputPath := filepath.Join(manifest.OutputDir, "scores.json")
	if mode != "fixtures" {
		other := "single"
		if mode == "single" {
			other = "single+multiple"
		}
		t.Setenv("EVAL_READER_MODE", other)
		require.ErrorContains(t, recoverCurrent(), "reader_mode")
		require.NoFileExists(t, outputPath)
		t.Setenv("EVAL_READER_MODE", mode)
		t.Setenv("EVAL_MULTI_HOP", "true")
		require.ErrorContains(t, recoverCurrent(), "multi_hop")
		require.NoFileExists(t, outputPath)
		t.Setenv("EVAL_MULTI_HOP", "false")
	}
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	require.ErrorContains(t, recoverCurrent(), "fresh GitHub-hosted")
	require.NoFileExists(t, outputPath)
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	questionPath := filepath.Join(manifest.DataDir, dataset.Questions.Path)
	original, err := os.ReadFile(questionPath)
	require.NoError(t, err)
	changed := bytes.Replace(original, []byte("What does Atlas"), []byte("What did Atlas"), 1)
	require.NotEqual(t, original, changed)
	require.NoError(t, os.WriteFile(questionPath, changed, 0600))
	require.ErrorContains(t, recoverCurrent(), "digest")
	require.NoFileExists(t, outputPath)
	require.NoError(t, os.WriteFile(questionPath, original, 0600))
	if quick {
		require.NoError(t, execute(t.Context(), []string{"validate", path}, logger, protector, &output))
		require.Contains(t, output.String(), `"questions":100`)
		originalID := manifest.QuestionIDs[0]
		manifest.QuestionIDs[0] = "private-roster-canary"
		writeFixture(path, manifest)
		output.Reset()
		require.ErrorContains(t, recoverCurrent(), "roster digest mismatch")
		for _, detail := range []string{"evaluation_roster_mismatch", "832-hotpotqa-off", "quick-100", "recover", "expected", "observed"} {
			require.Contains(t, output.String(), detail)
		}
		require.NotContains(t, output.String(), "private-roster-canary")
		require.NotContains(t, output.String(), "What does Atlas")
		manifest.QuestionIDs[0] = originalID
		writeFixture(path, manifest)
		header.Identity.ScoringSet = "full"
		writeFixture(headerPath, header)
		require.ErrorContains(t, recoverCurrent(), "different identity")
		require.NoFileExists(t, outputPath)
		header.Identity.ScoringSet = manifest.ScoringSet
		writeFixture(headerPath, header)
	}
	require.NoError(t, recoverCurrent())
	require.Contains(t, output.String(), `"msg":"eval_scores_recovered"`)
	data, err := os.ReadFile(filepath.Join(manifest.OutputDir, "scores.json"))
	require.NoError(t, err)
	var recovered evalharness.Report
	require.NoError(t, json.Unmarshal(data, &recovered))
	require.Equal(t, readers*len(questions), recovered.ExpectedAnswers)
	require.Equal(t, 1, recovered.CompletedAnswers)
	require.Equal(t, []evalharness.CaseScore{score}, recovered.Scores)
	if quick {
		require.Equal(t, "hotpotqa:999", recovered.Scores[0].QuestionID)
		require.Equal(t, os.Getenv("EVAL_ROSTER_SHA256"), recovered.Initial.Roster)
		require.Equal(t, "quick-100", recovered.Identity.ScoringSet)
		require.Equal(t, 200, recovered.ExpectedAnswers)
	}
	require.False(t, recovered.Complete)
	require.False(t, recovered.CaptureComplete)
}

func TestBootstrapRejectsIncompleteSetupBeforeWritingScope(t *testing.T) {
	manifest := evalharness.Manifest{Dataset: "hotpotqa", SeedDir: t.TempDir()}
	t.Setenv("EVAL_API_KEY", "synthetic-cli-bootstrap-key")
	require.ErrorContains(t, bootstrapCredential(context.Background(), manifest), "bootstrap requires")
	manifest.Dataset = "bootstrap"
	t.Setenv("EVAL_API_KEY", "")
	require.ErrorContains(t, bootstrapCredential(context.Background(), manifest), "configured team key")
	t.Setenv("EVAL_API_KEY", "synthetic-cli-bootstrap-key")
	t.Setenv("EVAL_TEAM_ID", "invalid-bootstrap-team")
	require.ErrorContains(t, bootstrapCredential(context.Background(), manifest), "invalid bootstrap team")
	t.Setenv("EVAL_TEAM_ID", "239f6b35-a934-4f3a-a075-da6836f5debc")
	t.Setenv("EVAL_DATABASE_URL", "invalid-bootstrap-dsn")
	require.Error(t, bootstrapCredential(context.Background(), manifest))
	require.NoFileExists(t, filepath.Join(manifest.SeedDir, "scope.json"))
}

func TestCLIRejectsRetiredInterfacesAndLocalCampaigns(t *testing.T) {
	logger := observability.NewConsoleWithHandler(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	protector := observability.NewCredentialProtector()
	for _, mode := range []string{"paired", "import", "baseline", "candidate", "resume", "token-diagnostics", "runtime", "report", "replay"} {
		require.ErrorContains(t, execute(context.Background(), []string{mode, "manifest"}, logger, protector, io.Discard), "workflow-internal")
	}
	t.Setenv("GITHUB_ACTIONS", "")
	require.ErrorContains(t, execute(context.Background(), []string{"run", "manifest"}, logger, protector, io.Discard), "GitHub-hosted")
}

func TestRuntimeLogCollectorProtectsOutputAndExposesIncompleteCapture(t *testing.T) {
	var output bytes.Buffer
	protector := evalharness.NewRunnerCredentialProtector("secret-canary", "https://provider-canary.example")
	capture := &evalharness.Capture{Logger: slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: protector, RunID: "test"}
	usage := map[string]evalharness.UsageTotals{}
	lines := "provider failed secret-canary at https://provider-canary.example\n" +
		`{"level":"DEBUG","msg":"successful document detail"}` + "\n" +
		`{"level":"WARN","msg":"provider retry secret-canary"}` + "\n" +
		`{"level":"ERROR","msg":"provider terminal failure secret-canary"}` + "\n"
	encoded := []string{base64.StdEncoding.EncodeToString([]byte("secret-canary")), hex.EncodeToString([]byte("secret-canary")), strings.ToUpper(hex.EncodeToString([]byte("secret-canary")))}
	failure, err := json.MarshalIndent(map[string]string{"message": "seed publication rejected secret-canary", "diagnostic": strings.Join(encoded, " ")}, "", "  ")
	require.NoError(t, err)
	lines += string(failure) + "\n"
	require.NoError(t, logReader(context.Background(), strings.NewReader(lines), capture, usage))
	protected := runtimeCapturePayloads(t, output.Bytes())
	require.NotContains(t, protected, "secret-canary")
	require.NotContains(t, protected, "https://provider-canary.example")
	for _, value := range encoded {
		require.NotContains(t, protected, value)
		require.NotContains(t, output.String(), value)
	}
	require.Contains(t, protected, "provider failed")
	require.Contains(t, protected, "provider retry")
	require.Contains(t, protected, "provider terminal failure")
	require.Contains(t, protected, "seed publication rejected")
	require.NotContains(t, protected, "successful document detail")
	broken := `{"msg":"ai_exchange_payload","exchange_id":"exchange","direction":"request","payload_chunk":{"state":"captured","count":2,"index":0,"body":"partial","sha256":"hash"}}` + "\n"
	require.ErrorContains(t, logReader(context.Background(), strings.NewReader(broken), capture, usage), "incomplete")
}

type cancellingLogWriter struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancellingLogWriter) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	w.cancel()
	return n, err
}

func TestRuntimeLogCollectorHonorsCancellationBetweenRecords(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &cancellingLogWriter{cancel: cancel}
	capture := &evalharness.Capture{Logger: slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: evalharness.NewRunnerCredentialProtector(), RunID: "cancelled"}
	err := logReader(ctx, strings.NewReader("first failure\nsecond failure\n"), capture, map[string]evalharness.UsageTotals{})
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, output.String(), "first failure")
	require.NotContains(t, output.String(), "second failure")
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	require.ErrorIs(t, logReader(ctx, reader, capture, map[string]evalharness.UsageTotals{}), context.Canceled)
}

func TestRuntimeLogCollectorReportsAnUnavailableOutputSink(t *testing.T) {
	for _, line := range []string{"unstructured Docker warning", `{"level":"WARN","msg":"owned server stopped unexpectedly"}`} {
		read, write := io.Pipe()
		require.NoError(t, read.Close())
		capture := &evalharness.Capture{Logger: slog.New(slog.NewJSONHandler(write, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector()}
		require.ErrorContains(t, logReader(t.Context(), strings.NewReader(line+"\n"), capture, map[string]evalharness.UsageTotals{}), "benchmark console write failed")
		require.NoError(t, write.Close())
	}
}

const runtimeLogKeyCanary = "provider-log-key-canary-1739"
const runtimeLogURLCanary = "https://provider-log-canary.example/v1"

func TestRuntimeLogCollectorKeepsFirstProtectionFailureWhenTheSinkStops(t *testing.T) {
	read, write := io.Pipe()
	require.NoError(t, read.Close())
	defer write.Close()
	capture := &evalharness.Capture{Logger: slog.New(slog.NewJSONHandler(write, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector()}
	exchange := uuid.NewString()
	reason := observability.CredentialProtectionMatchingBudgetExceeded
	body, err := json.Marshal(map[string]any{"msg": "ai_exchange_payload", "exchange_id": exchange, "direction": "request",
		"payload_chunk": observability.DiagnosticBodyChunk{State: "unavailable", Reason: int(reason), ReasonCode: reason.Code(), OriginalBytes: 100}})
	require.NoError(t, err)
	logs := string(body) + "\n" + `{"level":"WARN","msg":"a later operator diagnostic"}` + "\n"
	err = logReader(t.Context(), strings.NewReader(logs), capture, map[string]evalharness.UsageTotals{})
	require.ErrorContains(t, err, "matching_work_exceeded")
	require.ErrorContains(t, err, "benchmark console write failed")
	failure := capture.FirstFailure()
	require.NotNil(t, failure)
	require.Equal(t, "server_log", failure.Source)
	require.Equal(t, "ai_exchange_payload", failure.Kind)
	require.Equal(t, exchange, failure.ExchangeID)
	require.Equal(t, 1, failure.Sequence)
	require.Equal(t, reason.Code(), failure.Reason)
}

func TestRuntimeLogCollectorReportsProtectedTransportFailure(t *testing.T) {
	const host = "provider-log-canary.example"
	const correlationID = "synthetic-correlation"
	const invocationID = "synthetic-invocation"
	const admittedText = "ordinary benchmark request"
	encodedKey := strings.ToUpper(hex.EncodeToString([]byte(runtimeLogKeyCanary)))
	failure := &net.DNSError{Err: "no such host " + runtimeLogKeyCanary + " " + encodedKey, Name: host}
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, failure }}
	var logs bytes.Buffer
	logger := observability.NewConsoleWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client := observability.DiagnosticHTTPClient(&http.Client{Transport: transport}, logger.ContextSlog(), observability.NewCredentialProtector(runtimeLogKeyCanary))
	ctx := requestctx.WithRememberInvocationIDSink(correlation.WithID(context.Background(), correlationID))
	requestctx.SetRememberInvocationID(ctx, invocationID)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, runtimeLogURLCanary+"/chat/completions", strings.NewReader(`{"messages":"`+admittedText+`"}`))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+runtimeLogKeyCanary)
	_, err = client.Do(request)
	require.ErrorIs(t, err, failure)
	require.Contains(t, logs.String(), host, "the server-side error can contain the bare endpoint")

	for _, incomplete := range []bool{false, true} {
		name, prefix := "complete", ""
		if incomplete {
			name = "missing earlier exchange"
			prefix = `{"level":"DEBUG","msg":"earlier capture","capture_state":"unavailable"}` + "\n"
		}
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			capture := &evalharness.Capture{RunID: "collector", Logger: slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: evalharness.NewRunnerCredentialProtector(runtimeLogKeyCanary, runtimeLogURLCanary)}
			usage := map[string]evalharness.UsageTotals{}
			err := logReader(ctx, io.MultiReader(strings.NewReader(prefix), bytes.NewReader(logs.Bytes())), capture, usage)
			if incomplete {
				require.ErrorContains(t, err, "capture is incomplete")
				require.Empty(t, usage)
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 1, usage["other"].Unavailable)
			}
			events := runtimeCaptureEvents(t, output.Bytes())
			require.Len(t, events, 3)
			var exchangeID string
			for index, direction := range []string{"request", "response", "transport_error"} {
				var payload runtimeWireFixture
				require.NoError(t, json.Unmarshal(events[index].Payload, &payload))
				require.Equal(t, direction, payload.Identity.Direction)
				require.Equal(t, correlationID, payload.Identity.CorrelationID)
				require.Equal(t, invocationID, payload.Identity.InvocationID)
				if index == 0 {
					exchangeID = payload.Identity.ExchangeID
					require.NotEmpty(t, exchangeID)
					require.Equal(t, `{"messages":"`+admittedText+`"}`, payload.Body)
				}
				require.Equal(t, exchangeID, payload.Identity.ExchangeID)
				if direction == "response" {
					require.Equal(t, "no_response", payload.Identity.TransportState)
					require.Empty(t, payload.Body)
				}
				if direction == "transport_error" {
					require.Equal(t, "runtime_transport_failure", events[index].Kind)
					require.Contains(t, payload.Body, "no such host")
				}
			}
			for _, forbidden := range []string{runtimeLogKeyCanary, encodedKey, runtimeLogURLCanary, host, "Authorization"} {
				require.NotContains(t, output.String(), forbidden)
			}
		})
	}
}

type runtimeWireFixture struct {
	Identity struct {
		ExchangeID     string `json:"exchange_id"`
		Direction      string `json:"direction"`
		InvocationID   string `json:"invocation_id"`
		CorrelationID  string `json:"correlation_id"`
		TransportState string `json:"transport_capture_state"`
	} `json:"identity"`
	Body string `json:"body"`
}

func runtimeCaptureEvents(t *testing.T, logs []byte) []evalharness.Event {
	t.Helper()
	var events []evalharness.Event
	var pending []observability.DiagnosticBodyChunk
	var sequence int
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record struct {
			Kind     string                             `json:"kind"`
			Sequence int                                `json:"sequence"`
			Payload  json.RawMessage                    `json:"payload"`
			Chunk    *observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		if record.Chunk == nil {
			require.Empty(t, pending)
			events = append(events, evalharness.Event{Kind: record.Kind, Payload: record.Payload})
			continue
		}
		if len(pending) == 0 {
			sequence = record.Sequence
		}
		require.Equal(t, sequence, record.Sequence)
		require.Equal(t, len(pending), record.Chunk.Index)
		pending = append(pending, *record.Chunk)
		if len(pending) == pending[0].Count {
			var protected strings.Builder
			for _, chunk := range pending {
				require.Equal(t, "captured", chunk.State)
				require.Equal(t, pending[0].Count, chunk.Count)
				require.Equal(t, pending[0].SHA256, chunk.SHA256)
				protected.WriteString(chunk.Body)
			}
			require.Equal(t, pending[0].SHA256, hashBytes([]byte(protected.String())))
			var event evalharness.Event
			require.NoError(t, json.Unmarshal([]byte(protected.String()), &event))
			require.Equal(t, record.Kind, event.Kind)
			events = append(events, event)
			pending = nil
		}
	}
	require.Empty(t, pending)
	return events
}

func runtimeCapturePayloads(t *testing.T, logs []byte) string {
	t.Helper()
	var protected strings.Builder
	for _, event := range runtimeCaptureEvents(t, logs) {
		body, err := json.Marshal(event)
		require.NoError(t, err)
		protected.Write(body)
	}
	return protected.String()
}

func runtimeEmbeddingVectorFixture() string {
	return "[" + strings.Repeat("0.00012345678,", 2800) + "0]"
}

func runtimeProviderLogFixture(t *testing.T) string {
	t.Helper()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	protector := evalharness.NewRunnerCredentialProtector(runtimeLogKeyCanary, runtimeLogURLCanary)
	for _, item := range []struct {
		name, schema string
		usage        map[string]int
	}{
		{"partition", "dense_mem_semantic_partition_response", map[string]int{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5}},
		{"assessment", "dense_mem_evidence_assessment_response", map[string]int{"prompt_tokens": 4, "completion_tokens": 3}},
		{"heading", "remember_heading_v2", map[string]int{"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3}},
		{"ontology-previous", "ontology_evidence_organization_v3", nil},
		{"ontology", "ontology_evidence_organization_v4", nil},
		{"embedding", "", map[string]int{"prompt_tokens": 7, "completion_tokens": 0, "total_tokens": 7}},
		{"other", "unknown_schema", map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 5}},
	} {
		request := map[string]any{"response_format": map[string]any{"json_schema": map[string]any{"name": item.schema}}, "public_text": strings.Repeat("Exact public Evidence. ", 1500), "api_key": runtimeLogKeyCanary, "endpoint": runtimeLogURLCanary, "password": "ordinary benchmark text"}
		if item.name == "embedding" {
			request = map[string]any{"input": []string{"Exact public Evidence."}}
		}
		for _, direction := range []string{"request", "response"} {
			var payload any = request
			if direction == "response" {
				payload = map[string]any{"usage": item.usage}
				if item.name == "embedding" {
					payload.(map[string]any)["data"] = json.RawMessage(runtimeEmbeddingVectorFixture())
				}
			}
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			observability.LogDiagnosticBody(context.Background(), logger, protector, "ai_exchange_payload", body, 16<<20,
				slog.String("exchange_id", item.name), slog.String("direction", direction))
		}
	}
	return logs.String()
}

func TestRuntimeLogCollectorDecisionAttempts(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", runtimeLogKeyCanary)
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, `{"model":"resolved","answers":[],"usage":{"input_tokens":3,"output_tokens":0}}`)
		case 2:
			io.WriteString(w, `{"model":"resolved","answers":[{"name":"match","type":"predicate","probability":0.9}],"usage":{"input_tokens":5,"output_tokens":1}}`)
		default:
			io.WriteString(w, `{"model":"resolved","answers":[{"name":"match","type":"predicate","probability":0.5}]}`)
		}
	}))
	defer server.Close()
	var logs, output bytes.Buffer
	protector := observability.NewCredentialProtector(runtimeLogKeyCanary)
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
	provider, err := decisionprovider.New(config.DecisionProviderConfig{
		Provider: "openai", APIURL: server.URL + "/v1", APIKey: runtimeLogKeyCanary, Model: "configured",
		MaxInputTokens: 32000, MaxQuestionInputTokens: 32000, TimeoutSeconds: 10, MaxConcurrency: 1,
	}, "cl100k_base", nil, logger, protector, nil)
	require.NoError(t, err)
	request := modelprovider.DecisionRequest{OperationID: uuid.NewString(), Workload: observability.AIOperationRecallReranking,
		Groups: []modelprovider.DecisionGroup{{ID: "item", Input: "private fixture input", Questions: []modelprovider.DecisionQuestion{
			{Name: "match", Type: modelprovider.DecisionPredicate, Instructions: "Does the item match?"},
		}}},
	}
	id := uuid.NewString()
	result, err := provider.Decide(correlation.WithID(t.Context(), id), request)
	require.NoError(t, err)
	require.Len(t, result.Receipts, 2)
	request.Workload = observability.AIOperationRecallAssessment
	_, err = provider.Decide(t.Context(), request)
	require.NoError(t, err)
	rejected := modelprovider.WithAdmissionCallback(t.Context(), func(context.Context) error { return context.Canceled })
	_, err = provider.Decide(rejected, request)
	require.Error(t, err)
	require.EqualValues(t, 3, calls.Load())
	server.Close()
	_, err = provider.Decide(t.Context(), request)
	require.Error(t, err)

	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	capture := evalharness.NewConsoleCapture(&output, nil, evalharness.NewRunnerCredentialProtector(server.URL), "collector")
	capture.InitialRecalls = map[string]*evalharness.InitialHops{}
	usage := map[string]evalharness.UsageTotals{}
	// Replay complete real attempts with interleaved request and response records.
	var requests, responses, completionsByID []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		var e struct{ Msg, Workload, Direction string }
		if json.Unmarshal([]byte(line), &e) != nil || e.Workload != "recall_reranking" {
			continue
		}
		switch e.Msg {
		case "decision.exchange.payload":
			if e.Direction == "request" {
				requests = append(requests, line)
			} else {
				responses = append(responses, line)
			}
		case "decision.exchange.completed":
			completionsByID = append(completionsByID, line)
		}
	}
	require.Len(t, requests, 2)
	require.Len(t, responses, 2)
	require.Len(t, completionsByID, 2)
	read := func(lines ...string) error {
		c := evalharness.NewConsoleCapture(io.Discard, nil, evalharness.NewRunnerCredentialProtector(server.URL), "joins")
		return logReader(ctx, strings.NewReader(strings.Join(lines, "\n")), c, map[string]evalharness.UsageTotals{})
	}
	require.NoError(t, read(requests[0], requests[1], responses[1], completionsByID[1], responses[0], completionsByID[0]))
	require.ErrorContains(t, read(requests[0], completionsByID[0]), "incomplete_exchange")
	require.ErrorContains(t, read(requests[0], requests[0], responses[0], completionsByID[0]), "duplicate_chunk")
	require.ErrorContains(t, read(requests[0], strings.ReplaceAll(responses[0], id, uuid.NewString()), completionsByID[0]), "decision_identity_mismatch")
	require.NoError(t, logReader(ctx, io.MultiReader(&logs, strings.NewReader(runtimeProviderLogFixture(t))), capture, usage))
	require.Equal(t, evalharness.UsageTotals{Attempts: 2, Available: 2, Input: 8, Output: 1, Total: 9}, usage[observability.AIOperationRecallReranking])
	require.Equal(t, evalharness.UsageTotals{Attempts: 2, Unavailable: 2}, usage[observability.AIOperationRecallAssessment])
	require.Equal(t, 1, usage["embedding"].Available)
	var completions, dispatched int
	for _, event := range runtimeCaptureEvents(t, output.Bytes()) {
		if event.Kind != "runtime_log" {
			continue
		}
		var log struct{ Line string }
		require.NoError(t, json.Unmarshal(event.Payload, &log))
		var entry struct {
			Msg         string
			Diagnostics modelprovider.CallDiagnostics
		}
		require.NoError(t, json.Unmarshal([]byte(log.Line), &entry))
		if entry.Msg == "decision.exchange.completed" {
			completions++
			if entry.Diagnostics.HTTPMS != nil {
				dispatched++
			}
		}
	}
	require.Equal(t, 5, completions)
	require.Equal(t, 4, dispatched)
	require.NotContains(t, output.String(), runtimeLogKeyCanary)
	require.Contains(t, runtimeCapturePayloads(t, output.Bytes()), "private fixture input")
	evidence := capture.RuntimeEvidence[hashBytes([]byte(id))]
	require.NotNil(t, evidence)
	require.Len(t, evidence.Stages, 2)
	require.True(t, evidence.Stages[0].Failed)
	require.False(t, evidence.Stages[1].Failed)
	require.NotNil(t, evidence.Stages[1].ElapsedUS)
	require.Equal(t, 5, *evidence.Stages[1].Input)
	public, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NotContains(t, string(public), "private fixture input")
	require.NotContains(t, string(public), runtimeLogKeyCanary)
}

func TestRuntimeLogCollectorRejectsIncompleteDecisionEvidence(t *testing.T) {
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	for _, tc := range []struct{ fields, reason string }{
		{`"diagnostics":null`, "invalid_decision_completion"},
		{`"diagnostics":{"http_ms":0},"capture_reason":"not_admitted","capture_state":"unavailable"`, "runtime_unavailable"},
		{`"diagnostics":{"http_ms":1},"capture_state":"interrupted"`, "runtime_interrupted"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			line := `{"msg":"decision.exchange.completed","workload":"recall_reranking",` + tc.fields + "}"
			capture := evalharness.NewConsoleCapture(io.Discard, nil, evalharness.NewRunnerCredentialProtector(), "collector")
			usage := map[string]evalharness.UsageTotals{}
			require.ErrorContains(t, logReader(ctx, strings.NewReader(line), capture, usage), tc.reason)
			require.Empty(t, usage)
		})
	}
}

func TestRuntimeLogCollectorReconstructsProtectedExchangesAndUsage(t *testing.T) {
	sql := strings.Repeat("\n\t\tSELECT source_id FROM memory_sources WHERE team_id = $1 ", 64)
	line, err := json.Marshal(map[string]string{"level": "WARN", "msg": "slow postgres query", "sql": sql})
	require.NoError(t, err)
	logs := strings.Repeat(string(line)+"\n", 700) + runtimeProviderLogFixture(t)
	var output bytes.Buffer
	protector := evalharness.NewRunnerCredentialProtector(runtimeLogKeyCanary, runtimeLogURLCanary, "fixture-control-token-832",
		"https://fixture-embedding.example/v1", "fixture-embedding-secret-832", "fixture-db-password-832", "fixture-mcp-token-832")
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
	capture := evalharness.NewConsoleCapture(&output, logger.ContextSlog(), protector, "collector")
	usage := map[string]evalharness.UsageTotals{}
	require.NoError(t, logReader(context.Background(), strings.NewReader(logs), capture, usage))
	require.Len(t, usage, 6)
	require.Equal(t, evalharness.UsageTotals{Attempts: 1, Available: 1, Input: 1, Output: 2, Total: 3}, usage["heading_assessment"])
	require.EqualValues(t, 1, usage["intake_partition"].Available)
	require.EqualValues(t, 5, usage["intake_partition"].Total)
	require.EqualValues(t, 1, usage["intake_assessment"].Partial)
	require.EqualValues(t, 4, usage["intake_assessment"].Input)
	require.EqualValues(t, 2, usage["ontology"].Unavailable)
	require.EqualValues(t, 1, usage["embedding"].Available)
	require.EqualValues(t, 7, usage["embedding"].Total)
	require.EqualValues(t, 1, usage["other"].Partial)
	for phase, total := range usage {
		if phase == "ontology" {
			require.EqualValues(t, 2, total.Attempts)
		} else {
			require.EqualValues(t, 1, total.Attempts)
		}
	}
	for _, text := range []string{logs, output.String()} {
		require.NotContains(t, text, runtimeLogKeyCanary)
		require.NotContains(t, text, runtimeLogURLCanary)
	}
	protected := runtimeCapturePayloads(t, output.Bytes())
	require.NotContains(t, protected, runtimeLogKeyCanary)
	require.NotContains(t, protected, runtimeLogURLCanary)
	require.Contains(t, protected, "ordinary benchmark text")
	events := runtimeCaptureEvents(t, output.Bytes())
	require.Len(t, events, 714)
	for _, event := range events[:700] {
		require.Equal(t, "runtime_log", event.Kind)
		var payload map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		require.Equal(t, string(line), payload["line"])
	}
	pairs := make(map[string]map[string]string)
	for _, event := range events[700:] {
		require.Equal(t, "runtime_wire_exchange", event.Kind)
		var payload runtimeWireFixture
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		if pairs[payload.Identity.ExchangeID] == nil {
			pairs[payload.Identity.ExchangeID] = make(map[string]string)
		}
		_, duplicate := pairs[payload.Identity.ExchangeID][payload.Identity.Direction]
		require.False(t, duplicate)
		pairs[payload.Identity.ExchangeID][payload.Identity.Direction] = payload.Body
	}
	require.Len(t, pairs, 7)
	require.Equal(t, `{"input":["Exact public Evidence."]}`, pairs["embedding"]["request"])
	require.Greater(t, len(pairs["embedding"]["response"]), 36_000)
	require.Equal(t, `{"data":`+runtimeEmbeddingVectorFixture()+`,"usage":{"completion_tokens":0,"prompt_tokens":7,"total_tokens":7}}`, pairs["embedding"]["response"])
	for id, pair := range pairs {
		require.Len(t, pair, 2, id)
		require.Contains(t, pair["response"], `"usage":`)
	}
	var request struct {
		PublicText string `json:"public_text"`
	}
	require.NoError(t, json.Unmarshal([]byte(pairs["partition"]["request"]), &request))
	require.Equal(t, strings.Repeat("Exact public Evidence. ", 1500), request.PublicText)
	path := filepath.Join(t.TempDir(), "server.log")
	require.NoError(t, os.WriteFile(path, []byte(logs), 0o600))
	require.NoError(t, logFile(context.Background(), path, capture))
	require.ErrorIs(t, logFile(context.Background(), path+"-missing", capture), os.ErrNotExist)
}

func TestRuntimeLogCollectorRejectsCorruptionAndIncompleteExchanges(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(runtimeProviderLogFixture(t)), "\n")
	for _, item := range []struct {
		name, field string
		value       any
		outer       bool
	}{
		{"capture unavailable", "capture_state", "unavailable", true},
		{"transport interrupted", "transport_capture_state", "interrupted", true},
		{"chunk unavailable", "state", "unavailable", false},
		{"zero chunks", "count", 0, false},
		{"unbounded chunks", "count", 1 << 20, false},
		{"invalid index", "index", -1, false},
		{"altered payload", "body", "altered public text", false},
	} {
		t.Run(item.name, func(t *testing.T) {
			var first map[string]any
			require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
			if item.outer {
				first[item.field] = item.value
			} else {
				first["payload_chunk"].(map[string]any)[item.field] = item.value
			}
			body, err := json.Marshal(first)
			require.NoError(t, err)
			broken := append([]string{string(body)}, lines[1:]...)
			require.Error(t, logReader(context.Background(), strings.NewReader(strings.Join(broken, "\n")), nil, map[string]evalharness.UsageTotals{}))
		})
	}
	for _, item := range []struct {
		name string
		logs []string
	}{
		{"missing chunk", lines[1:]},
		{"duplicate completed chunk", append(append([]string{}, lines...), lines[0])},
		{"missing provider response", lines[:len(lines)-1]},
		{"unbounded line", []string{strings.Repeat("x", (1<<20)+1)}},
	} {
		t.Run(item.name, func(t *testing.T) {
			require.Error(t, logReader(context.Background(), strings.NewReader(strings.Join(item.logs, "\n")), nil, map[string]evalharness.UsageTotals{}))
		})
	}
}

func TestRuntimeLogCollectorConcurrentStop(t *testing.T) {
	const runID = "concurrent-stop"
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, inspection string
		wantExit         bool
	}{
		{"already exited", id + " false " + runID, true},
		{"name reused", strings.Repeat("b", 64) + " false " + runID, false},
		{"running", id + " true " + runID, false},
		{"foreign", id + " false other-run", false},
		{"inspection failed", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("EVAL_SERVER_CONTAINER", "densemem-eval-"+runID+"-server")
			t.Setenv("PROOF", filepath.Join(dir, "state"))
			t.Setenv("INITIAL_ID", id)
			t.Setenv("AFTER_STOP", tc.inspection)
			const cli = `#!/bin/sh
set -eu
case "$1 $2" in
  "container inspect")
    [ "$5" = "$EVAL_SERVER_CONTAINER" ]
    if [ -e "$PROOF" ]; then
      [ -n "$AFTER_STOP" ]
      echo "$AFTER_STOP"
    else
      echo "$INITIAL_ID true concurrent-stop"
    fi ;;
  "container stop")
    [ "$5" = "$INITIAL_ID" ]
    echo stop > "$PROOF"
    exit 1 ;;
  "container wait")
    [ "$3" = "$INITIAL_ID" ]
    echo wait >> "$PROOF" ;;
  *) exit 2 ;;
esac
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(cli), 0700))
			err := stopRuntime(t.Context(), runID, false)
			proof, readErr := os.ReadFile(os.Getenv("PROOF"))
			require.NoError(t, readErr)
			if tc.wantExit {
				require.NoError(t, err)
				require.Equal(t, "stop\nwait\n", string(proof))
			} else {
				require.ErrorContains(t, err, "owned evaluation server stop failed")
				require.Equal(t, "stop\n", string(proof))
			}
		})
	}
}

func TestRuntimeLogCollectorRetrieval(t *testing.T) {
	var raw, out bytes.Buffer
	protector := observability.NewCredentialProtector()
	wire := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &raw)
	exchange := uuid.NewString()
	record := func(direction string, b []byte) {
		observability.LogDiagnosticBody(t.Context(), wire.ContextSlog(), protector, "ai_exchange_payload", b, 1<<20, slog.String("exchange_id", exchange), slog.String("direction", direction), slog.Int("status_code", 200))
	}
	v := make([]float32, 1536)
	v[1] = 0.314159
	response, err := json.Marshal(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": v}}})
	require.NoError(t, err)
	record("response", response)
	record("request", []byte(`{"input":["private fixture question"],"model":"text-embedding-3-small","dimensions":1536}`))
	search := &searchLogs{collect: true}
	ctx := context.WithValue(t.Context(), searchLogKey{}, search)
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &out)
	capture := evalharness.NewConsoleCapture(&out, logger.ContextSlog(), protector, "retrieval")
	require.NoError(t, logReader(ctx, &raw, capture, map[string]evalharness.UsageTotals{}))
	protected := runtimeCapturePayloads(t, out.Bytes())
	require.NotContains(t, protected, "0.314159")
	require.NotContains(t, protected, "private fixture question")
	require.Contains(t, protected, "body_sha256")
	m := evalharness.Manifest{Pass: "b-live-1", OutputDir: filepath.Join(t.TempDir(), "public"), EmbeddingDimensions: 1536}
	questions := []evalharness.Question{{Query: "private fixture question"}}
	require.Error(t, search.freeze(ctx, capture, m, []evalharness.Question{{Query: "absent"}}))
	require.NoError(t, search.freeze(ctx, capture, m, questions))
	require.Error(t, search.freeze(ctx, capture, m, questions))
	require.Error(t, search.exchange(ctx, capture, "bad", "response", nil, []byte(`{"data":[{"index":0,"embedding":[1]}]}`)))
}

func TestRuntimeLogCollectorRoutingAndStartup(t *testing.T) { testRuntimeLogRouting(t, "") }
func TestMCPStageTimingEvaluatorCompatibility(t *testing.T) {
	testRuntimeLogRouting(t, "{\"msg\":\"mcp_tool_timing\",\"tool\":\"recall_memory\",\"elapsed_us\":123,\"intervals\":[{\"stage\":\"join\",\"duration_us\":34}]}\n")
}
func testRuntimeLogRouting(t *testing.T, timing string) {
	for _, retrieval := range []bool{false, true} {
		ctx := t.Context()
		search := &searchLogs{}
		if retrieval {
			ctx = context.WithValue(ctx, searchLogKey{}, search)
		}
		var out bytes.Buffer
		protector := evalharness.NewRunnerCredentialProtector("fixture-private-key")
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &out)
		capture := evalharness.NewConsoleCapture(&out, logger.ContextSlog(), protector, "startup")
		logs := timing + `{"msg":"recall_decision_route","reason":"task_disabled","configured_model":"fixture-model"}
{"msg":"recall_overlap","generation":"overlap-index","lexical_us":12,"join_us":34}
{"msg":"recall_ranking","generation":42,"index_id":"ranking-index"}
{"msg":"recall_timing","stages_us":{"evidence_recall.vector.success":33}}
{"level":"FATAL","msg":"startup failed","body":"private unclassified data"}
unknown private startup text
`
		require.NoError(t, logReader(ctx, strings.NewReader(logs), capture, map[string]evalharness.UsageTotals{}))
		protected := runtimeCapturePayloads(t, out.Bytes())
		require.Contains(t, protected, "task_disabled")
		require.Contains(t, protected, "recall_overlap")
		require.Contains(t, protected, `"index_id":"overlap-index"`)
		require.Contains(t, protected, `"generation":42`)
		require.Contains(t, protected, `"index_id":"ranking-index"`)
		if retrieval {
			require.NotContains(t, protected, "private")
			require.Contains(t, protected, "unstructured_startup")
			require.Contains(t, protected, "startup_failure")
			require.EqualValues(t, 12, search.counts["lexical_us"])
			require.EqualValues(t, 34, search.counts["join_us"])
			require.EqualValues(t, 33, search.counts["evidence_recall.vector.success_us"])
		} else {
			require.Contains(t, protected, "startup failed")
		}
	}
}

func TestRuntimeLogCollectorRejectsWrongGenerationType(t *testing.T) {
	for _, line := range []string{
		`{"msg":"recall_overlap","generation":42}`,
		`{"msg":"recall_ranking","generation":"index-id"}`,
	} {
		var out bytes.Buffer
		protector := observability.NewCredentialProtector()
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &out)
		capture := evalharness.NewConsoleCapture(&out, logger.ContextSlog(), protector, "retrieval")
		search := &searchLogs{}
		ctx := context.WithValue(t.Context(), searchLogKey{}, search)
		require.EqualError(t, logReader(ctx, strings.NewReader(line), capture, map[string]evalharness.UsageTotals{}), "invalid retrieval stage timing")
		require.Empty(t, search.counts)
	}
}

func TestRetrievalEmbeddingOccurrences(t *testing.T) {
	ctx := t.Context()
	var out bytes.Buffer
	protector := observability.NewCredentialProtector()
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &out)
	c := evalharness.NewConsoleCapture(&out, logger.ContextSlog(), protector, "retrieval")
	m := evalharness.Manifest{Pass: "b-live-1", OutputDir: filepath.Join(t.TempDir(), "public"), EmbeddingDimensions: 1536, EmbeddingModel: "text-embedding-3-small"}
	s := searchLogs{collect: true, pass: m.Pass}
	response := func(value float32) []byte {
		v := make([]float32, 1536)
		v[0] = value
		b, err := json.Marshal(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": v}}})
		require.NoError(t, err)
		return b
	}
	ok := map[string]json.RawMessage{"status_code": []byte("200")}
	request := func(id, key string) {
		require.NoError(t, s.exchange(ctx, c, id, "request", nil, []byte(`{"model":"text-embedding-3-small","dimensions":1536,"input":["`+key+`"]}`)))
	}
	for id, meta := range map[string]map[string]json.RawMessage{"retry": {"status_code": []byte("503")}, "lost": {"transport_capture_state": []byte(`"no_response"`)}} {
		request(id, "x")
		require.NoError(t, s.exchange(ctx, c, id, "response", meta, response(1)))
	}
	require.NoError(t, s.exchange(ctx, c, "lost", "transport_error", nil, nil))
	for i, key := range []string{" x ", "y", "x"} {
		id := string(rune('a' + i))
		require.NoError(t, s.exchange(ctx, c, id, "response", ok, response(float32(i+1))))
		request(id, key)
	}
	require.EqualValues(t, 5, s.counts["attempts"])
	q := []evalharness.Question{{Query: "x"}, {Query: " y "}, {Query: "x"}}
	file := filepath.Join(filepath.Dir(m.OutputDir), "vectors.json")
	require.ErrorContains(t, s.freeze(ctx, c, m, q), "ambiguous_freeze")
	m.Pass = "e-fixed-1"
	require.ErrorContains(t, s.freeze(ctx, c, m, q), "inconsistent_replay")
	m.Pass = "e-live-1"
	require.NoError(t, s.freeze(ctx, c, m, q))
	require.NoFileExists(t, file)
	payload := runtimeCapturePayloads(t, out.Bytes())
	require.Contains(t, payload, `"varying_keys":1`)
	require.Contains(t, payload, `"failed_attempts":2`)
	require.ErrorContains(t, s.freeze(ctx, c, m, q[:2]), "extra_success")
	require.ErrorContains(t, s.freeze(ctx, c, m, append(q, q[0])), "missing_success")
	q[2].Query = "y"
	require.ErrorContains(t, s.freeze(ctx, c, m, q), "wrong_multiplicity")
	q[2].Query = "x"
	s.responses["c"] = s.responses["a"]
	for i := len(q); i < 1000; i++ {
		id := uuid.NewString()
		q = append(q, evalharness.Question{ID: id, Query: id})
		s.requests[id] = hashBytes([]byte(id))
		s.responses[id] = s.responses["a"]
	}
	for i := range q[:3] {
		q[i].ID = uuid.NewString()
	}
	m.Pass = "b-live-1"
	require.NoError(t, s.freeze(ctx, c, m, q))
	info, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	require.ErrorIs(t, s.freeze(ctx, c, m, q), os.ErrExist)
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after))
	files, err := os.ReadDir(filepath.Dir(file))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.ErrorContains(t, s.exchange(ctx, c, "a", "request", nil, nil), "duplicate_request")
	require.ErrorContains(t, s.exchange(ctx, c, "a", "response", ok, nil), "duplicate_response")
	delete(s.responses, "a")
	require.ErrorContains(t, s.freeze(ctx, c, m, q), "missing_response")
	delete(s.requests, "b")
	require.ErrorContains(t, s.freeze(ctx, c, m, q), "missing_request")
}

func TestRetrievalEmbeddingMalformed(t *testing.T) {
	valid := `{"data":[{"index":0,"embedding":[1` + strings.Repeat(",0", 1535) + `]}]}`
	for name, body := range map[string]string{"short": `{"data":[{"index":0,"embedding":[1]}]}`, "zero": strings.Replace(valid, "[1", "[0", 1), "null": strings.Replace(valid, ",0", ",null", 1), "overflow": strings.Replace(valid, "[1", "[1e999", 1), "index": strings.Replace(valid, "index\":0", "index\":1", 1), "model": `{"model":"other",` + valid[1:], "duplicate": `{"data":[],` + valid[1:]} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			p := observability.NewCredentialProtector()
			c := evalharness.NewConsoleCapture(&out, observability.NewConsoleWithProtector(slog.LevelDebug, p, &out).ContextSlog(), p, "retrieval")
			s := searchLogs{collect: true}
			require.Error(t, s.exchange(t.Context(), c, "bad", "response", map[string]json.RawMessage{"status_code": []byte("200")}, []byte(body)))
			require.Empty(t, s.responses)
			require.Equal(t, "retrieval_embedding", c.FirstFailure().Kind)
		})
	}
}

func TestRuntimeLogCollectorRetrievalCorrupt(t *testing.T) {
	var raw, out bytes.Buffer
	p := observability.NewCredentialProtector()
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, p, &raw)
	observability.LogDiagnosticBody(t.Context(), logger.ContextSlog(), p, "ai_exchange_payload", []byte("original"), 1024, slog.String("exchange_id", uuid.NewString()), slog.String("direction", "request"))
	c := evalharness.NewConsoleCapture(&out, observability.NewConsoleWithProtector(slog.LevelDebug, p, &out).ContextSlog(), p, "retrieval")
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{collect: true})
	require.Error(t, logReader(ctx, strings.NewReader(strings.Replace(raw.String(), "original\"", "tampered\"", 1)), c, map[string]evalharness.UsageTotals{}))
	require.Equal(t, "chunk_hash_mismatch", c.FirstFailure().Reason)
}

// Include misleading fused ranks and a long reason to exercise chunk reassembly.
type lookupFixture struct {
	Version int            `json:"version"`
	Phase   string         `json:"phase"`
	Recall  string         `json:"recall_id"`
	Lookup  *int           `json:"lookup"`
	Spaces  []hopRankSpace `json:"spaces"`
	Items   []hopItem      `json:"items"`
	Reason  string         `json:"reason"`
}

func TestInitialLookupRequiresUnambiguousRanks(t *testing.T) {
	first, second := 1, 2
	hit := hopItem{ID: "gold", Rank: 1}
	valid := hopRankLookup{Lookup: &second, Eligible: []hopItem{hit}}
	earlier := hopRankLookup{Lookup: &first, Eligible: []hopItem{hit}}
	for _, tc := range []struct {
		name    string
		phase   string
		lookups []hopRankLookup
		want    *[3]float64
	}{
		{"empty second lookup", "lookup", []hopRankLookup{earlier, {Lookup: &second, Eligible: []hopItem{}}}, &[3]float64{}},
		{"missing ranks", "lookup", []hopRankLookup{{Lookup: &second}}, nil},
		{"duplicate lookup", "lookup", []hopRankLookup{valid, valid}, nil},
		{"duplicate rank", "lookup", []hopRankLookup{{Lookup: &second, Eligible: []hopItem{hit, {ID: "other", Rank: 1}}}}, nil},
		{"fused result", "final", []hopRankLookup{valid}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &evalharness.Capture{
				InitialRecalls: map[string]*evalharness.InitialHops{},
				HopEvidence:    map[string]evalharness.CanonicalEvidence{"gold": {SourceID: "a"}, "other": {SourceID: "b"}},
			}
			c.RegisterInitial("initial", evalharness.Question{ID: "test:0", GoldSources: []string{"a"}})
			body, err := json.Marshal(lookupFixture{Version: 1, Phase: tc.phase, Recall: "initial", Lookup: &second,
				Spaces: []hopRankSpace{{Lookups: tc.lookups}}, Items: []hopItem{hit}})
			require.NoError(t, err)
			measureInitialLookup(c, body)
			require.Equal(t, tc.want, c.InitialRecalls["initial"].Recall[1])
		})
	}
}

func TestRuntimeLogCollectorSharedLookup(t *testing.T) {
	c := &evalharness.Capture{InitialRecalls: map[string]*evalharness.InitialHops{}, HopEvidence: map[string]evalharness.CanonicalEvidence{"a": {SourceID: "one"}, "b": {SourceID: "two"}}}
	c.RegisterInitial("initial", evalharness.Question{ID: "test:0", GoldSources: []string{"one", "two"}})
	var logs bytes.Buffer
	protector := observability.NewCredentialProtector()
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs).ContextSlog()
	body := func(event string, v any) {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		observability.LogDiagnosticBody(t.Context(), logger, protector, event, data, 1<<20, slog.String("diagnostic_capture_id", uuid.NewString()))
	}
	body("recall_ranked_candidates", map[string]bool{"TextRun": true, "ExpansionEnabled": false})
	for _, id := range []string{"initial", "follow-up"} {
		for i := 1; i <= 2; i++ {
			hits := []hopItem{{ID: "a", Rank: i}, {ID: "b", Rank: 6}}
			if id == "follow-up" {
				hits = nil
			}
			body("recall_hop_ranking", lookupFixture{Version: 1, Phase: "lookup", Recall: id, Lookup: &i,
				Spaces: []hopRankSpace{{Lookups: []hopRankLookup{{Lookup: &i, Eligible: hits}}}},
				Items:  []hopItem{{ID: "b", Rank: 1}, {ID: "a", Rank: 2}}, Reason: strings.Repeat("x", 3000)})
		}
		logger.Info("recall_hop_finished", "recall_id", id, "reason", "sufficient", "attempted_lookups", 2, "hop_operation", "op")
	}
	require.NoError(t, logReader(t.Context(), &logs, c, nil))
	require.Len(t, c.InitialRecalls, 1)
	h := c.InitialRecalls["initial"]
	require.Equal(t, 2, h.Attempted)
	require.Equal(t, &[3]float64{.5, .5, 1}, h.Recall[0])
	require.Equal(t, &[3]float64{0, .5, 1}, h.Recall[1])
	require.NotNil(t, c.ExpansionEnabled)
	require.False(t, *c.ExpansionEnabled)
}

func TestRuntimeLogCollectorPrivateConsoleBound(t *testing.T) {
	var out bytes.Buffer
	bounded := &boundedRuntimeLog{writer: &out, left: 2}
	_, err := bounded.Write([]byte("OK"))
	require.NoError(t, err)
	_, err = bounded.Write([]byte("private"))
	require.Error(t, err)
	require.True(t, bounded.exceeded)
	require.Equal(t, "OK", out.String())
}

func TestHeadingUnitProtectedRuntimeLogs(t *testing.T) {
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	var logs, out bytes.Buffer
	protector := evalharness.NewRunnerCredentialProtector(runtimeLogKeyCanary)
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("decision_id", "decision-1")
	logger.Info("heading_pass_started")
	logger.Debug("heading_link_excluded", "reason", "reused")
	logger.Warn("heading_publication_discarded", "reason", "access_unavailable")
	logger.Debug("heading_publication_committed", "attempt", 2)
	logger.Debug("recall_heading_candidate", "version", "v1")
	logger.Debug("unrelated_private_event")
	start := logs.Len()
	body := strings.Repeat("Atlas ", 650) + "end-of-source " + runtimeLogKeyCanary
	observability.LogDiagnosticBody(ctx, logger, protector, "heading_source", []byte(body), 1<<20)
	capture := evalharness.NewConsoleCapture(&out, nil, protector, "heading-test")
	require.NoError(t, logReader(ctx, bytes.NewReader(logs.Bytes()), capture, map[string]evalharness.UsageTotals{}))
	payload := runtimeCapturePayloads(t, out.Bytes())
	for _, field := range []string{"heading_pass_started", "heading_link_excluded", "reused", "heading_publication_discarded", "access_unavailable", "heading_publication_committed", "recall_heading_candidate", "decision-1", "heading_source", "end-of-source"} {
		require.Contains(t, payload, field)
	}
	require.NotContains(t, payload, runtimeLogKeyCanary)
	require.NotContains(t, payload, "unrelated_private_event")
	out.Reset()
	first, _, ok := strings.Cut(logs.String()[start:], "\n")
	require.True(t, ok)
	require.ErrorContains(t, logReader(ctx, strings.NewReader(first+"\n"), capture, map[string]evalharness.UsageTotals{}), "incomplete")
	require.NotContains(t, out.String(), "Atlas")
}

func TestInitialEvidenceHopRouteAndMissingChunk(t *testing.T) {
	id := uuid.NewString()
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	capture := evalharness.NewConsoleCapture(io.Discard, nil, evalharness.NewRunnerCredentialProtector(), "joins")
	capture.InitialRecalls = map[string]*evalharness.InitialHops{"r": {}}
	lines := strings.ReplaceAll(`{"msg":"recall_decision_route","correlation_id":"ID","reason":"provider_enabled"}
{"msg":"recall_hop_assessment_attempt","correlation_id":"ID","operation_id":"op","exchange_id":"ex","attempt":2,"lookup":1,"route":"decision","outcome":"validated"}
{"msg":"recall_hop_finished","correlation_id":"ID","hop_operation":"op","recall_id":"r","reason":"sufficient","attempted_lookups":1}
`, "ID", id)
	require.NoError(t, logReader(ctx, strings.NewReader(lines), capture, map[string]evalharness.UsageTotals{}))
	evidence := capture.RuntimeEvidence[hashBytes([]byte(id))]
	require.NotNil(t, evidence)
	require.Len(t, evidence.Stages, 3)
	require.Equal(t, "provider_enabled", evidence.Stages[0].Route)
	require.Equal(t, hashBytes([]byte("ex")), evidence.Stages[1].Exchange)
	require.Equal(t, 2, evidence.Stages[1].Attempt)
	require.False(t, evidence.Stages[1].Failed)
	require.Equal(t, evidence.Stages[1].Operation, evidence.Stages[2].Operation)
	require.Equal(t, "sufficient", evidence.Stages[2].Reason)
	broken := `{"msg":"recall_hop_assessment","exchange_id":"ex","payload_chunk":{"state":"captured","count":2,"index":0,"body":"part","sha256":"hash"}}`
	require.ErrorContains(t, logReader(ctx, strings.NewReader(broken), capture, map[string]evalharness.UsageTotals{}), "missing_chunks")
	require.NotNil(t, capture.FirstFailure())
	require.Equal(t, "missing_chunks", capture.FirstFailure().Reason)
}

func TestRuntimeEvidenceHopTerminalReasons(t *testing.T) {
	for reason, failed := range map[string]bool{
		"off": false, "limit_one": false, "topic_only": false, "empty": false, "sufficient": false, "no_clue": false,
		"query_limit": false, "exclusion_limit": false, "exhausted": false, "no_progress": false, "stale_evidence": false,
		"initial_degraded": true, "deadline": true, "assessment_unavailable": true, "search_degraded": true,
		"recall_hop_settings_unavailable": true, "private-canary": false,
	} {
		t.Run(reason, func(t *testing.T) {
			id := uuid.NewString()
			capture := evalharness.NewConsoleCapture(io.Discard, nil, evalharness.NewRunnerCredentialProtector(), "fixture")
			capture.InitialRecalls = map[string]*evalharness.InitialHops{"r": {}}
			event := map[string]any{"msg": "recall_hop_finished", "correlation_id": id, "recall_id": "r", "reason": reason, "attempted_lookups": 0}
			if reason != "off" && reason != "recall_hop_settings_unavailable" {
				event["hop_operation"] = "private-operation"
			}
			line, err := json.Marshal(event)
			require.NoError(t, err)
			require.NoError(t, logReader(t.Context(), bytes.NewReader(line), capture, map[string]evalharness.UsageTotals{}))
			evidence := capture.RuntimeEvidence[hashBytes([]byte(id))]
			require.NotNil(t, evidence)
			require.Len(t, evidence.Stages, 1)
			want := reason
			if reason == "private-canary" {
				want = "other"
			}
			require.Equal(t, want, evidence.Stages[0].Reason)
			require.Equal(t, failed, evidence.Stages[0].Failed)
			public, err := json.Marshal(evidence)
			require.NoError(t, err)
			require.NotContains(t, string(public), "private-")
		})
	}
}
