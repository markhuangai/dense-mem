package evalharness

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"sort"
	"strings"
	"unicode"
)

type CaseScore struct {
	Rerank              *RerankMeasurement        `json:"rerank,omitempty"`
	RerankPartial       *RerankPartialMeasurement `json:"rerank_partial,omitempty"`
	RerankUnavailable   string                    `json:"rerank_unavailable,omitempty"`
	Hop                 *HopMeasurement           `json:"hop,omitempty"`
	TrialOutcome        *TrialOutcome             `json:"trial_outcome,omitempty"`
	WeightReplay        *WeightReplay             `json:"weight_replay,omitempty"`
	FirstReaderVersion  string                    `json:"first_reader_version,omitempty"`
	FirstReaderDigest   string                    `json:"first_reader_sha256,omitempty"`
	Membership          *SourceMembership         `json:"membership,omitempty"`
	Timing              *TrialTiming              `json:"timing,omitempty"`
	TrialObservation    *Observation              `json:"-"`
	ReaderVersion       string                    `json:"reader_input_version,omitempty"`
	ReaderDigest        string                    `json:"reader_input_sha256,omitempty"`
	InitialMS           float64                   `json:"initial_ms"`
	InitialDigest       string                    `json:"initial_sha256"`
	AnswerWords         int                       `json:"answer_words"`
	FullMS              float64                   `json:"full_ms"`
	InitialEmpty        bool                      `json:"initial_empty"`
	AllSupport5         bool                      `json:"all_support_at_5"`
	Degraded            bool                      `json:"degraded"`
	QuestionID          string                    `json:"question_id"`
	Condition           string                    `json:"condition"`
	Policy              string                    `json:"policy"`
	Completed           bool                      `json:"completed"`
	Recall1             float64                   `json:"recall_at_1"`
	Recall5             float64                   `json:"recall_at_5"`
	Recall10            float64                   `json:"recall_at_10"`
	AllSupport          bool                      `json:"all_support_retrieved"`
	InitialTextCoverage float64                   `json:"initial_supporting_text_coverage"`
	FinalTextCoverage   float64                   `json:"final_supporting_text_coverage"`
	EM                  float64                   `json:"exact_match"`
	F1                  float64                   `json:"f1"`
	Citations           int                       `json:"citations"`
	ValidCitations      int                       `json:"valid_citations"`
	CitedGoldCoverage   float64                   `json:"cited_gold_source_coverage"`
	MemoryCalls         int                       `json:"memory_calls"`
	ProviderCalls       int                       `json:"provider_calls"`
	UsageUnavailable    int                       `json:"usage_unavailable"`
	UsageUnreconciled   int                       `json:"usage_unreconciled"`
	InputTokens         int                       `json:"reported_input_tokens"`
	OutputTokens        int                       `json:"reported_output_tokens"`
	TotalTokens         int                       `json:"reported_total_tokens"`
	ElapsedMS           float64                   `json:"elapsed_ms"`
}

type AxisSummary struct {
	MeanAnswerWords     float64   `json:"mean_answer_words"`
	Degraded            int       `json:"degraded_initial_searches"`
	Condition           string    `json:"condition"`
	Policy              string    `json:"policy"`
	Expected            int       `json:"expected"`
	Observed            int       `json:"observed"`
	Completed           int       `json:"completed"`
	Failed              int       `json:"failed"`
	Missing             int       `json:"missing"`
	Mean                CaseScore `json:"mean"`
	Citations           int       `json:"citations"`
	ValidCitations      int       `json:"valid_citations"`
	NoCitations         int       `json:"answers_without_citations"`
	MemoryCalls         int       `json:"memory_calls"`
	ProviderCalls       int       `json:"provider_calls"`
	UsageUnavailable    int       `json:"usage_unavailable"`
	UsageUnreconciled   int       `json:"usage_unreconciled"`
	InputTokens         int       `json:"reported_input_tokens"`
	OutputTokens        int       `json:"reported_output_tokens"`
	TotalTokens         int       `json:"reported_total_tokens"`
	HostElapsedMS       float64   `json:"host_elapsed_ms"`
	ThroughputPerSecond *float64  `json:"successful_answers_per_host_second"`
	AllSupportRecovery  float64   `json:"all_support_recovery_rate"`
}

