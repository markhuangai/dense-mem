package evalharness

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

const scoreCheckpointHeader = "verified-seed.json"
const scoreCheckpointFailure = "capture-failure.json"
const trialCheckpointFile = "trial-measurements.json"

type scoreCheckpoint struct {
	directory string
	hash      string
}

type checkpointScore struct {
	Seed    string    `json:"verified_seed_sha256"`
	Ordinal int       `json:"question_ordinal"`
	Score   CaseScore `json:"score"`
	Hash    string    `json:"score_sha256"`
}

type checkpointFailure struct {
	Seed    string         `json:"verified_seed_sha256"`
	Failure CaptureFailure `json:"failure"`
}

func checkpointDirectory(outputDirectory string) string {
	return filepath.Join(filepath.Dir(outputDirectory), "score-checkpoint")
}

func newScoreCheckpoint(outputDirectory string, report Report) (*scoreCheckpoint, error) {
	directory := checkpointDirectory(outputDirectory)
	if err := os.Mkdir(directory, 0o700); err != nil {
		return nil, err
	}
	header := filepath.Join(directory, scoreCheckpointHeader)
	if err := writeScoreFile(header, report); err != nil {
		return nil, err
	}
	hash, err := FileHash(header)
	if err != nil {
		return nil, err
	}
	return &scoreCheckpoint{directory: directory, hash: hash}, nil
}

func (c *scoreCheckpoint) save(ordinal int, score CaseScore) error {
	body, err := json.Marshal(score)
	if err != nil {
		return err
	}
	record := checkpointScore{Seed: c.hash, Ordinal: ordinal, Score: score, Hash: bytesHash(body)}
	return writeScoreFile(filepath.Join(c.directory, scoreFilename(ordinal, score.Policy)), record)
}

func (c *scoreCheckpoint) saveFailure(failure CaptureFailure) error {
	return writeScoreFile(filepath.Join(c.directory, scoreCheckpointFailure), checkpointFailure{Seed: c.hash, Failure: failure})
}

func scoreFilename(ordinal int, policy string) string {
	return fmt.Sprintf("%04d-%s.json", ordinal, policy)
}

