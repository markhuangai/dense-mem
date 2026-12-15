package evalharness

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func qualityTrace() MemoryCall {
	return MemoryCall{Tool: "trace_memory", Result: map[string]any{"evidence": map[string]any{"evidence_id": testEvidenceB, "content": "Gamma."}}}
}

func readerBucket(row CaseScore) string {
	switch {
	case !row.Completed:
		return "failed"
	case row.AnswerWords == 0:
		return "blank"
	case row.EM == 1:
		return "exact"
	case row.F1 > 0:
		return "overlap"
	default:
		return "zero"
	}
}

func TestReaderQualityDeliveryAndAnswerShape(t *testing.T) {
	cases := []struct{ answer, alias, bucket string }{
		{"Postgres", "PostgreSQL", "exact"}, {"The PostgreSQL!", "PostgreSQL", "exact"},
		{"May 2020", "May 3 2020", "overlap"}, {"red and blue", "red and blue and yellow", "overlap"},
		{"It was Postgres", "Postgres", "overlap"}, {"not Postgres", "Postgres", "overlap"},
		{"MySQL replaced Postgres", "Postgres", "overlap"}, {"I cannot tell", "Postgres", "zero"},
		{"", "Postgres", "blank"}, {"MySQL", "Postgres", "zero"}, {"Postgres", "Postgres", "failed"},
	}
	report := NewReport(Manifest{Dataset: "synthetic", Condition: "off"}, 3, len(cases)+1)
	for i, tc := range cases {
		q, o, items, mapping, canonical := scoringFixture()
		q.ID = fmt.Sprint(i)
		o.QuestionID = q.ID
		q.Answers = []string{tc.alias, "Postgres"}
		rows := o.Initial.Result["results"].([]any)
		if i%2 == 0 {
			rows[2].(map[string]any)["context"] = "Gamma."
		}
		if i == 9 {
			o.Initial.Result["results"] = []any{}
		}
		for j := range o.Hosts {
			host := &o.Hosts[j]
			host.Answer = tc.answer
			if tc.bucket == "failed" {
				host.Error = "interrupted"
			}
			if j == 1 && i != 9 {
				host.Calls = append(host.Calls, qualityTrace())
			}
		}
		scores, err := ScoreObservation(q, o, items, mapping, canonical)
		require.NoError(t, err)
		for _, score := range scores {
			require.Equal(t, tc.bucket, readerBucket(score), tc.answer)
			require.Equal(t, i%2 == 0, score.InitialTextCoverage == 1)
			require.Equal(t, i != 9 && (i%2 == 0 || score.Policy == "multi_turn"), score.FinalTextCoverage == 1)
			if score.Completed {
				em, f1 := AnswerScore(tc.answer, q.Answers)
				require.Equal(t, em, score.EM)
				require.Equal(t, f1, score.F1)
			} else {
				require.Zero(t, score.EM)
				require.Zero(t, score.F1)
			}
		}
		report.Scores = append(report.Scores, scores...)
	}
	require.NoError(t, FinalizeReport(&report))
	for _, axis := range report.Matrix {
		require.Equal(t, 10, axis.Completed)
		require.Equal(t, 1, axis.Failed)
		require.Equal(t, 1, axis.Missing)
		require.InDelta(t, 2.0/12, axis.Mean.EM, 1e-9)
	}
}

type promptControl struct {
	pack, question, policy, image, server, seed, model, host, scorer, firstMessage string
}

func matchedPrompt(a, b promptControl) bool {
	return a == b && a.firstMessage != ""
}

func TestReaderQualityMatchedInstruction(t *testing.T) {
	a := promptControl{"pack", "q", "single", "image", "server", "seed", "model", "host", "v2", bytesHash([]byte("first user message"))}
	require.True(t, matchedPrompt(a, a))
	for i := range 10 {
		b := a
		fields := []*string{&b.pack, &b.question, &b.policy, &b.image, &b.server, &b.seed, &b.model, &b.host, &b.scorer, &b.firstMessage}
		*fields[i] = "different"
		require.False(t, matchedPrompt(a, b))
	}
	a.firstMessage = ""
	require.False(t, matchedPrompt(a, a))
	accept := func(omissions, missing, wrong int, f1Delta, unsupportedDelta, validDelta float64) bool {
		return omissions >= 2 && omissions > missing+wrong && f1Delta > 0 && unsupportedDelta <= 0 && validDelta >= 0
	}
	require.True(t, accept(3, 1, 0, .1, 0, 0))
	require.False(t, accept(2, 3, 0, .1, 0, 0))
	require.False(t, accept(2, 0, 3, .1, 0, 0))
	require.False(t, accept(3, 0, 0, .1, .1, 0))
	require.False(t, accept(3, 0, 0, .1, 0, -.1))
	require.False(t, accept(3, 0, 0, 0, 0, 0))
}
