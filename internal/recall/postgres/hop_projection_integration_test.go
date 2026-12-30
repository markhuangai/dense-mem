//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recall "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type heldHopProjectionProbe struct {
	mode, target, runner string
	entered, release     chan struct{}
	assessments, reranks int
}

func (p *heldHopProjectionProbe) wait(ctx context.Context) error {
	close(p.entered)
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *heldHopProjectionProbe) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if e := modelprovider.NotifyAdmission(ctx); e != nil {
		return modelprovider.DecisionResult{}, e
	}
	switch req.Workload {
	case "recall_evidence_assessment":
		p.assessments++
		if len(req.Groups) != 1 || len(req.Groups[0].Questions) != 1 {
			return modelprovider.DecisionResult{}, errors.New("fixture assessment shape changed")
		}
		b, e := json.Marshal(req.Groups[0].Input)
		if e != nil {
			return modelprovider.DecisionResult{}, e
		}
		var admission struct {
			Items []struct{ Clues []struct{ ID, Text string } }
		}
		if e = json.Unmarshal(b, &admission); e != nil {
			return modelprovider.DecisionResult{}, e
		}
		chosen := "sufficient"
		if p.assessments == 1 {
			for _, item := range admission.Items {
				for _, o := range item.Clues {
					if o.Text == "Arin Tan" {
						chosen = o.ID
						break
					}
				}
			}
			if chosen == "sufficient" {
				return modelprovider.DecisionResult{}, errors.New("fixture clue was not admitted")
			}
		}
		switch {
		case (p.mode == "pending_target" || p.mode == "failed_target") && p.assessments == 1,
			p.mode == "retained_projection_changed" && p.assessments == 2:
			if e = p.wait(ctx); e != nil {
				return modelprovider.DecisionResult{}, e
			}
		}
		q := req.Groups[0].Questions[0]
		dist := map[string]float64{}
		for _, o := range q.Choices {
			dist[o.Value] = 0
		}
		if _, ok := dist[chosen]; !ok {
			return modelprovider.DecisionResult{}, errors.New("fixture chose outside the allowlist")
		}
		dist[chosen] = 1
		confidence := 1.0
		return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{q.Name: {Type: modelprovider.DecisionChoice, Choice: chosen, Probabilities: dist, Confidence: &confidence}}}, nil
	case "recall_reranking":
		p.reranks++
		shared, ok := req.Shared.(map[string]any)
		want := "citrine project"
		if p.reranks == 2 {
			want += " Arin Tan"
		}
		if !ok || shared["query"] != want {
			return modelprovider.DecisionResult{}, errors.New("reranking used the wrong lookup query")
		}
		if slices.ContainsFunc(req.Groups, func(g modelprovider.DecisionGroup) bool { return g.Reference == p.target }) {
			if p.reranks != 2 || !slices.ContainsFunc(req.Groups, func(g modelprovider.DecisionGroup) bool { return g.Reference == p.runner }) {
				return modelprovider.DecisionResult{}, errors.New("fixture target shortlist lacks the runner-up")
			}
			if e := p.wait(ctx); e != nil {
				return modelprovider.DecisionResult{}, e
			}
		}
		out := modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{}}
		for _, g := range req.Groups {
			q := g.Questions[0]
			winner := 0
			if g.Reference == p.target {
				winner = len(q.Levels) - 1
			}
			dist := map[string]float64{}
			for i := range q.Levels {
				dist[strconv.Itoa(i)] = 0
			}
			dist[strconv.Itoa(winner)] = 1
			score, confidence := float64(winner), 1.0
			out.Answers[q.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionScore, Score: &score, Probabilities: dist, Confidence: &confidence}
		}
		return out, nil
	default:
		return modelprovider.DecisionResult{}, errors.New("fixture received an unrelated workload")
	}
}

