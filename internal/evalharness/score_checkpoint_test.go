package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func TestScoreFilePublishesWithDirectoryWriteAndSearchPermission(t *testing.T) {
	directory := t.TempDir()
	t.Cleanup(func() { require.NoError(t, os.Chmod(directory, 0o700)) })
	require.NoError(t, os.Chmod(directory, 0o300))
	filename := filepath.Join(directory, "scores.json")
	require.NoError(t, writeScoreFile(filename, Report{Complete: true}))
	var published Report
	require.NoError(t, readJSON(filename, &published))
	require.True(t, published.Complete)
}

func TestCaptureFailureRetryKeepsTheFirstCause(t *testing.T) {
	checkpoint, err := newScoreCheckpoint(filepath.Join(t.TempDir(), "public"), Report{})
	require.NoError(t, err)
	filename := filepath.Join(checkpoint.directory, scoreCheckpointFailure)
	require.NoError(t, os.Mkdir(filename, 0o700))
	var logs bytes.Buffer
	capture := Capture{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	capture.checkpoint.Store(checkpoint)
	capture.startQueue(func() {})
	first := CaptureFailure{Kind: "answer_wire_request", Reason: "console_write_failed", Sequence: 12}
	capture.recordFailure(first)
	require.Contains(t, logs.String(), "eval_checkpoint_write_failed")
	require.Contains(t, logs.String(), `"errno":`)
	require.NotContains(t, logs.String(), checkpoint.directory)
	require.NoError(t, os.Remove(filename))
	capture.recordFailure(CaptureFailure{Kind: "queue_drain", Reason: "capture_deadline"})
	require.NoError(t, capture.finishQueue(t.Context()))
	var saved checkpointFailure
	require.NoError(t, readJSON(filename, &saved))
	require.Equal(t, checkpointFailure{Seed: checkpoint.hash, Failure: first}, saved)
}

func TestScoreCheckpointRecoversAfterWorkerKill(t *testing.T) {
	manifest := Manifest{RunID: "42-hotpotqa-off", WorkflowRunID: "42", Dataset: "hotpotqa", Condition: "off", Model: "fixture", ContextWindowTokens: 300_000}
	question, observation, bySource, mapping, canonical := scoringFixture()
	if root := os.Getenv("DENSE_MEM_SCORE_CHECKPOINT_TEST_ROOT"); root != "" {
		manifest.OutputDir = filepath.Join(root, "public")
		report := NewReport(manifest, len(bySource), 1)
		report.Identity.CanonicalHash = strings.Repeat("a", 64)
		report.ImportedRows = len(bySource)
		checkpoint, err := newScoreCheckpoint(manifest.OutputDir, report)
		require.NoError(t, err)
		corpus := make([]CorpusItem, 0, len(bySource))
		for _, item := range bySource {
			corpus = append(corpus, item)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": observation.Initial.Result}}))
		}))
		defer server.Close()
		capture := newRunnerCaptureFixture(io.Discard, manifest.RunID)
		client := &HTTPClient{BaseURL: server.URL, Client: server.Client(), APIKey: "synthetic", Capture: capture}
		var calls atomic.Int32
		provider := scriptedAnswer(func(ctx context.Context, _ modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			if calls.Add(1) == 2 {
				require.NoError(t, os.WriteFile(filepath.Join(root, "multi-turn-started"), nil, 0o600))
				<-ctx.Done()
				return modelprovider.StructuredResult{}, ctx.Err()
			}
			answer := hostAction{Action: "answer", Answer: question.Answers[0], Citations: []Citation{}}
			data, err := json.Marshal(answer)
			return modelprovider.StructuredResult{Content: string(data)}, err
		})
		_, err = runCondition(t.Context(), manifest, corpus, []Question{question}, mapping, canonical, client, provider, checkpoint)
		t.Fatalf("worker exited before the expected kill: %v", err)
	}

	root := t.TempDir()
	manifest.OutputDir = filepath.Join(root, "public")
	require.NoError(t, os.Mkdir(manifest.OutputDir, 0o700))
	var diagnostics bytes.Buffer
	child := exec.Command(os.Args[0], "-test.run=^TestScoreCheckpointRecoversAfterWorkerKill$")
	child.Env = append(os.Environ(), "DENSE_MEM_SCORE_CHECKPOINT_TEST_ROOT="+root)
	child.Stderr, child.Stdout = &diagnostics, &diagnostics
	require.NoError(t, child.Start())
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(root, "multi-turn-started"))
		return err == nil
	}, 15*time.Second, 10*time.Millisecond)
	require.NoError(t, child.Process.Kill())
	waitErr := child.Wait()
	waited = true
	require.ErrorContains(t, waitErr, "killed", diagnostics.String())

	checkpoint := checkpointDirectory(manifest.OutputDir)
	require.NoFileExists(t, filepath.Join(checkpoint, scoreFilename(0, "multi_turn")))
	require.NoFileExists(t, filepath.Join(manifest.OutputDir, "scores.json"))
	record := filepath.Join(checkpoint, scoreFilename(0, "single"))
	original, err := os.ReadFile(record)
	require.NoError(t, err)
	var invalid checkpointScore
	require.NoError(t, json.Unmarshal(original, &invalid))
	invalid.Seed = strings.Repeat("b", 64)
	require.NoError(t, writeScoreFile(record, invalid))
	_, _, err = RecoverScores(manifest, len(bySource), []Question{question})
	require.ErrorContains(t, err, "different run")
	require.NoError(t, json.Unmarshal(original, &invalid))
	invalid.Score.F1 = 0.25
	require.NoError(t, writeScoreFile(record, invalid))
	_, _, err = RecoverScores(manifest, len(bySource), []Question{question})
	require.ErrorContains(t, err, "corrupt")
	require.NoError(t, os.WriteFile(record, []byte("{"), 0o600))
	_, _, err = RecoverScores(manifest, len(bySource), []Question{question})
	require.Error(t, err)
	require.NoFileExists(t, filepath.Join(manifest.OutputDir, "scores.json"))
	require.NoError(t, os.WriteFile(record, original, 0o600))

	var verified Report
	header := filepath.Join(checkpoint, scoreCheckpointHeader)
	require.NoError(t, readJSON(header, &verified))
	digest, err := FileHash(header)
	require.NoError(t, err)
	proof := &scoreCheckpoint{directory: checkpoint, hash: digest}
	require.NoError(t, proof.saveFailure(CaptureFailure{Phase: "scoring", Kind: "answer_wire_response", Reason: "matching_work_exceeded", Check: "payload"}))
	require.NoError(t, os.WriteFile(filepath.Join(checkpoint, ".scores-unpublished"), []byte("{"), 0o600))
	report, recovered, err := RecoverScores(manifest, len(bySource), []Question{question})
	require.NoError(t, err)
	require.True(t, recovered)
	require.False(t, report.Complete)
	require.False(t, report.CaptureComplete)
	require.Equal(t, "matching_work_exceeded", report.CaptureFailure.Reason)
	require.Equal(t, "payload", report.CaptureFailure.Check)
	require.Equal(t, 1, report.CompletedAnswers)
	require.Equal(t, readerVersion, report.Scores[0].ReaderVersion)
	require.Len(t, report.Scores[0].ReaderDigest, 64)
	require.Equal(t, 2, report.ExpectedAnswers)
	require.Equal(t, 1, report.Matrix[1].Missing)
	require.Equal(t, 1.0, report.Matrix[0].Mean.EM)
	require.NoError(t, os.WriteFile(record, []byte("{"), 0o600))
	_, recovered, err = RecoverScores(manifest, len(bySource), []Question{question})
	require.NoError(t, err)
	require.False(t, recovered, "published report takes precedence over scratch records")
}

