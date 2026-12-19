package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

const maxReplayPacket = 16 << 20

type replayInitial struct {
	Correlation         string `json:"correlation_id"`
	Question            string `json:"question_id"`
	Condition           string
	NeutralReaderDigest string `json:"-"`
	ReaderDigest        string `json:"-"`
	Call                struct {
		Error, Tool string
		Result      struct {
			ID           string                `json:"recall_id"`
			SearchStates rc.RecallSearchStates `json:"search_states"`
			Degradations []hopMCPDegradation   `json:"degradations"`
			Results      []struct {
				ID          string `json:"evidence_id"`
				Context     string
				Equivalents []string `json:"equivalent_evidence_ids"`
			}
		}
	}
}

type replayPacket = recall.RankingPacket
type rankingSummary struct {
	Capture         string
	Strict          int
	Generation      int64
	Index           string
	IndexGeneration int
}
type replayRequest struct {
	Team, Owner, Credential, Recall string
	Selected                        []string
	Decisions                       map[string][]string
	Summaries                       map[string]rankingSummary
	Spaces                          map[string]replayPacket
	Hop                             *hopRequest
}
type replayItem struct {
	Source, ID, Digest string
	Bytes              int
}
type replayRow struct {
	Correlation   string
	Spaces        map[string]replayPacket
	Control, Arms string
	Delivered     []replayItem
	Initial       string
	Metrics       [4]float64
	Elapsed       float64
}
type retrievalReplay struct {
	rerank               *rerankReplay
	initialCalls         map[string]bool
	trialLogs            *searchLogs
	manifest             evalharness.Manifest
	seed                 *evalharness.RetrievalSeed
	vectors              map[string]string
	questions            map[string]evalharness.Question
	facts                map[string][]evalharness.SupportFact
	expected             map[string]bool
	mu                   sync.Mutex
	initial              map[string]replayInitial
	requests             map[string]*replayRequest
	correlations         map[string]string
	captures             map[string]bool
	hopOperations        map[string]string
	failures, successful int
}

func newRetrievalReplay(m evalharness.Manifest, questions []evalharness.Question) *retrievalReplay {
	r := &retrievalReplay{manifest: m, questions: map[string]evalharness.Question{}, expected: map[string]bool{}, initial: map[string]replayInitial{}, requests: map[string]*replayRequest{}, correlations: map[string]string{}, captures: map[string]bool{}}
	if m.RecallTrial != "" {
		r.initialCalls = map[string]bool{}
	}
	if m.RecallTrial == "rerank" {
		r.rerank = newRerankReplay()
	}
	if m.RecallTrial == "rerank" || m.RecallTrial == "hop" {
		r.hopOperations = map[string]string{}
	}
	if len(questions) > 1000 {
		return r
	}
	for _, q := range questions {
		if q.ID == "" || r.expected[q.ID] {
			clear(r.expected)
			break
		}
		r.expected[q.ID] = true
		r.questions[q.ID] = q
	}
	return r
}