func TestRecallHopProjectionAndTargetRerank(t *testing.T) {
	for _, mode := range []string{"pending_target", "failed_target", "retained_projection_changed", "stale_target_rerank", "revoked_target_rerank"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallOntologyFixture(t)
			metadata := map[string]any{"cohort": "projection"}
			parent := f.evidence(t, 0, "citrine project citrine project Arin Tan", metadata)
			target := f.evidence(t, 0, "Arin Tan represents Blue Raven.", metadata)
			runner := f.evidence(t, 1, "Arin Tan represents Red Meadow.", metadata)
			ctx, cancel := context.WithTimeout(verifiedHopPostgresReader(t, f), 35*time.Second)
			defer cancel()
			zero := 0
			query := recall.RecallRequest{Query: "citrine project", Limit: 10, TopicLimit: &zero, MetadataFilter: map[string]string{"cohort": "projection"}}
			deps := recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true}
			contains := func(r *recall.RecallResult, id string) bool {
				return r != nil && slices.ContainsFunc(r.Results, func(hit recall.RecallResultItem) bool { return hit.EvidenceID == id })
			}
			original, err := recall.NewRecallService(deps).Recall(ctx, query)
			require.True(t, err == nil && original != nil && original.SearchStates.Evidence == "current" && len(original.Results) == 1 && contains(original, parent.ID), "ordinary current positive control failed")
			probeQuery := query
			probeQuery.Query += " Arin Tan"
			candidates, err := recall.NewRecallService(deps).Recall(ctx, probeQuery)
			require.True(t, err == nil && contains(candidates, target.ID) && contains(candidates, runner.ID), "targets were not ordinarily discoverable before the fixture change")
			rerank := strings.HasSuffix(mode, "rerank")
			probe := &heldHopProjectionProbe{mode: mode, target: target.ID, runner: runner.ID, entered: make(chan struct{}), release: make(chan struct{})}
			var console bytes.Buffer
			protector := observability.NewCredentialProtector()
			deps.Hop = recall.HopConfig{ReadEnabled: enabledHopFixture, Timeout: 25 * time.Second}
			deps.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console)
			deps.DiagnosticProtector = protector
			deps.Decisions = probe
			deps.DecisionSettings = hopPGSettings{rerank: rerank}
			type answer struct {
				r   *recall.RecallResult
				err error
			}
			done := make(chan answer, 1)
			go func() { r, e := recall.NewRecallService(deps).Recall(ctx, query); done <- answer{r, e} }()
			select {
			case <-probe.entered:
			case <-done:
				t.Fatal("required provider wait did not occur")
			case <-ctx.Done():
				t.Fatal("fixture wait expired")
			}
			sqlDB, e := f.app.DB()
			require.True(t, e == nil, "fixture PostgreSQL pool unavailable")
			require.Zero(t, sqlDB.Stats().InUse, "provider work must not hold a database connection")
			projection := "pending"
			switch mode {
			case "stale_target_rerank":
				_, e = f.knowledge.RetractEvidence(f.actor(0, "member"), RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{target.ID}, Reason: "fixture candidate withdrawn during targeted rerank", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(target.ID)})
			case "revoked_target_rerank":
				a, ok := requestctx.ActorFromContext(ctx)
				require.True(t, ok && a.CredentialID != nil, "fixture reader identity unavailable")
				var updated int64
				updated, e = access.NewCredentialRepository(f.admin, f.rls, nil).RevokeForTeam(ctx, a.TeamID, *a.CredentialID)
				require.True(t, e == nil && updated == 1, "fixture grant could not be revoked")
			default:
				if mode == "failed_target" {
					projection = "failed"
				}
				e = f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
					change := tx.Exec(`UPDATE search_documents
						SET search_state=?,document_version=document_version+1,embedding=NULL,embedding_updated_at=NULL,
						    embedding_error=CASE WHEN ?='failed' THEN 'controlled failure' ELSE '' END,updated_at=clock_timestamp()
						WHERE team_id=?::uuid AND space_id=?::uuid AND source_kind='evidence' AND source_id=?::uuid AND search_state='current'
					`, projection, projection, f.team, f.space, target.ID)
					if change.Error != nil {
						return change.Error
					}
					if change.RowsAffected != 1 {
						return errors.New("fixture did not change one current projection")
					}
					return nil
				})
			}
			require.True(t, e == nil, "fixture mutation failed")
			close(probe.release)
			var result answer
			select {
			case result = <-done:
			case <-ctx.Done():
				t.Fatal("fixture did not finish")
			}
			if mode == "revoked_target_rerank" {
				require.True(t, errors.Is(result.err, requestctx.ErrRecallReadDenied) && result.r == nil, "targeted reranking must fail closed when the live grant is lost")
				assertHopProjectionConsole(t, console.Bytes(), "scope_denied", 1, 0, "")
				return
			}
			require.True(t, result.err == nil && result.r != nil && contains(result.r, parent.ID), "required final snapshot did not retain original admitted evidence")
			require.Zero(t, len(result.r.DecisionStages), "optional rerank stages cannot become final diagnostic selection")
			if mode == "stale_target_rerank" {
				require.True(t, len(result.r.Results) == 1 && !contains(result.r, target.ID) && !contains(result.r, runner.ID), "a stale targeted slate must not supply biased scores or trim the final ranking")
				require.Equal(t, 1, probe.assessments)
				require.Equal(t, 2, probe.reranks)
				assertHopProjectionConsole(t, console.Bytes(), "stale_target", 1, 0, "")
				return
			}
			require.True(t, result.r.SearchStates.Evidence == projection, "final search state erased the observed degradation")
			require.True(t, len(result.r.Degradations) == 1 && result.r.Degradations[0].Code == "recall_hop_search_degraded", "target-only degradation must use the optional hop code")
			disposition, witness := "search_degraded", ""
			rounds := 1
			if mode == "retained_projection_changed" {
				rounds = 2
				disposition = "completed"
				witness = "assessment_recheck"
			}
			require.Equal(t, rounds, probe.assessments, "an observed degraded projection must not authorize another assessment")
			require.Zero(t, probe.reranks)
			assertHopProjectionConsole(t, console.Bytes(), disposition, 1, 1, witness)
		})
	}
}

