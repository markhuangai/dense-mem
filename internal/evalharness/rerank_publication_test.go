package evalharness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestRerankPublicationContainsOnlyVerifiedNumericProjection(t *testing.T) {
	const canary = "SYNTHETIC_PRIVATE_PROVIDER_HANDOFF"
	const seed = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mapping, canonical, source := strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 40)
	m := Manifest{RunID: "42-hotpotqa-off-multi_turn", WorkflowRunID: "42", Dataset: "hotpotqa",
		Mode: "live", Operation: "run", Phase: "answers", Condition: "off", SeedImage: seed, SourceRevision: source,
		TrialIdentity: TrialIdentity{RecallTrial: "rerank", ReaderPolicy: "multi_turn", RunAttempt: 1, SeedVersion: "20261215T154439000Z-v2.9.6"},
		RerankBinding: rerankwire.JobBinding{Version: 3, WorkflowRunID: "42", RunAttempt: 1, JobID: "77", WorkflowSHA: source,
			HeadRef: "refs/heads/feature", PreviewStatusID: "5", ProductionE2EStatusID: "6", RepositoryCIStatusID: "7"}}
	pins := map[string]any{"hotpotqa": map[string]string{"image": seed, "mapping_sha256": mapping, "canonical_sha256": canonical},
		"musique": map[string]string{}, "popqa": map[string]string{}, "nq_rear": map[string]string{}, "2wikimultihopqa": map[string]string{}}
	encoded, err := json.Marshal(pins)
	require.NoError(t, err)
	t.Setenv("EVAL_PINNED_SEEDS", string(encoded))
	trustedTerminal := NewReport(m, 11, 1000)
	trustedTerminal.Identity.MappingHash, trustedTerminal.Identity.CanonicalHash = mapping, canonical
	trustedTerminal.ImportedRows = 11
	trustedTerminal.Identity.SeedRelease, trustedTerminal.Identity.SeedPreparationWorkers = "v2.9.6", 6
	trustedTerminal.NativeMeasurements = []NativeObservation{{ProviderAttempts: []NativeAttempt{{TeamID: canary, AssessmentID: canary}}}}
	trustedTerminal.CaptureFailure = &CaptureFailure{Kind: canary, ExchangeID: canary, Reason: canary, Sequence: 4}
	trustedTerminal.Failure = canary
	trustedTerminal.Limitations = []string{canary}
	trustedTerminal.Timings = map[string]float64{canary: 20, "ontology_off_scoring": 12}
	trustedTerminal.ServerUsage = map[string]UsageTotals{canary: {Attempts: 200}, "decision_rerank": {Attempts: 1}}
	safe, err := rerankPublicationProjection(m, 11, 1000, trustedTerminal)
	require.NoError(t, err)
	require.False(t, safe.Complete || safe.CaptureComplete)
	require.Equal(t, 1000, safe.ExpectedAnswers)
	require.Equal(t, "v2.9.6", safe.Identity.SeedRelease)
	require.Equal(t, 6, safe.Identity.SeedPreparationWorkers)
	require.Equal(t, "capture_incomplete", safe.CaptureFailure.Reason)
	require.Equal(t, 4, safe.CaptureFailure.Sequence)
	require.Empty(t, safe.NativeMeasurements)
	require.Equal(t, 1, safe.ServerUsage["decision_rerank"].Attempts)
	require.Equal(t, 12.0, safe.Timings["ontology_off_scoring"])
	b, err := json.Marshal(safe)
	require.NoError(t, err)
	require.NotContains(t, string(b), canary)
	require.NotContains(t, string(b), "exchange_id")
	require.Equal(t, m.RerankBinding, safe.Identity.RerankBinding)

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	require.NoError(t, writeRerankPublication(root, safe))
	file := filepath.Join(root.Name(), rerankPublicationDirectory, "scores.json")
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, append(b, '\n'), before)
	require.ErrorIs(t, writeRerankPublication(root, safe), errRerankPublication)
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, before, after)

	foreignReader := trustedTerminal
	foreignReader.Scores = []CaseScore{{ReaderVersion: "unrecognized-reader"}}
	_, err = rerankPublicationProjection(m, 11, 1000, foreignReader)
	require.ErrorIs(t, err, errRerankPublication)
	miscount := trustedTerminal
	miscount.CompletedAnswers = 1
	_, err = rerankPublicationProjection(m, 11, 1000, miscount)
	require.ErrorIs(t, err, errRerankPublication)

	trustedTerminal.Identity.CanonicalHash = strings.Repeat("e", 64)
	_, err = rerankPublicationProjection(m, 11, 1000, trustedTerminal)
	require.ErrorIs(t, err, errRerankPublication)
}

func TestRerankPublicationRejectsInputsOutsideItsOwnedFileShape(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	require.ErrorIs(t, checkRerankPublicationInputs(root), errRerankPublication, "a public input directory must actually exist")
	require.NoError(t, root.Mkdir("public", 0o700))
	require.NoError(t, checkRerankPublicationInputs(root), "an unstarted checkpoint has no terminal score file")
	require.NoError(t, root.WriteFile("public/scores.json", []byte("{}"), 0o644))
	require.NoError(t, root.Chmod("public/scores.json", 0o644))
	info, err := root.Lstat("public/scores.json")
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	require.ErrorIs(t, checkRerankPublicationInputs(root), errRerankPublication, "a shared terminal score is not a private input")
	require.NoError(t, root.Chmod("public/scores.json", 0o600))
	require.NoError(t, checkRerankPublicationInputs(root))
	require.NoError(t, root.Mkdir(rerankPublicationDirectory, 0o700))
	require.ErrorIs(t, checkRerankPublicationInputs(root), errRerankPublication, "a second publication must never overwrite the preceding one")
	require.NoError(t, root.Remove(rerankPublicationDirectory))
	require.NoError(t, root.Chmod(".", 0o755))
	require.ErrorIs(t, checkRerankPublicationInputs(root), errRerankPublication, "the cell directory itself must be private")
}