func (r *retrievalReplay) Initial(data json.RawMessage) error {
	var in replayInitial
	hop := r.manifest.RecallTrial == "hop" || r.rerank != nil
	if len(data) > maxReplayPacket || json.Unmarshal(data, &in) != nil || !r.expected[in.Question] || in.Condition != "off" || in.Call.Tool != "recall_memory" ||
		(!hop || in.Call.Error == "") && (in.Call.Error != "" || in.Call.Result.ID == "" || in.Call.Result.Results == nil || len(in.Call.Result.Results) > 10) {
		return errors.New("invalid_initial_recall")
	}
	if hop {
		var full struct{ Call evalharness.MemoryCall }
		question := r.questions[in.Question].Query
		if jsonstrict.RejectDuplicateFields(data) != nil || json.Unmarshal(data, &full) != nil ||
			full.Call.Arguments["query"] != question || full.Call.Arguments["limit"] != float64(10) ||
			full.Call.Arguments["topic_limit"] != float64(3) || len(full.Call.Arguments) != 3 {
			return errors.New("invalid_hop_initial_call")
		}
		var err error
		in.NeutralReaderDigest, in.ReaderDigest, err = evalharness.TrialReaderDigests(question, r.manifest.ReaderPolicy, full.Call)
		if err != nil {
			return errors.New("invalid_hop_first_reader_input")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.initial[in.Question]; ok {
		return errors.New("duplicate_initial_question")
	}
	for _, other := range r.initial {
		if in.Call.Result.ID != "" && other.Call.Result.ID == in.Call.Result.ID {
			return errors.New("duplicate_initial_recall")
		}
	}
	if r.initialCalls != nil && (!hop || in.Call.Error == "" || in.Correlation != "") {
		if in.Correlation == "" || r.initialCalls[in.Correlation] {
			return errors.New("invalid_initial_correlation")
		}
		r.initialCalls[in.Correlation] = true
	}
	r.initial[in.Question] = in
	return nil
}

type replayLogIdentity struct {
	Correlation     string   `json:"correlation_id"`
	Team            string   `json:"team_id"`
	Owner           string   `json:"profile_id"`
	Credential      string   `json:"credential_id"`
	Space           string   `json:"space_id"`
	Capture         string   `json:"diagnostic_capture_id"`
	Recall          string   `json:"recall_id"`
	Selected        []string `json:"evidence_ids"`
	Strict          *int
	Generation      int64
	Index           string `json:"index_id"`
	IndexGeneration int    `json:"index_generation"`
	Operation       string `json:"hop_operation"`
	Round           *int   `json:"hop_round"`
	Lookup          *int   `json:"hop_lookup"`
}

func (r *retrievalReplay) observe(event string, line, body []byte) error {
	if r.rerank != nil {
		return r.observeRerank(event, line, body)
	}
	var h replayLogIdentity
	if json.Unmarshal(line, &h) != nil || h.Correlation == "" || h.Team == "" || h.Owner == "" || h.Credential == "" {
		return errors.New("missing_request_scope")
	}
	// Follow-up Recall calls have independent timings but are not the returned ten.
	if r.initialCalls != nil && !r.initialCalls[h.Correlation] {
		return nil
	}
	req := r.requests[h.Correlation]
	if req == nil {
		if len(r.requests) >= len(r.expected) {
			return errors.New("extra_request")
		}
		req = &replayRequest{Team: h.Team, Owner: h.Owner, Credential: h.Credential, Decisions: map[string][]string{}, Summaries: map[string]rankingSummary{}, Spaces: map[string]replayPacket{}}
		r.requests[h.Correlation] = req
	}
	if req.Team != h.Team || req.Owner != h.Owner || req.Credential != h.Credential {
		return errors.New("mixed_request_scope")
	}
	if r.manifest.RecallTrial == "hop" {
		if jsonstrict.RejectDuplicateFields(line) != nil {
			return errors.New("duplicate_hop_log_field")
		}
		if event == "recall_hop_assessment" || event == "recall_hop_assessment_attempt" {
			return r.observeHopAttempt(req, event, line, body)
		}
		if event == "recall_hop_finished" || event != "recall_selected" && r.manifest.Strategy == "generation_hop" {
			return r.observeHop(req, h, event, line, body)
		}
		if event != "recall_selected" && (strings.HasPrefix(event, "recall_hop_") || h.Operation != "") {
			return errors.New("unexpected_hop_on_ordinary_cell")
		}
	}
	switch event {
	case "recall_decision_order":
		if h.Space == "" || h.Selected == nil || req.Decisions[h.Space] != nil || len(req.Decisions) >= 2 {
			return errors.New("invalid_decision_order")
		}
		req.Decisions[h.Space] = h.Selected
	case "recall_selected":
		if h.Recall == "" || req.Recall != "" || r.correlations[h.Recall] != "" || h.Selected == nil {
			return errors.New("ambiguous_selection")
		}
		req.Recall = h.Recall
		req.Selected = h.Selected
		r.correlations[h.Recall] = h.Correlation
	case "recall_ranking":
		if h.Strict == nil || *h.Strict < 0 || len(req.Summaries) >= 2 || h.Space == "" || h.Capture == "" || req.Summaries[h.Space].Capture != "" {
			return errors.New("invalid_request_summary")
		}
		req.Summaries[h.Space] = rankingSummary{h.Capture, *h.Strict, h.Generation, h.Index, h.IndexGeneration}
	case "recall_ranked_candidates":
		if _, ok := req.Spaces[h.Space]; ok || len(req.Spaces) >= 2 || h.Space == "" || h.Capture == "" || r.captures[h.Capture] {
			return errors.New("ambiguous_space")
		}
		var packet replayPacket
		var fields map[string]json.RawMessage
		if len(body) > maxReplayPacket || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &packet) != nil || json.Unmarshal(body, &fields) != nil {
			return errors.New("invalid_candidate_packet")
		}
		for _, key := range []string{"text", "vector", "order", "selected"} {
			if fields[key] == nil {
				return errors.New("missing_candidate_field")
			}
		}
		if packet.Capture != h.Capture || packet.Space != h.Space || packet.Strict < 0 || packet.Strict > len(packet.Text) || packet.Generation < 1 || packet.Expected[h.Space] != packet.Generation || packet.IndexID == "" || packet.IndexGeneration < 1 {
			return errors.New("invalid_branch_identity")
		}
		for _, hits := range [][]search.SearchHit{packet.Text, packet.Vector, packet.Organization, packet.Expansion} {
			for _, hit := range hits {
				if hit.SourceID == "" {
					return errors.New("invalid_hit_identity")
				}
			}
		}
		if r.initialCalls != nil && packet.DecisionOrder != nil {
			// An applied decision belongs to its own scope-bound event.
			return errors.New("unverified_embedded_decision_order")
		}
		req.Spaces[h.Space] = packet
		r.captures[h.Capture] = true
	}
	return nil
}

func (r *retrievalReplay) base() (string, string) {
	m := r.manifest
	id := strings.TrimSuffix(m.RunID, m.Pass) + "b-live-1"
	return filepath.Join(filepath.Dir(filepath.Dir(m.OutputDir)), "dense-mem-eval-"+id), id
}

func (r *retrievalReplay) checkVectors(actual map[string][]float32) error {
	dir, id := r.base()
	body, err := os.ReadFile(filepath.Join(dir, "vectors.json"))
	var freeze struct {
		Run                           string `json:"run_id"`
		Model, Seed, Source, Registry string
		Dimensions                    int
		Vectors                       map[string][]float32
	}
	m := r.manifest
	if err != nil || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &freeze) != nil || freeze.Run != id || freeze.Model != m.EmbeddingModel || freeze.Seed != m.SeedImage || freeze.Source != m.SourceRevision || freeze.Registry != m.RegistryHash || freeze.Dimensions != m.EmbeddingDimensions {
		return errors.New("invalid_freeze_identity")
	}
	if !maps.EqualFunc(actual, freeze.Vectors, slices.Equal[[]float32]) {
		return errors.New("frozen_vector_mismatch")
	}
	return nil
}

