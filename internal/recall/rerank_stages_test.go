package recall

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func TestRerankProtectedStagesUseActualCutoffsAndShippingSelection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured bool
		level    slog.Level
	}{
		{"measured protected", true, slog.LevelDebug},
		{"info no private capture", true, slog.LevelInfo},
		{"legacy protected shape", false, slog.LevelDebug},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			f, ids := newRerankReadProbe(a.TeamID.String(), 56)
			f.evidenceBatch.StrictTextCount = 0 // let the real local refiner promote relaxed text
			f.evidenceBatch.ReadLimits = &rc.RecallChannelReads{LexicalLimit: 60}
			const query = "Azure Summit"
			const promotedBody = query + " marker-only-in-hydrated-context"
			v := f.evidence[ids[18]]
			v.Context = promotedBody
			f.evidence[ids[18]] = v
			delete(f.evidence, ids[4]) // Authorized SQL candidate, not a hydrated/selected result.
			ctx := withRecallBranch(hopFixtureContext(recallDecisionTestContext(), a, nil), sp)
			if tc.measured {
				m := &measuredRerankCall{scope: wire.CallScope{OperationID: uuid.NewString(), RecallID: "rec_" + uuid.NewString(), TeamID: a.TeamID.String(), ProfileID: a.OwnerID.String(), CredentialID: a.CredentialID.String()},
					spaces: []domain.MemorySpaceAccess{sp}, branches: map[int]map[string]*measuredRerankBranch{}}
				ctx = context.WithValue(ctx, measuredRerankKey{}, m)
			}
			var console bytes.Buffer
			protector := observability.NewCredentialProtector()
			adapter := recallDecisionFunction(func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				t.Fatal("stage measurement must not dispatch a Decision request")
				return modelprovider.DecisionResult{}, nil
			})
			r := &Retrieval{repository: f, decisions: adapter, logger: observability.NewConsoleWithProtector(tc.level, protector, &console), protector: protector}
			in := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: branchID(sp), SpaceKind: branchKind(sp), Query: query, Limit: 10, TextPlan: planText(query)}
			// This is the real search/scope/hydrate/refine/select path before scoring.
			got, err := r.recallEvidence(ctx, in, &f.active, 60, 50)
			require.NoError(t, err)
			require.Len(t, got.Results, 50)
			require.Equal(t, ids[18], got.Results[1].EvidenceID)
			require.Equal(t, 1, f.evidenceReads)
			require.Equal(t, 1, f.hydrationReads)
			require.NotContains(t, console.String(), promotedBody)

			chunks := map[int]observability.DiagnosticBodyChunk{}
			count, sha := 0, ""
			scanner := bufio.NewScanner(bytes.NewReader(console.Bytes()))
			for scanner.Scan() {
				var line struct {
					Msg   string                            `json:"msg"`
					Chunk observability.DiagnosticBodyChunk `json:"payload_chunk"`
				}
				require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))
				if line.Msg != "recall_ranked_candidates" {
					require.NotContains(t, scanner.Text(), "rerank_stages")
					continue
				}
				require.Equal(t, "captured", line.Chunk.State)
				require.LessOrEqual(t, len(line.Chunk.Body), 2048)
				require.NotContains(t, chunks, line.Chunk.Index)
				if count == 0 {
					count, sha = line.Chunk.Count, line.Chunk.SHA256
				}
				require.Equal(t, count, line.Chunk.Count)
				require.Equal(t, sha, line.Chunk.SHA256)
				chunks[line.Chunk.Index] = line.Chunk
			}
			require.NoError(t, scanner.Err())
			if tc.level == slog.LevelInfo {
				require.Empty(t, chunks)
				return
			}
			require.Positive(t, count)
			require.Len(t, chunks, count)
			var raw strings.Builder
			for i := 0; i < count; i++ {
				chunk, ok := chunks[i]
				require.True(t, ok)
				raw.WriteString(chunk.Body)
			}
			require.Equal(t, sha, hashHopText(raw.String()))
			var packet RankingPacket
			require.NoError(t, json.Unmarshal([]byte(raw.String()), &packet))
			if !tc.measured {
				require.Nil(t, packet.RerankStages)
				require.NotContains(t, raw.String(), "rerank_stages")
				return
			}

			stage := packet.RerankStages
			require.NotNil(t, stage)
			require.Equal(t, 50, stage.Cutoff)
			require.Equal(t, "disabled", stage.Grouping)
			require.Equal(t, stage.BeforeGrouping, stage.AfterGrouping)
			require.Equal(t, rerankSelectedOrder(got.Results), stage.AfterRefinement)
			require.Equal(t, packet.Selected, stage.AfterRefinement)
			require.Len(t, stage.Preselection, 55)
			require.Contains(t, stage.Preselection, ids[55])
			require.NotContains(t, stage.AfterRefinement, ids[55])
			require.NotContains(t, stage.Preselection, ids[4])
			require.NotContains(t, stage.BeforeGrouping[:10], ids[18])
			require.Contains(t, stage.AfterRefinement[:10], ids[18])
			require.Contains(t, stage.BeforeGrouping[:10], ids[10])
			require.NotContains(t, stage.AfterRefinement[:10], ids[10])

			text := map[string]string{}
			for id, need := range f.evidence {
				text[id] = need.Context
			}
			expected, err := ReconstructRerankReplayStages(packet, text)
			require.NoError(t, err)
			require.Equal(t, *stage, expected)
			require.NoError(t, VerifyRerankReplaySelection(packet, text))
			forgery := *stage
			forgery.Preselection = slices.Clone(forgery.Preselection)
			// Keep the real selected prefix intact: final results and stage volumes
			// cannot reveal this invented below-cutoff order.
			forgery.Preselection[50], forgery.Preselection[51] = forgery.Preselection[51], forgery.Preselection[50]
			packet.RerankStages = &forgery
			require.True(t, forgery.valid())
			require.ErrorIs(t, VerifyRerankReplaySelection(packet, text), errRerankStages)
			// Still a well-formed, same-volume proof, with a deliberately invented
			// pre-refinement ranking. Do not accept it from the mask sizes.
			forgery = *stage
			forgery.BeforeGrouping = slices.Clone(forgery.BeforeGrouping)
			forgery.BeforeGrouping[9], forgery.BeforeGrouping[10] = forgery.BeforeGrouping[10], forgery.BeforeGrouping[9]
			forgery.AfterGrouping = slices.Clone(forgery.BeforeGrouping)
			require.True(t, forgery.valid())
			require.ErrorIs(t, VerifyRerankReplaySelection(packet, text), errRerankStages)
			packet.RerankStages = nil
			require.ErrorIs(t, VerifyRerankReplaySelection(packet, text), errRerankStages)
		})
	}
}

