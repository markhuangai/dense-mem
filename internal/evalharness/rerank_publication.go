package evalharness

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

const rerankPublicationDirectory = "verified-public"
const maximumRerankPublicationBytes = 64 << 20

var errRerankPublication = errors.New("owned rerank publication unavailable")

// RecoverRerankForPublication keeps the validated recovery operation separate
// from transfer. Only a new numeric projection in the current cell's private
// directory can be uploaded. Never transfer the preexisting report bytes.
func RecoverRerankForPublication(m Manifest, corpus int, questions []Question) (Report, bool, error) {
	parent := filepath.Dir(m.OutputDir)
	expected := filepath.Join(os.Getenv("RUNNER_TEMP"), "dense-mem-eval-"+m.RunID)
	resolved, err := filepath.EvalSymlinks(parent)
	if m.RecallTrial != rerankwire.Trial || !filepath.IsAbs(expected) || m.OutputDir != filepath.Join(expected, "public") ||
		err != nil || resolved != expected {
		return Report{}, false, errRerankPublication
	}
	root, err := os.OpenRoot(expected)
	if err != nil {
		return Report{}, false, errRerankPublication
	}
	defer root.Close()
	if err := checkRerankPublicationInputs(root); err != nil {
		return Report{}, false, err
	}
	report, saved, err := RecoverScores(m, corpus, questions)
	if err != nil || report.Identity.RunID == "" {
		return report, saved, err
	}
	var projection Report
	if projection, err = rerankPublicationProjection(m, corpus, len(questions), report); err == nil {
		err = writeRerankPublication(root, projection)
	}
	return report, saved, err
}

func checkRerankPublicationInputs(root *os.Root) error {
	info, err := root.Lstat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errRerankPublication
	}
	if _, err := root.Lstat(rerankPublicationDirectory); !errors.Is(err, os.ErrNotExist) {
		return errRerankPublication
	}
	for directory, file := range map[string]string{"public": "scores.json", "score-checkpoint": scoreCheckpointHeader} {
		dir, err := root.Lstat(directory)
		if errors.Is(err, os.ErrNotExist) && directory == "score-checkpoint" {
			continue
		}
		if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0700 {
			return errRerankPublication
		}
		entry, err := root.Lstat(filepath.Join(directory, file))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !entry.Mode().IsRegular() || entry.Mode().Perm() != 0600 || entry.Size() < 2 || entry.Size() > 128<<20 {
			return errRerankPublication
		}
	}
	return nil
}

func rerankPublicationProjection(m Manifest, corpus, questions int, validated Report) (Report, error) {
	safe := NewReport(m, corpus, questions)
	if m.RecallTrial != rerankwire.Trial || !m.matchesTrialSeed(validated.Identity) {
		return Report{}, errRerankPublication
	}
	// Fixed identity, locked canonical/mapping digests and measurement-only
	// row schema. Drop raw provider attempts, runtime snapshots, free-text
	// diagnostics, arbitrary map keys and all non-closed identifiers.
	safe.Identity.CanonicalHash = validated.Identity.CanonicalHash
	safe.Identity.MappingHash = validated.Identity.MappingHash
	if _, release, ok := strings.Cut(m.SeedVersion, "Z-"); ok && release == validated.Identity.SeedRelease {
		safe.Identity.SeedRelease = release
	}
	if validated.Identity.SeedPreparationWorkers > 0 && validated.Identity.SeedPreparationWorkers <= 100 {
		safe.Identity.SeedPreparationWorkers = validated.Identity.SeedPreparationWorkers
	}
	safe.ImportedRows, safe.ElapsedMS = validated.ImportedRows, validated.ElapsedMS
	safe.ModelVerified, safe.CaptureComplete = validated.ModelVerified, validated.CaptureComplete
	if !validated.Complete {
		safe.Failure = "protected rerank evaluation incomplete"
	}
	if f := validated.CaptureFailure; f != nil {
		safe.CaptureComplete = false
		safe.CaptureFailure = &CaptureFailure{Kind: "protected_capture", Sequence: max(0, f.Sequence), Reason: "capture_incomplete"}
	}
	for _, row := range validated.Scores {
		if (row.ReaderVersion != "" || row.ReaderDigest != "") &&
			(row.ReaderVersion != readerVersion || !digestPattern.MatchString(row.ReaderDigest)) {
			return Report{}, errRerankPublication
		}
		row.TrialObservation = nil
		safe.Scores = append(safe.Scores, row)
	}
	safe.Timings = map[string]float64{}
	for _, key := range []string{"migration", "readiness", "seed_verification", "ontology_off_scoring", "final_verification",
		"runtime_shutdown", "runtime_log_capture", "scoring_capture_flush", "capture_queue_worker_ms", "capture_sink_ms",
		"answer_http_worker_ms", "scoring_through_flush"} {
		if v, present := validated.Timings[key]; present {
			safe.Timings[key] = v
		}
	}
	safe.ServerUsage = map[string]UsageTotals{}
	for _, key := range []string{"embedding", "decision_rerank", "decision_assessment"} {
		if v, present := validated.ServerUsage[key]; present {
			safe.ServerUsage[key] = v
		}
	}
	if err := FinalizeReport(&safe); err != nil || safe.Complete != validated.Complete || safe.CompletedAnswers != validated.CompletedAnswers {
		return Report{}, errRerankPublication
	}
	return safe, nil
}

func writeRerankPublication(root *os.Root, safe Report) error {
	body, err := json.Marshal(safe)
	if err != nil || len(body)+1 > maximumRerankPublicationBytes {
		return errRerankPublication
	}
	if err := root.Mkdir(rerankPublicationDirectory, 0700); err != nil {
		return errRerankPublication
	}
	file := filepath.Join(rerankPublicationDirectory, "scores.json")
	f, err := root.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errRerankPublication
	}
	n, writeErr := f.Write(append(body, '\n'))
	if writeErr == nil && n != len(body)+1 {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return errRerankPublication
	}
	return nil
}