func (r *retrievalReplay) row(scope evalharness.Scope, canonical map[string]evalharness.CanonicalEvidence, score evalharness.CaseScore) (replayRow, error) {
	in := r.initial[score.QuestionID]
	corr := r.correlations[in.Call.Result.ID]
	if r.initialCalls != nil && (corr == "" || corr != in.Correlation) {
		return replayRow{}, errors.New("mismatched_initial_correlation")
	}
	req := r.requests[corr]
	if req == nil || req.Team != scope.TeamID || req.Owner != scope.OwnerID || req.Credential != scope.CredentialID || len(req.Summaries) != len(req.Spaces) || len(req.Spaces) == 0 {
		return replayRow{}, errors.New("missing_or_stale_join")
	}
	if _, ok := req.Spaces[scope.SpaceID]; !ok {
		return replayRow{}, errors.New("missing_shared_space")
	}
	for space, ids := range req.Decisions {
		p, ok := req.Spaces[space]
		if !ok || !p.Decision {
			return replayRow{}, errors.New("unbound_decision")
		}
		for _, id := range ids {
			if !slices.Contains(p.Selected, id) {
				return replayRow{}, errors.New("unknown_decision_id")
			}
		}
		p.DecisionOrder = ids
		req.Spaces[space] = p
	}
	shared := req.Spaces[scope.SpaceID]
	if shared.Generation != scope.Generation || len(shared.Expected) != len(req.Spaces) {
		return replayRow{}, errors.New("incomplete_space_inventory")
	}
	for space, p := range req.Spaces {
		if req.Summaries[space] != (rankingSummary{p.Capture, p.Strict, p.Generation, p.IndexID, p.IndexGeneration}) || !maps.Equal(shared.Expected, p.Expected) || p.IndexID != shared.IndexID || p.IndexGeneration != shared.IndexGeneration || p.Query != strings.TrimSpace(r.questions[score.QuestionID].Query) {
			return replayRow{}, errors.New("mixed_ranking_pair")
		}
	}
	row := replayRow{Correlation: corr, Spaces: req.Spaces, Initial: score.InitialDigest, Metrics: [4]float64{score.Recall1, score.Recall5, score.Recall10, score.InitialTextCoverage}, Elapsed: score.InitialMS}
	ordered := [][]string{}
	var selected []string
	for _, hit := range in.Call.Result.Results {
		source := canonical[hit.ID].SourceID
		if source == "" {
			return replayRow{}, errors.New("unknown_source")
		}
		ordered = append(ordered, []string{source, hit.ID, strings.TrimSpace(hit.Context)})
		row.Delivered = append(row.Delivered, replayItem{source, hit.ID, hashBytes([]byte(hit.Context)), len(hit.Context)})
		for _, id := range append([]string{hit.ID}, hit.Equivalents...) {
			if canonical[id].SourceID == "" {
				return replayRow{}, errors.New("unknown_equivalent")
			}
			if !slices.Contains(selected, id) {
				selected = append(selected, id)
			}
		}
	}
	data, err := json.Marshal(ordered)
	if err != nil || hashBytes(data) != row.Initial || !slices.Equal(selected, req.Selected) {
		return replayRow{}, errors.New("initial_digest_or_selection_mismatch")
	}
	return row, nil
}