type Reproducibility struct {
	TrialIdentity
	RerankBinding          rerankwire.JobBinding `json:"rerank_binding,omitzero"`
	Strategy               string                `json:"retrieval_strategy,omitempty"`
	MappingHash            string                `json:"mapping_sha256,omitempty"`
	HistoryPolicy          string                `json:"history_policy,omitempty"`
	TextFollowupPolicy     string                `json:"text_followup_policy,omitempty"`
	Phase                  string                `json:"evaluation_phase"`
	Pass                   string                `json:"retrieval_pass,omitempty"`
	PromptHash             string                `json:"prompt_sha256,omitempty"`
	PR                     string                `json:"pr_number,omitempty"`
	Version                int                   `json:"version"`
	RunID                  string                `json:"run_id"`
	WorkflowRunID          string                `json:"workflow_run_id"`
	SourceRevision         string                `json:"source_revision"`
	Image                  string                `json:"image"`
	RegistryHash           string                `json:"registry_sha256"`
	Dataset                string                `json:"dataset"`
	Condition              string                `json:"condition,omitempty"`
	Model                  string                `json:"model"`
	EmbeddingModel         string                `json:"embedding_model"`
	EmbeddingDimensions    int                   `json:"embedding_dimensions"`
	ContextWindowTokens    int                   `json:"context_window_tokens"`
	AnswerWorkers          int                   `json:"answer_workers"`
	SeedImage              string                `json:"seed_image,omitempty"`
	SeedRelease            string                `json:"seed_base_release,omitempty"`
	SeedPreparationWorkers int                   `json:"seed_preparation_workers,omitempty"`
	CanonicalHash          string                `json:"canonical_sha256"`
	ScoringPolicy          string                `json:"scoring_policy"`
}

type Report struct {
	SuccessfulTimings  *SuccessfulTimings     `json:"successful_timings,omitempty"`
	RetrievalCounters  map[string]int64       `json:"retrieval_counters,omitempty"`
	ExpectedSearches   int                    `json:"expected_searches,omitempty"`
	Searches           []SearchObservation    `json:"searches,omitempty"`
	SearchSummary      *SearchSummary         `json:"search_summary,omitempty"`
	Identity           Reproducibility        `json:"identity"`
	Complete           bool                   `json:"complete"`
	CaptureComplete    bool                   `json:"capture_complete"`
	CaptureFailure     *CaptureFailure        `json:"capture_failure,omitempty"`
	ModelVerified      bool                   `json:"model_verified_before_cutoff"`
	Failure            string                 `json:"failure,omitempty"`
	ExpectedAnswers    int                    `json:"expected_answers"`
	CompletedAnswers   int                    `json:"completed_answers"`
	CorpusRows         int                    `json:"corpus_rows"`
	ImportedRows       int                    `json:"restored_rows"`
	ElapsedMS          float64                `json:"elapsed_ms"`
	Timings            map[string]float64     `json:"timings_ms,omitempty"`
	Scores             []CaseScore            `json:"scores"`
	Matrix             []AxisSummary          `json:"comparison_matrix"`
	NativeMeasurements []NativeObservation    `json:"native_measurements"`
	ServerUsage        map[string]UsageTotals `json:"server_usage"`
	CostUSD            *float64               `json:"measured_cost_usd"`
	Limitations        []string               `json:"limitations"`
}

func NormalizeAnswer(answer string) string {
	answer = strings.ToLower(answer)
	answer = strings.Map(func(r rune) rune {
		if r < 128 && (r >= 33 && r <= 47 || r >= 58 && r <= 64 || r >= 91 && r <= 96 || r >= 123 && r <= 126) {
			return -1
		}
		return r
	}, answer)
	words := strings.FieldsFunc(answer, unicode.IsSpace)
	out := words[:0]
	for _, word := range words {
		if word != "a" && word != "an" && word != "the" {
			out = append(out, word)
		}
	}
	return strings.Join(out, " ")
}