func TestRerankGroupingStageProjectsActualRepresentativesButNotUnfrozenOntology(t *testing.T) {
	candidates := []recallCandidate{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	h := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{
		"a": {EvidenceID: "a"}, "b": {EvidenceID: "b"}, "c": {EvidenceID: "c"},
	}, Groups: []topic.RecallEvidenceGroup{{ID: "one-canonical-group", Members: []string{"a", "b"}}}}
	in := rc.RecallEvidenceInput{Limit: 50, OrganizationEnabled: true}
	s := rerankStagesBeforeRefinement(candidates, h, in)
	actual, _, _ := selectRecallEvidence(candidates, h, in)
	s.observeRefined(candidates, h, in, actual)
	require.Equal(t, "enabled", s.Grouping)
	require.Equal(t, []string{"a", "b", "c"}, s.BeforeGrouping)
	require.Equal(t, []string{"a", "c"}, s.AfterGrouping)
	require.Equal(t, s.AfterGrouping, s.AfterRefinement)
	require.Equal(t, s.AfterGrouping, s.Preselection)
	require.True(t, s.valid())
	p := RankingPacket{Decision: true, Limit: 10, CandidateLimit: 60, WeightReason: "no_usable_vector", RelaxedWeight: 1, OrganizationEnabled: true, Groups: h.Groups, RerankStages: &s}
	_, err := ReconstructRerankReplayStages(p, nil)
	require.EqualError(t, err, "unverified_rerank_selection_policy")
}

func TestRerankStageProofRequiresClosedExplicitEmptyAndGroupingOff(t *testing.T) {
	const good = `{"cutoff":50,"grouping":"disabled","before_grouping":[],"after_grouping":[],"after_refinement":[],"preselection":[]}`
	var decoded RerankRankingStages
	require.NoError(t, json.Unmarshal([]byte(good), &decoded))
	require.NotNil(t, decoded.Preselection)
	for _, bad := range []string{
		strings.Replace(good, `"preselection":[]`, `"preselection":null`, 1),
		strings.Replace(good, `,"preselection":[]`, "", 1),
		strings.Replace(good, `"grouping":"disabled"`, `"Grouping":"disabled"`, 1),
		strings.Replace(good, `"grouping":"disabled"`, `"grouping":"enabled","grouping":"disabled"`, 1),
		strings.Replace(good, `"grouping":"disabled"`, `"grouping":"disabled","evidence_ids":[]`, 1),
		strings.Replace(good, `"after_grouping":[]`, `"after_grouping":["fabricated"]`, 1),
		strings.Replace(good, `"after_refinement":[]`, `"after_refinement":["fabricated"]`, 1),
		strings.Replace(good, `"cutoff":50`, `"cutoff":10`, 1),
	} {
		require.Error(t, json.Unmarshal([]byte(bad), &decoded), bad)
	}
	p := RankingPacket{Decision: true, Limit: 10, CandidateLimit: 60, WeightReason: "no_usable_vector", RelaxedWeight: 1, Hydrated: map[string]string{}, Selected: []string{}, RerankStages: &decoded}
	restored, err := ReconstructRerankReplayStages(p, nil)
	require.NoError(t, err)
	require.Equal(t, decoded, restored)
	require.NoError(t, VerifyRerankReplaySelection(p, nil))
}
