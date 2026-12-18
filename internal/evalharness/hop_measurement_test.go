package evalharness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecallHopCheckpointBindsMeasurementsWithoutChangingCommittedScore(t *testing.T) {
	q, packet, corpus, mapping, canonical := scoringFixture()
	q.ID = "hotpotqa:0"
	seed := RetrievalSeed{Corpus: corpus, Mapping: mapping, Canonical: canonical}
	before := []ReplayHit{{ID: testEvidenceA1, Context: "Alpha. "}}
	after := append(append([]ReplayHit{}, before...), ReplayHit{ID: testEvidenceB, Context: "Gamma."})
	score, err := seed.ScoreReplay(q, after)
	require.NoError(t, err)
	score.Policy, score.Completed, score.MemoryCalls = "single", true, 1
	score.InitialMS, score.ElapsedMS, score.FullMS = 17, 2, 19
	score.FirstReaderVersion, score.ReaderVersion = firstReaderVersion, readerVersion
	score.FirstReaderDigest, score.ReaderDigest, err = TrialReaderDigests(q.Query, score.Policy, packet.Initial)
	require.NoError(t, err)
	score.TrialOutcome = makeTrialOutcome(score, packet.Initial, HostResult{})
	m := Manifest{Version: 3, TrialIdentity: TrialIdentity{RecallTrial: "hop", ReaderPolicy: "single"}, Strategy: "generation_hop",
		Phase: "answers", Condition: "off", OutputDir: filepath.Join(t.TempDir(), "public")}
	report := NewReport(m, len(corpus), 1)
	report.ImportedRows, report.Identity.MappingHash, report.Identity.CanonicalHash = len(corpus), strings.Repeat("a", 64), strings.Repeat("b", 64)
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	cp, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	require.NoError(t, validateHopScore(score, m.Strategy))
	require.NoError(t, cp.save(0, score))
	committed := filepath.Join(cp.directory, scoreFilename(0, score.Policy))
	saved, err := os.ReadFile(committed)
	require.NoError(t, err)

	finished := score
	finished.Timing = &TrialTiming{Version: 1, Calls: []CallTiming{{Tool: "recall_memory", ClientUS: 17000, ServerUS: 13000, Successful: true, Statements: 1, SQLOnly: 13000}}}
	finished.Membership, err = seed.MeasureSources(q, score, []string{testEvidenceA1, testEvidenceB}, after)
	require.NoError(t, err)
	initial, err := seed.ScoreReplay(q, before)
	require.NoError(t, err)
	initialMembership, err := seed.MeasureSources(q, initial, []string{testEvidenceA1}, before)
	require.NoError(t, err)
	finished.Hop = &HopMeasurement{
		Version: 1, InitialSearchUS: 7000, StopReason: "sufficient", Rounds: 2, Lookups: 1, AttemptedLookups: 1, CandidateUnionVerified: true,
		Stages: []HopStage{
			{Lookup: 0, Recall: [3]float64{initial.Recall1, initial.Recall5, initial.Recall10}, TextCoverage: initial.InitialTextCoverage, Membership: initialMembership, CandidateUnionVerified: true},
			{Lookup: 1, Recall: [3]float64{score.Recall1, score.Recall5, score.Recall10}, TextCoverage: score.InitialTextCoverage, Membership: finished.Membership, CandidateUnionVerified: true},
		},
		RecoveredTop10: []uint32{2}, DisplacedTop10: []uint32{0},
	}
	require.NoError(t, validateHopScore(finished, m.Strategy))
	require.NoError(t, cp.saveTrial([]CaseScore{finished}, []Question{q}))
	var measurement trialCheckpoint
	path := filepath.Join(cp.directory, trialCheckpointFile)
	require.NoError(t, readJSON(path, &measurement))
	receipt, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, text := range []string{testEvidenceA1, testEvidenceB, "Alpha.", "Gamma.", "source-a", "source-b"} {
		require.NotContains(t, string(receipt), text)
	}
	unchanged, err := os.ReadFile(committed)
	require.NoError(t, err)
	require.Equal(t, saved, unchanged)

	recovered := []CaseScore{score}
	require.NoError(t, measurement.join(cp.hash, recovered, []Question{q}, "hop", "generation_hop"))
	require.Equal(t, finished.Hop, recovered[0].Hop)
	require.Equal(t, finished.Membership, recovered[0].Membership)
	require.Equal(t, finished.Timing, recovered[0].Timing)
	require.Error(t, measurement.join(cp.hash, []CaseScore{score}, []Question{q}, "hop", "ordinary"))
	require.Error(t, measurement.join(strings.Repeat("c", 64), []CaseScore{score}, []Question{q}, "hop", "generation_hop"))
	wrong := score
	wrong.FirstReaderDigest = strings.Repeat("f", 64)
	require.Error(t, measurement.join(cp.hash, []CaseScore{wrong}, []Question{q}, "hop", "generation_hop"))

	t.Run("optional-only attestation cannot bypass completeness gates", func(t *testing.T) {
		optional := finished
		optional.Degraded = true
		admitted := *finished.Hop
		admitted.Rounds, admitted.StopReason, admitted.OptionalDegradation = 1, "search_degraded", true
		admitted.Assessment = &HopAssessmentWork{Attempts: 1}
		optional.Hop = &admitted

		complete := report
		complete.Identity.PR = "1"
		complete.CaptureComplete, complete.ModelVerified = true, true
		complete.Scores = []CaseScore{optional}
		require.NoError(t, FinalizeReport(&complete))
		require.True(t, complete.Complete)
		require.Equal(t, 1, complete.Matrix[0].Degraded)
		require.Equal(t, 7.0, complete.SuccessfulTimings.InitialSearch.P95)
		require.Equal(t, 17.0, complete.SuccessfulTimings.ReturnedRecall.P95)

		// A measured optional result does not certify an incomplete capture.
		broken := complete
		broken.CaptureFailure = &CaptureFailure{Kind: "runtime_logs", Reason: "fixture_capture_failed"}
		require.NoError(t, FinalizeReport(&broken))
		require.False(t, broken.Complete)

		pending := optional
		pending.Hop, pending.Membership = nil, nil
		broken = complete
		broken.Scores = []CaseScore{pending}
		require.NoError(t, FinalizeReport(&broken))
		require.False(t, broken.Complete)
		require.Nil(t, broken.SuccessfulTimings.InitialSearch)
		require.Nil(t, broken.SuccessfulTimings.ReturnedRecall)

		for _, variant := range []string{"ordinary", "unflagged", "unknown stop", "missing assessment work", "failed Recall timing"} {
			invalid := optional
			proof := admitted
			invalid.Hop = &proof
			strategy := "generation_hop"
			switch variant {
			case "ordinary":
				strategy = "ordinary"
			case "unflagged":
				invalid.Degraded = false
			case "unknown stop":
				proof.StopReason = "initial_degraded"
			case "missing assessment work":
				proof.Assessment = nil
			case "failed Recall timing":
				timing := *optional.Timing
				timing.Calls = append([]CallTiming{}, timing.Calls...)
				timing.Calls[0].Successful = false
				invalid.Timing = &timing
			}
			require.Error(t, validateHopScore(invalid, strategy), variant)
		}
	})

	got := successfulTimings(recovered)
	require.Equal(t, "hop-timing-v1", got.Version)
	require.Equal(t, 7.0, got.InitialSearch.P95)
	require.Equal(t, 17.0, got.ReturnedRecall.P95)
	require.Equal(t, 19.0, got.TimeToAnswer.P95)
	require.Nil(t, got.TimeToFailure)
	failure := finished
	failure.Completed, failure.ProviderCalls = false, 1
	failure.Timing = &TrialTiming{Version: 1, Calls: finished.Timing.Calls, ReaderWaitTiming: ReaderWaitTiming{Attempts: 1, Timeouts: 1}}
	failure.TrialOutcome = makeTrialOutcome(failure, packet.Initial, HostResult{ReaderWait: failure.Timing.ReaderWaitTiming})
	require.NoError(t, validateHopScore(failure, m.Strategy))
	got = successfulTimings([]CaseScore{failure})
	require.Nil(t, got.TimeToAnswer)
	require.Equal(t, 19.0, got.TimeToFailure.P95)
	require.Equal(t, 1, got.FailedAnswers)
	require.Equal(t, 1, got.TimedOutAnswers)
	require.Equal(t, 1, got.ReaderTimeouts)
}