// RecoverScores publishes an incomplete dataset report from committed numeric
// records when scoring was interrupted before it could write a terminal report.
func RecoverScores(manifest Manifest, corpusCount int, questions []Question) (Report, bool, error) {
	if manifest.RecallTrial != "" {
		if err := manifest.validateTrial(); err != nil {
			return Report{}, false, err
		}
		if err := manifest.checkRoster(questions); err != nil {
			return Report{}, false, err
		}
	}
	expected := NewReport(manifest, corpusCount, len(questions))
	checkIdentity := func(report Report) bool {
		identity := report.Identity
		if manifest.RecallTrial != "" {
			if !manifest.matchesTrialSeed(identity) {
				return false
			}
			identity.MappingHash = ""
		}
		identity.CanonicalHash, identity.SeedRelease, identity.SeedPreparationWorkers = "", "", 0
		return reflect.DeepEqual(identity, expected.Identity) && report.CorpusRows == expected.CorpusRows && report.ExpectedAnswers == expected.ExpectedAnswers && report.ExpectedSearches == expected.ExpectedSearches
	}
	final := filepath.Join(manifest.OutputDir, "scores.json")
	var report Report
	if err := readJSON(final, &report); err == nil {
		if !checkIdentity(report) {
			return Report{}, false, errors.New("terminal evaluation report has a different identity")
		}
		if manifest.RecallTrial == "" && report.Identity.Phase == "answers" {
			locked := make(map[string]bool, len(questions))
			for _, q := range questions {
				locked[q.ID] = true
			}
			for _, score := range report.Scores {
				if !locked[score.QuestionID] {
					return Report{}, false, errors.New("terminal answer outside locked questions")
				}
			}
			completed, complete := report.CompletedAnswers, report.Complete
			if err := FinalizeReport(&report); err != nil || completed != report.CompletedAnswers || complete != report.Complete {
				return Report{}, false, errors.New("invalid terminal answer report")
			}
		}
		if manifest.RecallTrial != "" {
			byID := make(map[string]Question, len(questions))
			for _, q := range questions {
				byID[q.ID] = q
			}
			for _, score := range report.Scores {
				q, ok := byID[score.QuestionID]
				if !ok || validateTrialScore(score, &q) != nil ||
					manifest.RecallTrial == "hop" && validateHopScore(score, report.Identity.Strategy) != nil {
					return Report{}, false, errors.New("terminal split measurements differ from locked questions")
				}
			}
			complete, completed := report.Complete, report.CompletedAnswers
			if err := FinalizeReport(&report); err != nil || complete != report.Complete || completed != report.CompletedAnswers {
				return Report{}, false, errors.New("invalid terminal split report")
			}
		}
		return report, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Report{}, false, err
	}
	dir := checkpointDirectory(manifest.OutputDir)
	header := filepath.Join(dir, scoreCheckpointHeader)
	if err := readJSON(header, &report); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Report{}, false, nil
		}
		return Report{}, false, err
	}
	canonicalHash, hashErr := hex.DecodeString(report.Identity.CanonicalHash)
	if !checkIdentity(report) || hashErr != nil || len(canonicalHash) != 32 || report.ImportedRows != corpusCount ||
		len(report.Scores) != 0 || len(report.Searches) != 0 || report.SearchSummary != nil || report.ModelVerified || report.CaptureComplete || report.Complete {
		return Report{}, false, errors.New("evaluation checkpoint seed verification has a different identity")
	}
	hash, err := FileHash(header)
	if err != nil {
		return Report{}, false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Report{}, false, err
	}
	var measurements *trialCheckpoint
	for _, entry := range entries {
		name := entry.Name()
		if name == scoreCheckpointHeader || strings.HasPrefix(name, ".scores-") {
			continue
		}
		if !entry.Type().IsRegular() {
			return Report{}, false, errors.New("evaluation checkpoint has an invalid entry")
		}
		if name == trialCheckpointFile && manifest.RecallTrial != "" {
			measurements = &trialCheckpoint{}
			if err := readJSON(filepath.Join(dir, name), measurements); err != nil {
				return Report{}, false, err
			}
			continue
		}
		if name == scoreCheckpointFailure {
			var receipt checkpointFailure
			if err := readJSON(filepath.Join(dir, name), &receipt); err != nil {
				return Report{}, false, err
			}
			if receipt.Seed != hash || receipt.Failure.Reason == "" || receipt.Failure.Kind == "" {
				return Report{}, false, errors.New("evaluation capture failure checkpoint has a different identity")
			}
			report.CaptureFailure = &receipt.Failure
			continue
		}
		var record checkpointScore
		if err := readJSON(filepath.Join(dir, name), &record); err != nil {
			return Report{}, false, err
		}
		score := record.Score
		body, err := json.Marshal(score)
		if err != nil || record.Hash != bytesHash(body) || record.Seed != hash ||
			record.Ordinal < 0 || record.Ordinal >= len(questions) || score.QuestionID != questions[record.Ordinal].ID ||
			name != scoreFilename(record.Ordinal, score.Policy) || score.Membership != nil || score.Timing != nil || score.WeightReplay != nil || score.Hop != nil ||
			manifest.RecallTrial == "" && report.Identity.Phase == "answers" && !slices.Contains(readerPolicies(report.Identity.ReaderMode), score.Policy) ||
			manifest.RecallTrial != "" && score.Policy != manifest.ReaderPolicy ||
			manifest.RecallTrial != "hop" && score.TrialOutcome != nil ||
			manifest.RecallTrial == "hop" && validateHopScore(score, report.Identity.Strategy) != nil {
			return Report{}, false, errors.New("evaluation score checkpoint is corrupt or belongs to a different run")
		}
		report.Scores = append(report.Scores, score)
	}
	if measurements != nil {
		if err := measurements.join(hash, report.Scores, questions, manifest.RecallTrial, report.Identity.Strategy); err != nil {
			return Report{}, false, err
		}
	}
	report.Failure = "scoring or preservation interrupted before the terminal report"
	report.Limitations = append(report.Limitations, "Recovered numeric checkpoints cover only committed scores. Model verification, terminal capture and server usage are unverified.")
	if err := FinalizeReport(&report); err != nil {
		return Report{}, false, err
	}
	if err := writeScoreFile(final, report); err != nil {
		return Report{}, false, err
	}
	return report, true, nil
}