const answerScoringPolicy = "public-rag-em-f1-canonical-sources-v2"

type normalizationEdge struct {
	Blank           bool `json:"blank"`
	Stripped        bool `json:"stripped"`
	BlankAlias      bool `json:"blank_alias"`
	StrippedAlias   bool `json:"stripped_alias"`
	LiteralFallback bool `json:"literal_fallback"`
	Winner          *int `json:"winning_alias_ordinal"`
}

func AnswerScore(answer string, aliases []string) (float64, float64) {
	em, f1, _ := scoreAnswer(answer, aliases)
	return em, f1
}

func scoreAnswer(answer string, aliases []string) (float64, float64, *normalizationEdge) {
	answer = strings.TrimSpace(answer)
	normalized := NormalizeAnswer(answer)
	predicted := strings.Fields(normalized)
	edge := normalizationEdge{Blank: answer == "", Stripped: answer != "" && normalized == ""}
	em, f1 := 0.0, 0.0
	for i, alias := range aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			edge.BlankAlias = true
			continue
		}
		gold := NormalizeAnswer(alias)
		edge.StrippedAlias = edge.StrippedAlias || gold == ""
		if edge.Blank {
			continue
		}
		if normalized == gold {
			if gold == "" {
				edge.LiteralFallback = true
				if !strings.EqualFold(answer, alias) {
					continue
				}
			}
			if em == 0 {
				edge.Winner = &i
			}
			em, f1 = 1, 1
			continue
		}
		expected := strings.Fields(gold)
		if len(predicted) == 0 || len(expected) == 0 {
			continue
		}
		counts := map[string]int{}
		for _, token := range expected {
			counts[token]++
		}
		common := 0
		for _, token := range predicted {
			if counts[token] > 0 {
				common++
				counts[token]--
			}
		}
		if common > 0 {
			candidate := 2 * float64(common) / float64(len(predicted)+len(expected))
			if candidate > f1 {
				f1 = candidate
				edge.Winner = &i
			}
		}
	}
	if edge.Blank || edge.Stripped || edge.BlankAlias || edge.StrippedAlias {
		return em, f1, &edge
	}
	return em, f1, nil
}

func ScoreObservation(question Question, observation Observation, corpus map[string]CorpusItem, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence) ([]CaseScore, error) {
	scorer, err := newAnswerScorer(question, observation, corpus, mapping, canonical)
	if err != nil {
		return nil, err
	}
	result := []CaseScore{}
	seen := map[string]bool{}
	for _, host := range observation.Hosts {
		if seen[host.Policy] {
			return nil, errors.New("duplicate or invalid answer policy")
		}
		seen[host.Policy] = true
		score, _, err := scorer(host)
		if err != nil {
			return nil, err
		}
		result = append(result, score)
	}
	if len(result) != 2 {
		return nil, errors.New("observation lacks an answer policy")
	}
	return result, nil
}