func TestScoreCheckpointLegacyReaderFields(t *testing.T) {
	raw, err := json.Marshal(CaseScore{Policy: "single"})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "reader_input")
	var score CaseScore
	require.NoError(t, json.Unmarshal(raw, &score))
	encoded, err := json.Marshal(score)
	require.NoError(t, err)
	require.Equal(t, bytesHash(raw), bytesHash(encoded))
}

func TestScoreCheckpointCampaignRejectsCrossStageRecovery(t *testing.T) {
	m := Manifest{RunID: "42-hotpotqa-off", WorkflowRunID: "42", Dataset: "hotpotqa", PR: "7", Condition: "off", CampaignStage: "previous_prompt",
		Phase: "previous_prompt", AnswerWorkers: 6, CampaignPins: strings.Repeat("c", 64), ModelDeadline: time.Now(), OutputDir: filepath.Join(t.TempDir(), "public")}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	r := NewReport(m, 1, 1)
	r.Identity.CanonicalHash = strings.Repeat("a", 64)
	r.ImportedRows = 1
	checkpoint, err := newScoreCheckpoint(m.OutputDir, r)
	require.NoError(t, err)
	questions := []Question{{ID: "hotpotqa:0"}}
	require.NoError(t, checkpoint.save(0, CaseScore{QuestionID: questions[0].ID, Condition: "off", Policy: "single", Completed: true,
		ReaderVersion: readerVersion, ReaderDigest: strings.Repeat("b", 64), InitialDigest: strings.Repeat("c", 64)}))
	other := m
	other.Phase, other.CampaignStage = "answers", "answers"
	changedPins := m
	changedPins.CampaignPins = strings.Repeat("b", 64)
	for _, wrong := range []Manifest{other, changedPins} {
		_, _, err = RecoverScores(wrong, 1, questions)
		require.ErrorContains(t, err, "different identity")
	}
	partial, recovered, err := RecoverScores(m, 1, questions)
	require.NoError(t, err)
	require.True(t, recovered)
	require.False(t, partial.Complete)
	require.Equal(t, 1, partial.CompletedAnswers)
	require.Equal(t, r.Identity, partial.Identity)
	_, _, err = RecoverScores(other, 1, questions)
	require.ErrorContains(t, err, "different identity")
}