func writeScoreFile(filename string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	parent := filepath.Dir(filename)
	temp, err := os.CreateTemp(parent, ".scores-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(append(body, '\n'))
	if err != nil {
		return errors.Join(err, temp.Close())
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	// Recovery runs on the same hosted runner and sees the synced record once rename succeeds.
	return os.Rename(temp.Name(), filename)
}

// The stopped-server sidecar never mutates a score that was already committed.
// Every measurement is anchored to the same verified seed header and score.
type trialMeasurement struct {
	Hop          *HopMeasurement   `json:"hop,omitempty"`
	WeightReplay *WeightReplay     `json:"weight_replay,omitempty"`
	ScoreHash    string            `json:"score_sha256"`
	Membership   *SourceMembership `json:"membership"`
	Timing       *TrialTiming      `json:"timing"`
}

type trialCheckpoint struct {
	Rows    map[string]trialMeasurement `json:"rows"`
	Hash    string                      `json:"sha256"`
	Partial bool                        `json:"partial,omitempty"`
}

func (t trialCheckpoint) digest(seed string) (string, error) {
	kind := "split-measurements-v1"
	if t.Partial {
		kind = "hop-authenticated-timing-v1"
	}
	body, err := json.Marshal([]any{kind, seed, t.Rows})
	return bytesHash(body), err
}

func (c *scoreCheckpoint) saveTrial(scores []CaseScore, questions []Question) error {
	t := trialCheckpoint{Rows: make(map[string]trialMeasurement, len(scores))}
	if len(scores) != len(questions) || len(questions) == 0 {
		return errors.New("incomplete split score roster")
	}
	for _, score := range scores {
		if score.Membership == nil || score.Timing == nil || t.Rows[score.QuestionID].ScoreHash != "" {
			return errors.New("missing or duplicate split measurements")
		}
		m := trialMeasurement{Hop: score.Hop, WeightReplay: score.WeightReplay, Membership: score.Membership, Timing: score.Timing}
		score.Hop, score.Membership, score.Timing, score.WeightReplay = nil, nil, nil, nil
		body, err := json.Marshal(score)
		if err != nil {
			return err
		}
		m.ScoreHash = bytesHash(body)
		t.Rows[score.QuestionID] = m
	}
	var err error
	t.Hash, err = t.digest(c.hash)
	if err != nil {
		return err
	}
	// Validate against the immutable records, not just the in-memory ordering.
	for i, q := range questions {
		var committed checkpointScore
		if err := readJSON(filepath.Join(c.directory, scoreFilename(i, scores[0].Policy)), &committed); err != nil {
			return err
		}
		body, err := json.Marshal(committed.Score)
		if err != nil || committed.Ordinal != i || committed.Score.QuestionID != q.ID || committed.Seed != c.hash ||
			committed.Hash != bytesHash(body) || committed.Hash != t.Rows[q.ID].ScoreHash {
			return errors.New("split measurements differ from committed score")
		}
	}
	return writeScoreFile(filepath.Join(c.directory, trialCheckpointFile), t)
}

// savePartialTiming seals independently measured durations without adding any
// ranking proof or rewriting the original committed scores.
func (c *scoreCheckpoint) savePartialTiming(scores []CaseScore, questions []Question) error {
	t := trialCheckpoint{Rows: map[string]trialMeasurement{}, Partial: true}
	ordinals := make(map[string]int, len(questions))
	for i, q := range questions {
		ordinals[q.ID] = i
	}
	for _, score := range scores {
		if score.Timing == nil || score.TrialOutcome == nil || score.Hop != nil || score.Membership != nil || score.WeightReplay != nil {
			continue
		}
		ordinal, ok := ordinals[score.QuestionID]
		if !ok || t.Rows[score.QuestionID].Timing != nil || score.Timing.Validate(score) != nil {
			return errors.New("partial timing belongs to another score")
		}
		timing := score.Timing
		score.Timing = nil
		body, err := json.Marshal(score)
		if err != nil {
			return err
		}
		var committed checkpointScore
		if err := readJSON(filepath.Join(c.directory, scoreFilename(ordinal, score.Policy)), &committed); err != nil {
			return err
		}
		verified, err := json.Marshal(committed.Score)
		if err != nil || committed.Seed != c.hash || committed.Ordinal != ordinal || committed.Score.QuestionID != score.QuestionID ||
			committed.Hash != bytesHash(verified) || committed.Hash != bytesHash(body) {
			return errors.New("partial timing does not match immutable score")
		}
		t.Rows[score.QuestionID] = trialMeasurement{ScoreHash: committed.Hash, Timing: timing}
	}
	if len(t.Rows) == 0 {
		return nil
	}
	var err error
	t.Hash, err = t.digest(c.hash)
	if err != nil {
		return err
	}
	return writeScoreFile(filepath.Join(c.directory, trialCheckpointFile), t)
}

func (t trialCheckpoint) join(seed string, scores []CaseScore, questions []Question, trial, strategy string) error {
	hash, err := t.digest(seed)
	if err != nil || t.Hash != hash ||
		t.Partial && (trial != "hop" || len(t.Rows) == 0 || len(t.Rows) > len(scores)) ||
		!t.Partial && (len(t.Rows) != len(scores) || len(scores) != len(questions)) {
		return errors.New("trial measurement checkpoint differs from verified cell")
	}
	byID := make(map[string]Question, len(questions))
	for _, q := range questions {
		byID[q.ID] = q
	}
	matched := 0
	for i, score := range scores {
		m, ok := t.Rows[score.QuestionID]
		if !ok && t.Partial {
			continue
		}
		body, err := json.Marshal(score)
		if !ok || err != nil || m.ScoreHash != bytesHash(body) || m.Timing == nil || !t.Partial && m.Membership == nil ||
			t.Partial && (m.Hop != nil || m.Membership != nil || m.WeightReplay != nil) {
			return errors.New("trial measurement checkpoint differs from committed score")
		}
		matched++
		q := byID[score.QuestionID]
		score.Hop, score.Membership, score.Timing, score.WeightReplay = m.Hop, m.Membership, m.Timing, m.WeightReplay
		if err := validateTrialScore(score, &q); err != nil {
			return err
		}
		if trial == "hop" {
			if err := validateHopScore(score, strategy); err != nil {
				return err
			}
		} else if score.Hop != nil || score.TrialOutcome != nil {
			return errors.New("hop receipts in a legacy checkpoint")
		}
		scores[i] = score
	}
	if matched != len(t.Rows) {
		return errors.New("unmatched trial measurement checkpoint")
	}
	return nil
}