func TestRecallHopSQLTimingBoundsKeepOtherCallsAtLegacyLimit(t *testing.T) {
	for _, tc := range []struct {
		name, policy, tool string
		hop, followup      bool
		n                  int
		ok                 bool
	}{
		{"legacy single 256", "single", "recall_memory", false, false, 256, true},
		{"legacy single 257", "single", "recall_memory", false, false, 257, false},
		{"ordinary multi 256", "multi_turn", "recall_memory", true, false, 256, true},
		{"ordinary multi 257", "multi_turn", "recall_memory", true, false, 257, false},
		{"generation 257", "single", "recall_memory", true, false, 257, true},
		{"generation 4096", "single", "recall_memory", true, false, 4096, true},
		{"generation 4097", "single", "recall_memory", true, false, 4097, false},
		{"follow-up Recall 257", "single", "recall_memory", true, true, 257, false},
		{"follow-up Trace 257", "single", "trace_memory", true, true, 257, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := []CallTiming{{Tool: tc.tool, Successful: true, Statements: tc.n}}
			if tc.followup {
				calls = append([]CallTiming{{Tool: "recall_memory", Successful: true, Statements: 1}}, calls...)
			}
			s := CaseScore{Policy: tc.policy, MemoryCalls: len(calls)}
			if tc.hop {
				s.TrialOutcome = &TrialOutcome{Version: 1}
			}
			err := (&TrialTiming{Version: 1, Calls: calls}).Validate(s)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestRecallHopPartialTimingCheckpointDoesNotRestoreRanking(t *testing.T) {
	q, packet, corpus, mapping, canonical := scoringFixture()
	q.ID = "hotpotqa:0"
	seed := RetrievalSeed{Corpus: corpus, Mapping: mapping, Canonical: canonical}
	score, err := seed.ScoreReplay(q, nil)
	require.NoError(t, err)
	score.Policy, score.MemoryCalls, score.InitialMS, score.FullMS = "single", 1, 7, 9
	score.FirstReaderVersion, score.FirstReaderDigest = firstReaderVersion, strings.Repeat("a", 64)
	packet.Initial.Error = "fixture initial Recall rejected"
	score.TrialOutcome = makeTrialOutcome(score, packet.Initial, HostResult{})
	m := Manifest{Version: 3, TrialIdentity: TrialIdentity{RecallTrial: "hop", ReaderPolicy: "single"}, Strategy: "generation_hop", Condition: "off", Phase: "answers", OutputDir: filepath.Join(t.TempDir(), "public")}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	r := NewReport(m, len(corpus), 1)
	cp, err := newScoreCheckpoint(m.OutputDir, r)
	require.NoError(t, err)
	require.NoError(t, cp.save(0, score))
	altered := score
	altered.Timing = &TrialTiming{Version: 1, Calls: []CallTiming{{Tool: "recall_memory", ClientUS: 7000, ServerUS: 4000, Residual: 4000, Successful: false}}}
	require.NoError(t, cp.savePartialTiming([]CaseScore{altered}, []Question{q}))
	var partial trialCheckpoint
	require.NoError(t, readJSON(filepath.Join(cp.directory, trialCheckpointFile), &partial))
	require.True(t, partial.Partial)
	rows := []CaseScore{score}
	require.NoError(t, partial.join(cp.hash, rows, []Question{q}, "hop", "generation_hop"))
	require.Equal(t, altered.Timing, rows[0].Timing)
	require.Nil(t, rows[0].Membership)
	require.Nil(t, rows[0].Hop)
	require.Error(t, partial.join(cp.hash, []CaseScore{score}, []Question{q}, "split", "ordinary"))
	r.Scores = rows
	require.NoError(t, FinalizeReport(&r))
	require.False(t, r.Complete)
	require.Equal(t, 9.0, r.SuccessfulTimings.TimeToFailure.P95)
}