func scoreInitial(question Question, observation Observation, corpus map[string]CorpusItem, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence) (CaseScore, func([]MemoryCall) float64, error) {
	if question.ID != observation.QuestionID || observation.Condition != scoringCondition {
		return CaseScore{}, nil, errors.New("observation identity mismatch")
	}
	gold := map[string]bool{}
	for _, id := range question.GoldSources {
		if _, ok := corpus[id]; !ok {
			return CaseScore{}, nil, errors.New("unmapped gold source")
		}
		gold[id] = true
	}
	if len(gold) == 0 {
		return CaseScore{}, nil, errors.New("question has no gold sources")
	}
	recall := func(k int) float64 {
		if observation.Initial.Error != "" {
			return 0
		}
		found := map[string]bool{}
		rows, _ := observation.Initial.Result["results"].([]any)
		for index, raw := range rows {
			if index >= k {
				break
			}
			row, _ := raw.(map[string]any)
			evidence := canonical[stringValue(row["evidence_id"])]
			if gold[evidence.SourceID] {
				found[evidence.SourceID] = true
			}
		}
		return float64(len(found)) / float64(len(gold))
	}
	coverage := func(calls []MemoryCall) float64 {
		delivered := map[string][]string{}
		for _, call := range calls {
			for id, texts := range deliveredText(call) {
				delivered[id] = append(delivered[id], texts...)
			}
		}
		recovered := 0
		for source := range gold {
			parts := mapping.Partitions[source]
			complete := len(parts) > 0
			for _, part := range parts {
				runes := []rune(corpus[source].Content)
				if part.SpanStart < 0 || part.SpanEnd > len(runes) || part.SpanEnd <= part.SpanStart {
					return 0
				}
				quote := string(runes[part.SpanStart:part.SpanEnd])
				found := false
				for _, text := range delivered[part.EvidenceID] {
					found = found || strings.Contains(text, quote)
				}
				complete = complete && found
			}
			if complete {
				recovered++
			}
		}
		return float64(recovered) / float64(len(gold))
	}

	initial := observation.Initial
	rows, _ := initial.Result["results"].([]any)
	degraded, _ := initial.Result["degradations"].([]any)
	ordered := make([][]string, 0, len(rows))
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		id := stringValue(row["evidence_id"])
		ordered = append(ordered, []string{canonical[id].SourceID, id, stringValue(row["context"])})
	}
	packet, err := json.Marshal(ordered)
	if err != nil {
		return CaseScore{}, nil, err
	}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		if _, ok := canonical[stringValue(row["evidence_id"])]; !ok && initial.Error == "" {
			return CaseScore{}, nil, errors.New("unmapped initial Evidence")
		}
	}
	score := CaseScore{QuestionID: question.ID, Condition: scoringCondition, Recall1: recall(1), Recall5: recall(5), Recall10: recall(10),
		InitialMS: initial.ElapsedMS, InitialEmpty: len(rows) == 0, InitialDigest: bytesHash(packet), Degraded: len(degraded) > 0,
		InitialTextCoverage: coverage([]MemoryCall{initial})}
	score.AllSupport5 = score.Recall5 == 1
	score.AllSupport = score.Recall10 == 1
	return score, coverage, nil
}

