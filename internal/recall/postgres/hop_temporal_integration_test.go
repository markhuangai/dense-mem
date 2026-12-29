//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	recall "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// Decide models outbound admission, not provider inference. It admits nothing
// until the actual application's gate authorizes the typed request.
type temporalHopAdmissionProbe struct {
	historicalOnly      string
	calls, dispatched   int
	forwardedHistorical bool
}

func (p *temporalHopAdmissionProbe) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	p.calls++
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return modelprovider.DecisionResult{}, err
	}
	p.dispatched++
	payload, err := json.Marshal(req.Groups)
	if err != nil {
		return modelprovider.DecisionResult{}, err
	}
	if bytes.Contains(payload, []byte(p.historicalOnly)) {
		p.forwardedHistorical = true
		return modelprovider.DecisionResult{}, errors.New("fixture observed an ineligible projection")
	}
	if req.Workload != "recall_evidence_assessment" || len(req.Groups) != 1 || len(req.Groups[0].Questions) != 1 {
		return modelprovider.DecisionResult{}, errors.New("fixture observed an unexpected admitted workload")
	}
	q := req.Groups[0].Questions[0]
	probabilities := map[string]float64{}
	for _, o := range q.Choices {
		probabilities[o.Value] = 0
	}
	if _, ok := probabilities["sufficient"]; !ok {
		return modelprovider.DecisionResult{}, errors.New("assessment stop was not an admitted choice")
	}
	probabilities["sufficient"] = 1
	confidence := 1.0
	return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{q.Name: {Type: modelprovider.DecisionChoice, Choice: "sufficient", Probabilities: probabilities, Confidence: &confidence}}}, nil
}

func TestRecallHopRequiresPresentTemporalProjection(t *testing.T) {
	for _, mode := range []string{"valid_at_only", "valid_and_known_at"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallOntologyFixture(t)
			metadata := map[string]any{"cohort": "temporal"}
			old := f.evidence(t, 0, "Citrine project uses Tern Harbor.", metadata)
			current := f.evidence(t, 0, "Citrine project uses Aurora Ridge.", metadata)
			other := f.evidence(t, 0, "Citrine project uses Cedar Glen.", map[string]any{"cohort": "other"})
			at := serverBoundary(t, f.admin)
			// Retire only the projection, not access or the underlying Evidence.
			// This isolates search eligibility from any retraction SQL predicate.
			err := f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
				res := tx.Exec(`UPDATE search_documents
					SET search_state='not_required', document_version=document_version+1,
					    embedding=NULL,embedding_updated_at=NULL,embedding_error='',updated_at=clock_timestamp()
					WHERE team_id=?::uuid AND space_id=?::uuid AND source_kind='evidence' AND source_id=?::uuid
				`, f.team, f.space, old.ID)
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected != 1 {
					return errors.New("fixture did not retire exactly one projection")
				}
				return nil
			})
			require.True(t, err == nil, "could not retire fixture projection")
			ctx, cancel := context.WithTimeout(verifiedHopPostgresReader(t, f), 30*time.Second)
			defer cancel()
			a, ok := requestctx.ActorFromContext(ctx)
			require.True(t, ok && len(a.AllowedSpaces) == 1, "fixture reader scope unavailable")
			require.True(t, requestctx.RecheckRecallRead(ctx, a.AllowedSpaces[0]) == nil, "fixture grant was not retained")
			zero := 0
			historical := recall.RecallRequest{Query: "citrine project", Limit: 10, TopicLimit: &zero, ValidAt: &at, MetadataFilter: map[string]string{"cohort": "temporal"}}
			if mode == "valid_and_known_at" {
				historical.KnownAt = &at
			}
			contains := func(result *recall.RecallResult, id string) bool {
				return result != nil && slices.ContainsFunc(result.Results, func(e recall.RecallResultItem) bool { return e.EvidenceID == id })
			}
			deps := recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true}
			off := recall.NewRecallService(deps)
			previous, e := off.Recall(ctx, historical)
			require.True(t, e == nil && contains(previous, old.ID) && contains(previous, current.ID) && !contains(previous, other.ID), "historical positive control must admit only originally qualified projections")
			now := historical
			now.ValidAt, now.KnownAt = nil, nil
			present, e := off.Recall(ctx, now)
			require.True(t, e == nil && !contains(present, old.ID) && contains(present, current.ID) && !contains(present, other.ID), "current positive control must exclude the retired projection")
			for _, rerank := range []bool{false, true} {
				probe := &temporalHopAdmissionProbe{historicalOnly: old.ID}
				deps.Hop = recall.HopConfig{ReadEnabled: enabledHopFixture}
				deps.Decisions = probe
				deps.DecisionSettings = hopPGSettings{rerank: rerank}
				got, e := recall.NewRecallService(deps).Recall(ctx, historical)
				require.True(t, e == nil && got != nil, "opted-in temporal Recall failed with a retained read grant")
				require.Equal(t, 1, probe.calls, "the selected application admission path must be exercised")
				require.False(t, probe.forwardedHistorical, "historically qualified but presently ineligible data reached outbound admission")
				if rerank {
					require.Zero(t, probe.dispatched, "the stale rerank slate must not dispatch")
					require.True(t, got.Degradation != nil && got.Degradation.Code == "decision_reranking_stale", "the original slate did not reselect after stale admission")
				} else {
					require.Equal(t, 1, probe.dispatched, "a live survivor should still allow assessment")
					require.Zero(t, len(got.Degradations), "a qualified survivor should require no degradation")
				}
				require.True(t, contains(got, current.ID) && !contains(got, old.ID) && !contains(got, other.ID), "final result did not apply present eligibility and the original metadata filter together")
				refs := recall.SelectionRefs(got)
				require.True(t, len(refs) == 1 && refs[0].ID == current.ID, "diagnostic selection must refer only to the presently eligible survivor")
			}
			require.True(t, requestctx.RecheckRecallRead(ctx, a.AllowedSpaces[0]) == nil, "final proof must not depend on revoking the reader")
		})
	}
}