type replayReference struct {
	Identity string
	Rows     map[string]replayRow
	Digest   string
	Second   map[string]string
}

func publishReplay(ctx context.Context, path string, ref replayReference) (err error) {
	replace := ref.Second != nil
	f, err := os.CreateTemp(filepath.Dir(path), ".replay-*")
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	if err = errors.Join(json.NewEncoder(f).Encode(ref), f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if replace {
		err = os.Rename(f.Name(), path)
		renamed = err == nil
		return err
	}
	return os.Link(f.Name(), path)
}
func replayHash(value any) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return hashBytes(b), nil
}

func (r *retrievalReplay) Finish(ctx context.Context, scope evalharness.Scope, canonical map[string]evalharness.CanonicalEvidence, report evalharness.Report, emit func(string, any) error) error {
	m := r.manifest
	defer func() {
		// A global custody conflict remains fatal to fallback timing after
		// the private replay (and its conflict bit) has been destroyed.
		if r.rerank != nil && r.rerank.custodyFailed && r.trialLogs != nil {
			r.trialLogs.preserved = nil
		}
		r.seed = nil
		r.requests = nil
		r.initial = nil
		r.vectors = nil
		r.questions = nil
		r.rerank = nil
		r.facts = nil
	}()
	if r.seed == nil || scope != r.seed.Scope || !maps.Equal(canonical, r.seed.Canonical) {
		return errors.New("unverified_replay_seed")
	}
	if m.RecallTrial != "" {
		return r.finishTrial(ctx, report, emit)
	}
	if report.RetrievalCounters == nil {
		return errors.New("unverified_replay_seed")
	}
	n := len(r.expected)
	if n == 0 || len(r.initial) != n || len(r.requests) != n || len(report.Scores) != n || r.successful != n || report.Identity.Pass != m.Pass || report.Identity.RunID != m.RunID || report.Identity.CanonicalHash == "" {
		return errors.New("incomplete_fixed_pass")
	}
	profile, _, _ := strings.Cut(m.Pass, "-fixed-")
	if profile == "overlap" {
		profile = "l"
	}
	prior := profile + "-fixed-1"
	dir, _ := r.base()
	path := filepath.Join(dir, "replay-"+prior+".json")
	identity, err := r.referenceIdentity(prior, report)
	if err != nil {
		return err
	}
	rows := map[string]replayRow{}
	for _, score := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := rows[score.QuestionID]; ok || !r.expected[score.QuestionID] || !score.Completed || score.Policy != "retrieval" || score.Condition != "off" {
			return errors.New("invalid_replay_score")
		}
		row, err := r.row(scope, canonical, score)
		if err != nil {
			return err
		}
		if err := r.diagnose(score, &row, report.RetrievalCounters, emit); err != nil {
			return err
		}
		rows[score.QuestionID] = row
	}
	if !strings.Contains(m.Pass, "-fixed-") {
		return ctx.Err()
	}
	if err := r.screen(ctx, report, rows, emit); err != nil {
		return err
	}
	for _, row := range rows {
		for space, p := range row.Spaces {
			p.Query = ""
			p.Plan = rc.TextPlan{}
			p.Hydrated = nil
			p.Groups = nil
			p.Pool = nil
			p.Fused = nil
			p.Omitted = nil
			row.Spaces[space] = p
		}
	}
	ref := replayReference{Identity: identity, Rows: rows}
	if prior != m.Pass {
		ref, err = readReference(path, identity, n)
		if err != nil {
			return err
		}
	}
	mismatches := 0
	for _, qid := range slices.Sorted(maps.Keys(rows)) {
		before, ok := ref.Rows[qid]
		if !ok {
			return errors.New("missing_reference_question")
		}
		after := rows[qid]
		for _, space := range slices.Sorted(maps.Keys(after.Spaces)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit("retrieval_replay_candidates", map[string]any{"pass": m.Pass, "question_id": qid, "correlation_id": after.Correlation, "space_id": space, "packet": after.Spaces[space]}); err != nil {
				return err
			}
		}
		diff := compareReplay(before, after)
		if m.Mode == "live" && profile == "default" && (before.Arms != after.Arms || before.Control != after.Control) {
			if err := emit("retrieval_replay_divergence", map[string]any{"question_id": qid, "stage": "arm_repeat", "expected": before.Arms, "observed": after.Arms, "action": "check frozen inputs and per-arm order"}); err != nil {
				return err
			}
			return errors.New("arm_repeat_mismatch")
		}
		changed := before.Initial != after.Initial || before.Metrics != after.Metrics
		if changed {
			mismatches++
		}
		event := map[string]any{"pass": m.Pass, "reference": prior, "question_id": qid, "correlation_id": after.Correlation, "reference_correlation": before.Correlation, "scope": scope, "first_difference": diff, "mismatches_so_far": mismatches, "parity": !changed, "upstream_only": !changed && diff.Stage != "", "elapsed_ms": after.Elapsed, "reference_ms": before.Elapsed, "strict_per_space": true, "successes": r.successful, "failed_attempts": r.failures, "model": m.EmbeddingModel, "dimensions": m.EmbeddingDimensions, "initial_sha256": after.Initial, "reference_sha256": before.Initial, "metrics": after.Metrics, "reference_metrics": before.Metrics}
		if err := emit("retrieval_replay_comparison", event); err != nil {
			return err
		}
		if changed {
			if err := emit("retrieval_replay_divergence", event); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.Mode == "live" && (m.Pass == "b-fixed-2" || m.Pass == "l-fixed-2") {
		if ref.Second != nil {
			return errors.New("duplicate_control_repeat")
		}
		ref.Second = map[string]string{}
		for id, row := range rows {
			ref.Second[id] = row.Control
		}
	}
	if prior == m.Pass || m.Mode == "live" && (m.Pass == "b-fixed-2" || m.Pass == "l-fixed-2") {
		ref.Digest, err = replayHash([]any{ref.Identity, ref.Rows, ref.Second})
		if err != nil {
			return err
		}
		if err := publishReplay(ctx, path, ref); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("reference_publication_failed")
		}
	}
	return ctx.Err()
}