func newAnswerScorer(question Question, observation Observation, corpus map[string]CorpusItem, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence) (func(HostResult) (CaseScore, *normalizationEdge, error), error) {
	first, coverage, err := scoreInitial(question, observation, corpus, mapping, canonical)
	if err != nil {
		return nil, err
	}
	gold := map[string]bool{}
	for _, id := range question.GoldSources {
		gold[id] = true
	}
	return func(host HostResult) (CaseScore, *normalizationEdge, error) {
		if host.Policy != "single" && host.Policy != "multi_turn" {
			return CaseScore{}, nil, errors.New("duplicate or invalid answer policy")
		}
		if len(host.Calls) == 0 || len(host.Calls) > 8 || host.Policy == "single" && len(host.Calls) != 1 {
			return CaseScore{}, nil, errors.New("invalid memory call count")
		}
		initial, _ := json.Marshal(observation.Initial)
		shared, _ := json.Marshal(host.Calls[0])
		if string(initial) != string(shared) {
			return CaseScore{}, nil, errors.New("host initial Recall packet changed")
		}
		score := first
		if host.FirstReaderDigest != "" {
			score.FirstReaderVersion, score.FirstReaderDigest = firstReaderVersion, host.FirstReaderDigest
		}
		score.ReaderVersion, score.ReaderDigest = host.ReaderVersion, host.ReaderDigest
		score.Policy, score.Completed = host.Policy, host.Error == ""
		score.FinalTextCoverage = coverage(host.Calls)
		score.MemoryCalls, score.ProviderCalls = len(host.Calls), len(host.Attempts)
		score.ElapsedMS, score.FullMS = host.ElapsedMS, host.ElapsedMS+score.InitialMS
		score.AnswerWords = len(strings.Fields(host.Answer))
		var edge *normalizationEdge
		if score.Completed {
			score.EM, score.F1, edge = scoreAnswer(host.Answer, question.Answers)
		}
		texts := map[string][]string{}
		for _, call := range host.Calls {
			for id, values := range deliveredText(call) {
				texts[id] = append(texts[id], values...)
			}
		}
		cited := map[string]bool{}
		for _, citation := range host.Citations {
			score.Citations++
			valid := false
			for _, text := range texts[citation.EvidenceID] {
				valid = valid || citation.Quote != "" && strings.Contains(text, citation.Quote)
			}
			if _, ok := canonical[citation.EvidenceID]; !ok {
				valid = false
			}
			if !valid {
				continue
			}
			score.ValidCitations++
			for source := range gold {
				for _, part := range mapping.Partitions[source] {
					if part.EvidenceID == citation.EvidenceID && strings.Contains(corpus[source].Content, citation.Quote) {
						cited[source] = true
					}
				}
			}
		}
		score.CitedGoldCoverage = float64(len(cited)) / float64(len(gold))
		for _, attempt := range host.Attempts {
			switch attempt.UsageState {
			case "unavailable":
				score.UsageUnavailable++
			case "unreconciled":
				score.UsageUnreconciled++
			case "observed":
				score.InputTokens += attempt.Input
				score.OutputTokens += attempt.Output
				score.TotalTokens += attempt.Total
			default:
				return CaseScore{}, nil, errors.New("unknown answer usage state")
			}
		}
		return score, edge, nil
	}, nil
}

func NewReport(manifest Manifest, corpusCount, questionCount int) Report {
	phase := manifest.Phase
	if phase == "" {
		phase = "answers"
	}
	report := Report{Identity: Reproducibility{Phase: phase, Pass: manifest.Pass, PR: manifest.PR, Version: 1, RunID: manifest.RunID, WorkflowRunID: manifest.WorkflowRunID, SourceRevision: manifest.SourceRevision, Image: manifest.Image, RegistryHash: manifest.RegistryHash, Dataset: manifest.Dataset, Condition: manifest.Condition, Model: manifest.Model, EmbeddingModel: manifest.EmbeddingModel, EmbeddingDimensions: manifest.EmbeddingDimensions, ContextWindowTokens: manifest.ContextWindowTokens, AnswerWorkers: manifest.effectiveAnswerWorkers(), SeedImage: manifest.SeedImage, ScoringPolicy: answerScoringPolicy}, ExpectedAnswers: questionCount * 2, CorpusRows: corpusCount, Scores: []CaseScore{}, NativeMeasurements: []NativeObservation{}, Limitations: []string{"Complete published curated packs; original upstream datasets are larger.", "Pinned dataset README supplies no clear common license; upstream attribution and licensing remain dataset-specific.", "Reported token totals include only available measurements; unavailable and partial measurements remain explicit.", "Actual gateway billing is unavailable; no monetary cost is inferred.", "Current-run provider usage excludes historical seed preparation.", "Retrieval uses original canonical source IDs at the first 1/5/10 Evidence slots; partitions and equivalent IDs add no extra source credit."}}
	if manifest.RecallTrial != "" {
		report.Identity.Version = 2
		if manifest.RecallTrial == "rerank" {
			report.Identity.Version = 4
			report.Identity.RerankBinding = manifest.RerankBinding
		}
		if manifest.RecallTrial == "hop" {
			report.Identity.Version = 3
		}
		report.Identity.Strategy, _ = recallcontract.TrialStrategy(manifest.RecallTrial, manifest.ReaderPolicy)
		report.Identity.TrialIdentity = manifest.TrialIdentity
		report.ExpectedAnswers = questionCount
	}
	if phase == "retrieval" {
		report.Identity.ScoringPolicy = "initial-recall-canonical-sources-v1"
		report.ExpectedSearches, report.ExpectedAnswers = questionCount, 0
	} else {
		report.Identity.HistoryPolicy, report.Identity.TextFollowupPolicy = historyPolicy, followupPolicy
		report.Identity.PromptHash = bytesHash([]byte(answerInstruction(manifest)))
	}
	return report
}