// Inspect boring, closed fields only. No protected body, response, or user
// content may be rendered by a failing PostgreSQL assertion.
func assertHopProjectionConsole(t *testing.T, data []byte, disposition string, attempted, completed int, witness string) {
	t.Helper()
	var terminal, finishes int
	chunks := map[string][]string{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var event struct {
			Msg         string                            `json:"msg"`
			Attempted   int                               `json:"attempted_lookups"`
			Completed   int                               `json:"lookups"`
			Disposition string                            `json:"disposition"`
			Capture     string                            `json:"diagnostic_capture_id"`
			Chunk       observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.True(t, json.Unmarshal(line, &event) == nil, "protected event was not JSON")
		switch event.Msg {
		case "recall_hop_lookup_terminal":
			terminal++
			require.True(t, event.Disposition == disposition, "terminal disposition did not match the actual authorized outcome")
		case "recall_hop_finished":
			finishes++
			require.True(t, event.Attempted == attempted && event.Completed == completed, "attempted and adopted counts were conflated")
		case "recall_hop_ranking":
			if witness == "" {
				continue
			}
			require.True(t, event.Capture != "" && event.Chunk.State == "captured" && event.Chunk.Count > 0 && event.Chunk.Index >= 0 && event.Chunk.Index < event.Chunk.Count, "bounded rank proof is absent")
			if chunks[event.Capture] == nil {
				chunks[event.Capture] = make([]string, event.Chunk.Count)
			}
			chunks[event.Capture][event.Chunk.Index] = event.Chunk.Body
		}
	}
	require.Equal(t, 1, terminal)
	if disposition == "scope_denied" {
		require.Zero(t, finishes)
		return
	}
	require.Equal(t, 1, finishes)
	if witness == "" {
		return
	}
	found := false
	for _, parts := range chunks {
		var record struct {
			Phase          string `json:"phase"`
			SearchState    string `json:"search_state"`
			ProjectionStop *struct {
				Phase       string `json:"phase"`
				SearchState string `json:"search_state"`
			} `json:"projection_stop"`
		}
		require.True(t, json.Unmarshal([]byte(strings.Join(parts, "")), &record) == nil, "rank proof was incomplete")
		if record.Phase == "initial" {
			require.True(t, record.SearchState == "current", "initial health was overwritten by a later observation")
		}
		if record.Phase != "final" {
			continue
		}
		found = true
		require.True(t, record.ProjectionStop != nil && record.ProjectionStop.Phase == witness && record.ProjectionStop.SearchState == "pending", "final receipt lost its independent pre-dispatch state witness")
	}
	require.True(t, found, "final protected rank proof missing")
}