type replayDifference struct {
	Stage, Field, Space, Change string
	Rank                        int
	Expected, Actual            any
}

func firstDifference[T comparable](a, b []T) (int, any, any) {
	for i := range max(len(a), len(b)) {
		if i >= len(a) {
			return i + 1, nil, b[i]
		}
		if i >= len(b) {
			return i + 1, a[i], nil
		}
		if a[i] != b[i] {
			return i + 1, a[i], b[i]
		}
	}
	return 0, nil, nil
}
func membership(a, b []string) string {
	if slices.Equal(a, b) {
		return "value"
	}
	if slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))) {
		return "permutation"
	}
	return "membership"
}
func compareReplay(a, b replayRow) replayDifference {
	spaces := slices.Sorted(maps.Keys(a.Spaces))
	if other := slices.Sorted(maps.Keys(b.Spaces)); !slices.Equal(spaces, other) {
		return replayDifference{Stage: "space", Expected: spaces, Actual: other, Change: "membership"}
	}
	for _, stage := range []string{"text", "vector"} {
		for _, space := range spaces {
			x, y := a.Spaces[space].Text, b.Spaces[space].Text
			if stage == "vector" {
				x, y = a.Spaces[space].Vector, b.Spaces[space].Vector
			}
			if rank, old, next := firstDifference(x, y); rank > 0 {
				ids := func(hits []search.SearchHit) []string {
					var out []string
					for _, hit := range hits {
						out = append(out, hit.SourceID)
					}
					return out
				}
				field := "identity"
				if rank <= min(len(x), len(y)) {
					l, r := x[rank-1], y[rank-1]
					if l.SourceID == r.SourceID && l.TextRank != r.TextRank {
						field = "TextRank"
					} else if l.SourceID == r.SourceID && l.Distance != r.Distance {
						field = "Distance"
					}
				}
				return replayDifference{stage, field, space, membership(ids(x), ids(y)), rank, old, next}
			}
		}
	}
	for _, space := range spaces {
		if x, y := a.Spaces[space].Strict, b.Spaces[space].Strict; x != y {
			return replayDifference{Stage: "text", Field: "strict_prefix", Space: space, Expected: x, Actual: y}
		}
	}
	for _, stage := range []string{"order", "selected"} {
		for _, space := range spaces {
			x, y := a.Spaces[space].Order, b.Spaces[space].Order
			if stage == "selected" {
				x, y = a.Spaces[space].Selected, b.Spaces[space].Selected
			}
			if rank, old, next := firstDifference(x, y); rank > 0 {
				return replayDifference{stage, "evidence_id", space, membership(x, y), rank, old, next}
			}
		}
	}
	if rank, old, next := firstDifference(a.Delivered, b.Delivered); rank > 0 {
		ids := func(items []replayItem) []string {
			var out []string
			for _, item := range items {
				out = append(out, item.ID)
			}
			return out
		}
		change := membership(ids(a.Delivered), ids(b.Delivered))
		field := "evidence_id"
		if change == "value" {
			field = "source"
			if a.Delivered[rank-1].Source == b.Delivered[rank-1].Source {
				field = "context_sha256"
				change = "text"
			}
		}
		return replayDifference{"delivered", field, "", change, rank, old, next}
	}
	if a.Metrics != b.Metrics {
		return replayDifference{Stage: "metrics", Field: "recall_and_coverage", Expected: a.Metrics, Actual: b.Metrics}
	}
	return replayDifference{}
}