// Enforce the same privacy boundary even when a caller writes a report
// without first calling FinalizeReport.
func (r Report) MarshalJSON() ([]byte, error) {
	type public Report
	r.CaptureFailure = publicCaptureFailure(r.Identity.RecallTrial, r.CaptureFailure)
	return json.Marshal(public(r))
}

func FinalizeReport(report *Report) error {
	report.CaptureFailure = publicCaptureFailure(report.Identity.RecallTrial, report.CaptureFailure)
	report.Complete = false
	if report.Identity.Phase == "retrieval" {
		return finalizeSearches(report)
	}
	policies := []string{"single", "multi_turn"}
	split := report.Identity.RecallTrial != ""
	if split {
		identity := report.Identity
		strategy, valid := recallcontract.TrialStrategy(identity.RecallTrial, identity.ReaderPolicy)
		if identity.RecallTrial == "rerank" && (identity.Version != 4 || !identity.RerankBinding.ValidFor(identity.WorkflowRunID, identity.SourceRevision)) || identity.RecallTrial != "rerank" && identity.RerankBinding != (rerankwire.JobBinding{}) || !valid || identity.RecallTrial == "split" && identity.Version != 2 || identity.RecallTrial == "hop" && identity.Version != 3 || identity.Strategy != strategy || identity.Phase != "answers" || identity.Pass != "" || identity.ReaderPolicy != "single" && identity.ReaderPolicy != "multi_turn" {
			return errors.New("invalid split score identity")
		}
		policies = []string{identity.ReaderPolicy}
		report.SuccessfulTimings = nil
	} else if report.Identity.RerankBinding != (rerankwire.JobBinding{}) || report.Identity.TrialIdentity != (TrialIdentity{}) || report.Identity.MappingHash != "" || report.Identity.Strategy != "" || report.SuccessfulTimings != nil {
		return errors.New("trial fields in shared score report")
	}
	questions := report.ExpectedAnswers / len(policies)
	if report.Identity.Condition != scoringCondition {
		return errors.New("invalid scoring condition")
	}
	if questions <= 0 || report.ExpectedAnswers%len(policies) != 0 {
		return errors.New("invalid expected denominator")
	}
	report.Matrix = nil
	report.CompletedAnswers = 0
	seen := map[string]bool{}
	measured := true
	for _, score := range report.Scores {
		if report.Identity.RecallTrial != "rerank" && (score.Rerank != nil || score.RerankPartial != nil || score.RerankUnavailable != "" || score.Timing != nil && score.Timing.Version != 1) {
			return errors.New("rerank evidence in an older score")
		}
		if split {
			if score.Policy != report.Identity.ReaderPolicy || score.QuestionID == "" {
				return errors.New("split score belongs to a different cell")
			}
			if err := validateTrialScore(score, nil); err != nil {
				return err
			}
			if report.Identity.RecallTrial == "rerank" {
				if e := validateRerankScore(score, report.Identity.Strategy); e != nil {
					return e
				}
				measured = measured && score.Rerank != nil
			} else if report.Identity.RecallTrial == "hop" {
				if err := validateHopScore(score, report.Identity.Strategy); err != nil {
					return err
				}
			} else if score.Hop != nil || score.TrialOutcome != nil {
				return errors.New("hop measurements in split report")
			}
			measured = measured && score.Membership != nil && score.Timing != nil
		} else if score.Hop != nil || score.TrialOutcome != nil || score.WeightReplay != nil || score.Membership != nil || score.Timing != nil || score.FirstReaderDigest != "" || score.FirstReaderVersion != "" {
			return errors.New("trial measurement in shared score")
		}
		if score.Condition != scoringCondition || (score.Policy != "single" && score.Policy != "multi_turn") {
			return errors.New("invalid scored condition or policy")
		}
		key := score.Condition + ":" + score.Policy + ":" + score.QuestionID
		if seen[key] {
			return errors.New("duplicate scored observation")
		}
		seen[key] = true
	}
	sort.Slice(report.Scores, func(i, j int) bool {
		a, b := report.Scores[i], report.Scores[j]
		return a.Condition+":"+a.Policy+":"+a.QuestionID < b.Condition+":"+b.Policy+":"+b.QuestionID
	})
	for _, policy := range policies {
		axis := AxisSummary{Condition: scoringCondition, Policy: policy, Expected: questions}
		for _, score := range report.Scores {
			if score.Policy != policy {
				continue
			}
			axis.Observed++
			if score.Degraded {
				axis.Degraded++
			}
			axis.MeanAnswerWords += float64(score.AnswerWords)
			if score.Completed {
				axis.Completed++
				report.CompletedAnswers++
			} else {
				axis.Failed++
			}
			axis.Mean.InitialMS += score.InitialMS
			axis.Mean.FullMS += score.FullMS
			axis.Mean.Recall1 += score.Recall1
			axis.Mean.Recall5 += score.Recall5
			axis.Mean.Recall10 += score.Recall10
			if score.AllSupport {
				axis.AllSupportRecovery++
			}
			axis.Mean.InitialTextCoverage += score.InitialTextCoverage
			axis.Mean.FinalTextCoverage += score.FinalTextCoverage
			axis.Mean.EM += score.EM
			axis.Mean.F1 += score.F1
			axis.Mean.CitedGoldCoverage += score.CitedGoldCoverage
			axis.HostElapsedMS += score.ElapsedMS
			axis.Citations += score.Citations
			axis.ValidCitations += score.ValidCitations
			if score.Citations == 0 {
				axis.NoCitations++
			}
			axis.MemoryCalls += score.MemoryCalls
			axis.ProviderCalls += score.ProviderCalls
			axis.UsageUnavailable += score.UsageUnavailable
			axis.UsageUnreconciled += score.UsageUnreconciled
			axis.InputTokens += score.InputTokens
			axis.OutputTokens += score.OutputTokens
			axis.TotalTokens += score.TotalTokens
		}
		axis.Missing = questions - axis.Observed
		if axis.Missing < 0 {
			return errors.New("scored count exceeds public denominator")
		}
		denominator := float64(questions)
		axis.Mean.Recall1 /= denominator
		axis.Mean.Recall5 /= denominator
		axis.Mean.Recall10 /= denominator
		axis.AllSupportRecovery /= denominator
		axis.Mean.InitialTextCoverage /= denominator
		axis.Mean.FinalTextCoverage /= denominator
		axis.Mean.EM /= denominator
		axis.Mean.F1 /= denominator
		axis.Mean.CitedGoldCoverage /= denominator
		if axis.Observed > 0 {
			axis.MeanAnswerWords /= float64(axis.Observed)
			axis.Mean.InitialMS /= float64(axis.Observed)
			axis.Mean.FullMS /= float64(axis.Observed)
			axis.Mean.ElapsedMS = axis.HostElapsedMS / float64(axis.Observed)
		}
		if axis.HostElapsedMS > 0 {
			throughput := float64(axis.Completed) * 1000 / axis.HostElapsedMS
			axis.ThroughputPerSecond = &throughput
		}
		report.Matrix = append(report.Matrix, axis)
	}
	report.Complete = report.Failure == "" && report.CaptureComplete && report.ModelVerified &&
		report.CompletedAnswers == report.ExpectedAnswers && report.ImportedRows == report.CorpusRows
	if split {
		if !measured || !digestPattern.MatchString(report.Identity.MappingHash) || !digestPattern.MatchString(report.Identity.CanonicalHash) {
			report.Complete = false
		} else if len(report.Scores) > 0 {
			report.SuccessfulTimings = successfulTimings(report.Scores)
		}
		if (report.Identity.RecallTrial == "rerank" || report.Identity.RecallTrial == "hop") && report.SuccessfulTimings == nil {
			for _, s := range report.Scores {
				if s.Timing != nil {
					report.SuccessfulTimings = successfulTimings(report.Scores)
					break
				}
			}
		}
	}
	if (report.Identity.RecallTrial == "rerank" || report.Identity.RecallTrial == "hop") && report.CaptureFailure != nil {
		report.Complete = false
	}
	if report.Identity.PR != "" || report.Identity.RecallTrial == "hop" {
		for _, score := range report.Scores {
			if score.hasDegradedInitialHopSearch() ||
				score.Degraded && !(report.Identity.RecallTrial == "rerank" && score.Rerank != nil && score.Rerank.OptionalFallbackOnly) && (report.Identity.Strategy != "generation_hop" || !score.hasAttestedOptionalHopDegradation()) {
				report.Complete = false
				break
			}
		}
	}
	return nil
}

