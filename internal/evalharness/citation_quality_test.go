package evalharness

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func citationBucket(s CaseScore) string {
	switch {
	case !s.Completed:
		return "failed"
	case s.AnswerWords == 0:
		return "blank"
	case s.Citations == 0:
		return "no attempt"
	case s.ValidCitations == 0:
		return "none valid"
	case s.ValidCitations < s.Citations:
		return "some valid"
	default:
		return "all valid"
	}
}

func TestCitationQualityLiteralDelivery(t *testing.T) {
	good := Citation{EvidenceID: testEvidenceA1, Quote: "Alpha."}
	trace := Citation{EvidenceID: testEvidenceB, Quote: "Gamma."}
	cases := []struct {
		name, answer string
		quotes       []Citation
		bucket       string
		gold         float64
	}{
		{"empty", "", []Citation{}, "blank", 0},
		{"uncited", "Postgres", []Citation{}, "no attempt", 0},
		{"abstention", "unknown", []Citation{}, "no attempt", 0},
		{"missing", "Postgres", []Citation{{EvidenceID: testEvidenceA1}}, "none valid", 0},
		{"whitespace", "Postgres", []Citation{{EvidenceID: testEvidenceA1, Quote: "Alpha.  "}}, "none valid", 0},
		{"wrong ID", "Postgres", []Citation{{EvidenceID: testEvidenceA2, Quote: "Alpha."}}, "none valid", 0},
		{"truncated", "Postgres", []Citation{trace}, "none valid", 0},
		{"equivalent", "Postgres", []Citation{trace}, "none valid", 0},
		{"partial", "Postgres", []Citation{good, trace}, "some valid", .5},
		{"prior and trace", "Postgres", []Citation{good, trace}, "all valid", 1},
		{"unjudged", "wrong", []Citation{{EvidenceID: testEvidenceOther, Quote: "Unjudged."}}, "all valid", 0},
		{"failure", "", []Citation{}, "failed", 0},
	}
	report := NewReport(Manifest{Condition: "off"}, 3, len(cases)+1)
	tab := map[string][3]int{}
	extra := 0
	for i, tc := range cases {
		q, o, items, mapping, canonical := scoringFixture()
		q.ID = fmt.Sprint(i)
		o.QuestionID = q.ID
		h := &o.Hosts[1]
		h.Answer, h.Citations = tc.answer, tc.quotes
		rows := o.Initial.Result["results"].([]any)
		action := hostAction{Action: "trace", EvidenceID: testEvidenceB, Citations: []Citation{}}
		switch tc.name {
		case "equivalent":
			o.Initial.Result["results"] = rows[:2]
			require.NotContains(t, deliveredText(o.Initial), testEvidenceB)
			require.Error(t, validateHostAction(action, h.Calls, []string{"trace"}))
		case "prior and trace":
			require.NoError(t, validateHostAction(action, h.Calls, []string{"trace"}))
			h.Calls = append(h.Calls, qualityTrace())
		case "unjudged":
			o.Initial.Result["results"] = append(rows, map[string]any{"evidence_id": testEvidenceOther, "context": "Unjudged."})
		case "failure":
			h.Error = "unavailable"
		}
		require.NoError(t, validateHostAction(hostAction{Action: "answer", Answer: h.Answer, Citations: h.Citations}, h.Calls, []string{"answer"}))
		scores, err := ScoreObservation(q, o, items, mapping, canonical)
		require.NoError(t, err)
		s := scores[1]
		require.Equal(t, tc.bucket, citationBucket(s), tc.name)
		require.Equal(t, tc.gold, s.CitedGoldCoverage, tc.name)
		if s.Completed {
			counts := tab[tc.bucket]
			counts[0]++
			counts[1] += int(s.EM)
			if s.CitedGoldCoverage > 0 {
				counts[2]++
			}
			tab[tc.bucket] = counts
			if s.AnswerWords > 0 && s.ValidCitations == 0 {
				extra++
			}
		}
		report.Scores = append(report.Scores, scores...)
	}
	require.NoError(t, FinalizeReport(&report))
	require.Equal(t, 1, report.Matrix[1].Missing)
	require.Equal(t, 1, report.Matrix[1].Failed)
	require.Equal(t, map[string][3]int{"blank": {1, 0, 0}, "no attempt": {2, 1, 0}, "none valid": {5, 5, 0}, "some valid": {1, 1, 1}, "all valid": {2, 1, 1}}, tab)
	require.Equal(t, 7, extra)
}

func TestCitationQualityMatchedInstruction(t *testing.T) {
	a := promptControl{"pack", "q", "multi_turn", "image", "server", "seed", "model", "host", "v2", bytesHash([]byte("user packet"))}
	contrast := func(b promptControl, missing, invalid int) string {
		if !matchedPrompt(a, b) {
			return ""
		}
		if invalid > missing {
			return "copy exactly"
		}
		if missing > 1 {
			return "require quote"
		}
		return ""
	}
	require.Equal(t, "require quote", contrast(a, 3, 1))
	require.Equal(t, "copy exactly", contrast(a, 2, 4))
	changed := a
	changed.firstMessage = ""
	require.Empty(t, contrast(changed, 3, 1))
	accept := func(validDelta int, f1Delta float64, blankDelta int) bool {
		return validDelta > 0 && f1Delta >= 0 && blankDelta <= 0
	}
	require.True(t, accept(1, 0, 0))
	require.False(t, accept(0, 0, 0))
	require.False(t, accept(1, -.1, 0))
	require.False(t, accept(1, 0, 1))
}
