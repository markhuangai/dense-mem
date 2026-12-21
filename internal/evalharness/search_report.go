package evalharness

import (
	"errors"
	"sort"
)

type SearchObservation struct {
	ID        string  `json:"question_id"`
	Digest    string  `json:"initial_sha256"`
	Completed bool    `json:"completed"`
	Degraded  bool    `json:"degraded"`
	Empty     bool    `json:"empty"`
	MS        float64 `json:"elapsed_ms"`
	R1        float64 `json:"recall_at_1"`
	R5        float64 `json:"recall_at_5"`
	R10       float64 `json:"recall_at_10"`
	Coverage  float64 `json:"initial_supporting_text_coverage"`
}
type SearchSummary struct {
	Completed int      `json:"completed"`
	Missing   int      `json:"missing"`
	Failed    int      `json:"failed"`
	Empty     int      `json:"empty"`
	Degraded  int      `json:"degraded"`
	R1        float64  `json:"recall_at_1"`
	R5        float64  `json:"recall_at_5"`
	R10       float64  `json:"recall_at_10"`
	All5      float64  `json:"all_support_at_5"`
	All10     float64  `json:"all_support_at_10"`
	Coverage  float64  `json:"initial_supporting_text_coverage"`
	P50       *float64 `json:"p50_ms"`
	P95       *float64 `json:"p95_ms"`
	P99       *float64 `json:"p99_ms"`
}

func finalizeSearches(report *Report) error {
	n := report.ExpectedSearches
	if n <= 0 || len(report.Scores) > n || report.ExpectedAnswers != 0 || report.Identity.Condition != scoringCondition || !passPattern.MatchString(report.Identity.Pass) {
		return errors.New("invalid retrieval denominator or identity")
	}
	summary := &SearchSummary{Missing: n - len(report.Scores)}
	seen := map[string]bool{}
	var elapsed []float64
	for _, s := range report.Scores {
		if s.Policy != "retrieval" || s.Condition != scoringCondition || s.QuestionID == "" || seen[s.QuestionID] || len(s.InitialDigest) != 64 || s.InitialMS < 0 {
			return errors.New("invalid or duplicate retrieval observation")
		}
		seen[s.QuestionID] = true
		if s.Degraded {
			summary.Degraded++
		}
		if s.InitialEmpty {
			summary.Empty++
		}
		if s.Completed && !s.Degraded {
			summary.Completed++
			summary.R1 += s.Recall1
			summary.R5 += s.Recall5
			summary.R10 += s.Recall10
			if s.AllSupport5 {
				summary.All5++
			}
			if s.AllSupport {
				summary.All10++
			}
			summary.Coverage += s.InitialTextCoverage
		} else {
			summary.Failed++
		}
		if s.Completed && !s.Degraded {
			elapsed = append(elapsed, s.InitialMS)
		}
		report.Searches = append(report.Searches, SearchObservation{ID: s.QuestionID, Digest: s.InitialDigest, Completed: s.Completed, Degraded: s.Degraded, Empty: s.InitialEmpty, MS: s.InitialMS, R1: s.Recall1, R5: s.Recall5, R10: s.Recall10, Coverage: s.InitialTextCoverage})
	}
	sort.Slice(report.Searches, func(i, j int) bool { return report.Searches[i].ID < report.Searches[j].ID })
	for _, x := range []*float64{&summary.R1, &summary.R5, &summary.R10, &summary.All5, &summary.All10, &summary.Coverage} {
		*x /= float64(n)
	}
	if times := nearestRankTimes(elapsed); times != nil {
		summary.P50, summary.P95, summary.P99 = &times.P50, &times.P95, &times.P99
	}
	report.Scores = nil
	report.SearchSummary = summary
	report.Complete = summary.Completed == n && report.Failure == "" && report.CaptureComplete && report.CaptureFailure == nil && report.ModelVerified && report.ImportedRows == report.CorpusRows
	return nil
}

type ReplayHit struct {
	ID      string `json:"evidence_id"`
	Context string `json:"context"`
}

func (s *RetrievalSeed) ScoreReplay(q Question, hits []ReplayHit) (CaseScore, error) {
	rows := make([]any, 0, len(hits))
	for _, h := range hits {
		rows = append(rows, map[string]any{"evidence_id": h.ID, "context": h.Context})
	}
	score, _, err := scoreInitial(q, Observation{QuestionID: q.ID, Condition: scoringCondition, Initial: MemoryCall{Tool: "recall_memory", Result: map[string]any{"results": rows}}}, s.Corpus, s.Mapping, s.Canonical)
	return score, err
}

type LatencyQuantiles struct {
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
	P99 float64 `json:"p99_ms"`
}

func nearestRankTimes(values []float64) *LatencyQuantiles {
	if len(values) == 0 {
		return nil
	}
	sort.Float64s(values)
	quantile := func(p int) float64 { return values[(len(values)*p-1)/100] }
	return &LatencyQuantiles{P50: quantile(50), P95: quantile(95), P99: quantile(99)}
}