// CompareReaderInputs checks both policy rows against the independent dataset roster.
func CompareReaderInputs(questions []Question, left, right Report, promptControl bool, capture *Capture) ([]string, error) {
	var issues []string
	type key struct{ Question, Policy, Condition string }
	expected := map[key]bool{}
	for _, q := range questions {
		for _, policy := range []string{"single", "multi_turn"} {
			k := key{q.ID, policy, scoringCondition}
			if expected[k] || q.ID == "" {
				issues = append(issues, fmt.Sprint("invalid roster ", k))
			}
			expected[k] = true
		}
	}
	if len(expected) == 0 {
		issues = append(issues, "empty roster")
	}
	if left.Identity.Dataset == "" || left.Identity.Dataset != right.Identity.Dataset {
		issues = append(issues, "dataset mismatch")
	}
	prompt := bytesHash([]byte(answerInstruction(Manifest{})))
	previous := bytesHash([]byte(hostInstruction))
	a, b := left.Identity.PromptHash, right.Identity.PromptHash
	if promptControl {
		if !(a == prompt && b == previous || a == previous && b == prompt) {
			issues = append(issues, "undeclared prompt difference")
		}
	} else if a != b || a != prompt && a != previous {
		issues = append(issues, "prompt mismatch or unavailable")
	}
	valid := func(digest string) bool {
		decoded, err := hex.DecodeString(digest)
		return err == nil && len(decoded) == 32
	}
	index := func(side string, report Report) map[key]CaseScore {
		rows := map[key]CaseScore{}
		for _, score := range report.Scores {
			k := key{score.QuestionID, score.Policy, score.Condition}
			if !expected[k] {
				issues = append(issues, fmt.Sprint(side, " extra ", k))
			}
			if _, ok := rows[k]; ok {
				issues = append(issues, fmt.Sprint(side, " duplicate ", k))
			}
			if score.ReaderVersion != readerVersion || !valid(score.ReaderDigest) || !valid(score.InitialDigest) {
				issues = append(issues, fmt.Sprint(side, " unverifiable ", k))
			}
			rows[k] = score
		}
		for k := range expected {
			if _, ok := rows[k]; !ok {
				issues = append(issues, fmt.Sprint(side, " missing ", k))
			}
		}
		return rows
	}
	l, r := index("left", left), index("right", right)
	for k := range expected {
		x, ok := l[k]
		y, exists := r[k]
		if !ok || !exists {
			continue
		}
		if x.InitialDigest != y.InitialDigest {
			issues = append(issues, fmt.Sprint("retrieval mismatch ", k))
		}
		if x.ReaderDigest != y.ReaderDigest || x.ReaderVersion != y.ReaderVersion {
			issues = append(issues, fmt.Sprint("reader mismatch ", k))
		}
	}
	sort.Strings(issues)
	return issues, capture.Emit("reader_input_comparison", map[string]any{"left": left.Identity.RunID, "right": right.Identity.RunID, "matched": len(issues) == 0, "issues": issues})
}
