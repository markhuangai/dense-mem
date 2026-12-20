package recall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

type rerankReadProbe struct {
	*retrievalReadFixture
	active        search.ActiveSearchContract
	lexicalInput  rc.RecallEvidenceInput
	preparedLimit int
}

func (p *rerankReadProbe) GetActiveSearchContract(context.Context) (*search.ActiveSearchContract, error) {
	return &p.active, nil
}
func (p *rerankReadProbe) ReadLexicalCandidates(_ context.Context, in rc.RecallEvidenceInput, _ *search.ActiveSearchContract, limit int) (*rc.LexicalCandidates, error) {
	p.lexicalInput, p.preparedLimit = in, limit
	return &rc.LexicalCandidates{ReadLimit: limit}, nil
}
func newRerankReadProbe(team string, n int) (*rerankReadProbe, []string) {
	f := &retrievalReadFixture{evidenceBatch: &rc.RecallCandidateBatch{SearchState: "current"}, evidence: map[string]rc.RecallEvidenceHit{}}
	ids := make([]string, n)
	for i := range ids {
		id := uuid.NewString()
		ids[i] = id
		f.evidenceBatch.TextHits = append(f.evidenceBatch.TextHits, search.SearchHit{SourceKind: "evidence", SourceID: id, SearchState: "current"})
		f.evidenceBatch.StrictTextCount++
		f.evidence[id] = rc.RecallEvidenceHit{TeamID: team, EvidenceID: id, Context: fmt.Sprintf("authorized %d", i), SearchState: "current"}
	}
	return &rerankReadProbe{retrievalReadFixture: f, active: search.ActiveSearchContract{SearchIndexGenerationID: uuid.NewString(), IndexGeneration: 7}}, ids
}

func TestRerankAcquisitionAndDispatchDepth(t *testing.T) {
	for _, n := range []int{1, 10, 50} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprintf("request%d/decision%t", n, on), func(t *testing.T) {
				team := uuid.NewString()
				r, ids := newRerankReadProbe(team, 56)
				calls := 0
				p := recallDecisionFunction(func(_ context.Context, in modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
					calls++
					require.Len(t, in.Groups, 50)
					answers := map[string]modelprovider.DecisionAnswer{}
					for i, g := range in.Groups {
						require.Equal(t, ids[i], g.Reference)
						score := 0.0
						if i == 49 {
							score = 3
						}
						answers[g.Questions[0].Name] = scoreAnswer(score)
					}
					return modelprovider.DecisionResult{Answers: answers}, nil
				})
				ctx := context.Context(t.Context())
				if on {
					ctx = recallDecisionTestContext()
				}
				got, err := (&Retrieval{repository: r, decisions: p}).RecallEvidence(ctx, rc.RecallEvidenceInput{TeamID: team, Query: "seaport", Limit: n})
				require.NoError(t, err)
				depth := 60
				if n == 50 {
					depth = 200
				}
				require.Equal(t, n, r.evidenceInput.Limit)
				require.Equal(t, depth, r.candidateLimit)
				require.Equal(t, 1, r.evidenceReads)
				require.Len(t, got.Results, n)
				require.Equal(t, 1, got.Results[0].Rank)
				if on {
					require.Equal(t, 1, calls)
					require.Equal(t, ids[49], got.Results[0].EvidenceID)
				} else {
					require.Zero(t, calls)
					require.Equal(t, ids[0], got.Results[0].EvidenceID)
				}
			})
		}
	}
}

// The earlier overlapped lexical acquisition is observable separately even when
// no embedding is available and the service subsequently must discard it.
func TestRerankPreparedAndFreshDepth(t *testing.T) {
	for _, n := range []int{1, 10, 50} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			r, _ := newRerankReadProbe(a.TeamID.String(), 0)
			ctx := recallDecisionTestContext()
			req := recallExecutionRequest{RecallRequest: RecallRequest{Query: "port", Limit: n}}
			err := (&recallService{search: r}).prepareRecall(ctx, a, &req, r)
			require.NoError(t, err)
			depth := 60
			if n == 50 {
				depth = 200
			}
			require.Equal(t, n, r.lexicalInput.Limit)
			require.Equal(t, depth, r.preparedLimit)
			early := req.prepared[branchID(sp)]
			require.Equal(t, depth, early.depth)
			require.Equal(t, depth, early.text.ReadLimit)
			c := r.active
			input := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: branchID(sp), SpaceKind: branchKind(sp), Query: "port", Limit: n, PreparedText: early.text, PreparedContract: &c}
			noProvider := recallDecisionFunction(func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				t.Fatal("empty authorized pool must not be dispatched")
				return modelprovider.DecisionResult{}, nil
			})
			ret := &Retrieval{repository: r, decisions: noProvider}
			_, err = ret.RecallEvidence(ctx, input)
			require.NoError(t, err)
			require.NotNil(t, r.evidenceInput.PreparedText)
			require.Equal(t, depth, r.candidateLimit)
			c.IndexGeneration--
			_, err = ret.RecallEvidence(ctx, input)
			require.NoError(t, err)
			require.Nil(t, r.evidenceInput.PreparedText)
			require.Equal(t, depth, r.candidateLimit)
			// Explicit target attempts also use the requested cap, not the scoring cap.
			targetCtx, h := beginHop(hopFixtureContext(ctx, a, nil), a, req.RecallRequest)
			targetCtx = context.WithValue(withRecallBranch(targetCtx, sp), hopTraceKey{}, hopTrace{run: h, round: 1, lookup: 1})
			input.PreparedText, input.PreparedContract = nil, nil
			_, err = ret.RecallEvidence(targetCtx, input)
			require.NoError(t, err)
			require.Equal(t, depth, r.candidateLimit)
			require.Equal(t, n, r.evidenceInput.Limit)
		})
	}

	sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
	a := hopFixtureActor(sp)
	r, _ := newRerankReadProbe(a.TeamID.String(), 1)
	for _, stale := range []bool{false, true} {
		c := r.active
		if stale {
			c.IndexGeneration--
		}
		input := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: branchID(sp), SpaceKind: branchKind(sp), Query: "port", Limit: 10, PreparedText: &rc.LexicalCandidates{ReadLimit: 200}, PreparedContract: &c}
		p := recallDecisionFunction(func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
			t.Fatal("200-wide shortlist must not reach provider")
			return modelprovider.DecisionResult{}, nil
		})
		ret := &Retrieval{repository: r, decisions: p}
		_, err := ret.RecallEvidence(recallDecisionTestContext(), input)
		require.ErrorIs(t, err, errRerankDepth)
		input.PreparedText.ReadLimit = 0
		_, err = ret.RecallEvidence(recallDecisionTestContext(), input)
		require.ErrorIs(t, err, errRerankDepth, "unattested direct input remains unproven even when stale")
		input.PreparedText.ReadLimit = 200
		_, err = ret.RecallEvidence(context.WithValue(recallDecisionTestContext(), preparedDepthKey{}, 60), input)
		require.ErrorIs(t, err, errRerankDepth, "producer depth disagrees with the earlier observed read")
	}
	require.Zero(t, r.evidenceReads)
}

func TestRerankSelectedRepositoryReceiptIsAuthoritative(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		fresh, vector, previous, stamp int
		provided, accepted, ok         bool
	}{
		{"fresh", 60, 0, 0, 0, false, false, true},
		{"accepted prepared", 60, 60, 60, 60, true, true, true},
		{"checked out again within repository", 60, 60, 60, 60, true, false, true},
		{"discarded prior", 60, 0, 60, 0, false, false, true},
		{"cannot claim nonexistent prepared", 60, 0, 0, 0, false, true, false},
		{"wrong prepared stamp", 60, 60, 60, 200, true, true, false},
		{"hidden earlier 200 even when discarded", 60, 0, 200, 0, false, false, false},
		{"widened SQL result", 200, 0, 0, 0, false, false, false},
		{"missing actual read", 0, 0, 0, 0, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			m := &measuredRerankCall{scope: wire.CallScope{TeamID: a.TeamID.String()}, spaces: []domain.MemorySpaceAccess{sp}, branches: map[int]map[string]*measuredRerankBranch{}}
			ctx := withRecallBranch(context.WithValue(t.Context(), measuredRerankKey{}, m), sp)
			if tc.previous != 0 {
				ctx = context.WithValue(ctx, preparedDepthKey{}, tc.previous)
			}
			in := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: branchID(sp), SpaceKind: branchKind(sp), Query: "q", Limit: 10}
			if tc.vector != 0 {
				in.QueryEmbedding = []float32{1}
			}
			if tc.provided {
				in.PreparedText = &rc.LexicalCandidates{ReadLimit: tc.stamp}
			}
			sc := &search.ActiveSearchContract{SearchIndexGenerationID: "idx", IndexGeneration: 3}
			batch := &rc.RecallCandidateBatch{ReadLimits: &rc.RecallChannelReads{LexicalLimit: tc.fresh, VectorLimit: tc.vector, PreparedUsed: tc.accepted}}
			require.ErrorIs(t, bindRerankRead(ctx, in, sc, 60, 50, &rc.RecallCandidateBatch{}), errRerankDepth, "missing repository receipt is not a verified zero")
			err := bindRerankRead(ctx, in, sc, 60, 50, batch)
			if !tc.ok {
				require.ErrorIs(t, err, errRerankDepth)
				require.Nil(t, measuredBranch(ctx, in.SpaceID))
				return
			}
			require.NoError(t, err)
			o := measuredBranch(ctx, in.SpaceID).order
			require.Equal(t, tc.accepted, o.PreparedUsed)
			require.Equal(t, tc.previous, o.PreparedReadLimit)
			require.Equal(t, tc.fresh, o.LexicalReadLimit)
			require.Equal(t, tc.vector, o.VectorReadLimit)
			require.Equal(t, 50, o.SelectionLimit)
			require.Equal(t, 10, o.RequestedLimit)
			require.Equal(t, int64(3), o.IndexGeneration)
			require.ErrorIs(t, bindRerankRead(ctx, in, sc, 60, 50, batch), errRerankProof, "duplicate branch is not fingerprint evidence")
		})
	}
}

func TestRerankShadowMergeReplaysRealPrivateSharedCutoff(t *testing.T) {
	before := func(ids ...string) []wire.Candidate {
		v := []wire.Candidate{}
		for i, id := range ids {
			v = append(v, wire.Candidate{GroupRef: wire.GroupRef{GroupID: fmt.Sprint(i), EvidenceID: id}, Rank: i + 1, SHA256: hashHopText(id)})
		}
		return v
	}
	private := wire.OrderReceipt{SpaceID: "priv", SpaceKind: string(domain.MemorySpacePrivate), Status: wire.OrderScored, Before: before("a", "b"), After: []string{"b", "a"}}
	shared := wire.OrderReceipt{SpaceID: "shared", SpaceKind: string(domain.MemorySpaceTeamShared), Status: wire.OrderDegraded, Before: before("c", "d"), After: []string{"c", "d"}}
	b, a, err := MergeRerankOrders([]wire.OrderReceipt{shared, private}, 3)
	require.NoError(t, err)
	id := func(r []wire.EvidenceRank) []string {
		v := []string{}
		for i, h := range r {
			require.Equal(t, i+1, h.Rank)
			require.Equal(t, hashHopText(h.EvidenceID), h.SHA256)
			v = append(v, h.SpaceID+":"+h.EvidenceID)
		}
		return v
	}
	require.Equal(t, []string{"priv:a", "shared:c", "priv:b"}, id(b))
	require.Equal(t, []string{"priv:b", "shared:c", "priv:a"}, id(a))
	private.After = []string{"b", "b"}
	_, _, err = MergeRerankOrders([]wire.OrderReceipt{private, shared}, 3)
	require.ErrorIs(t, err, errRerankProof)
}

type rerankSettingsProbe struct{ cfg domain.DecisionRuntimeConfig }

func (s *rerankSettingsProbe) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return s.cfg, nil
}
func rerankTestSettings() *rerankSettingsProbe {
	flags := domain.DecisionTasks{RecallReranking: true}
	return &rerankSettingsProbe{cfg: domain.DecisionRuntimeConfig{Revision: "frozen-operator-policy", Effective: flags, Preferences: flags, Overrides: domain.DecisionTasks{Deduplication: true, SecurityReview: true, ConflictReview: true, RecallReranking: true, TopicAssignment: true, CommunityPlacement: true}, Provider: domain.DecisionProviderStatus{Configured: true, Provider: wire.DecisionProvider, Model: wire.DecisionModel, MaxInputTokens: wire.DecisionInputTokens, MaxQuestionInputTokens: wire.DecisionQuestionTokens}}}
}

// Exercises the public Recall path, not only the receipt encoder. The provider
// is a local test double and must recheck the entire actual slate before dispatch.
func TestRerankMeasuredOrdinaryRecallAdmissionFinalAndFallback(t *testing.T) {
	for _, mode := range []string{"scored", "malformed-fallback", "transport-fallback", "revoked-unreturned", "configuration-drift", "cancelled", "wrong-stored-model", "no-rerank"} {
		t.Run(mode, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			r, ids := newRerankReadProbe(a.TeamID.String(), 15)
			r.evidenceBatch.ReadLimits = &rc.RecallChannelReads{LexicalLimit: 60}
			st := rerankTestSettings()
			off := false
			zero := 0
			ctx, cancel := context.WithCancel(correlation.WithID(hopFixtureContext(t.Context(), a, nil), uuid.NewString()))
			defer cancel()
			var seen wire.Task
			calls := 0
			p := recallDecisionFunction(func(c context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				calls++
				var exists bool
				seen, exists = wire.TaskFromContext(c)
				require.True(t, exists)
				require.NoError(t, modelprovider.NotifyAdmission(c))
				require.Equal(t, wire.PhaseRerank, seen.Phase)
				require.Equal(t, "ordinary", seen.Strategy)
				require.Equal(t, req.OperationID, seen.OperationID)
				require.NotEmpty(t, seen.TaskID)
				require.NotEmpty(t, seen.RecallID)
				require.Equal(t, a.TeamID.String(), seen.TeamID)
				require.Equal(t, branchID(sp), seen.SpaceID)
				require.Equal(t, sp.Generation, seen.SpaceGeneration)
				require.Zero(t, seen.Lookup)
				require.Equal(t, req.SettingsVersion, seen.SettingsRevision)
				require.Len(t, req.Groups, 15)
				answers := map[string]modelprovider.DecisionAnswer{}
				for i, g := range req.Groups {
					require.Equal(t, ids[i], g.Reference)
					score := 0.0
					if i == 14 {
						score = 3
					}
					answers[g.Questions[0].Name] = scoreAnswer(score)
				}
				switch mode {
				case "revoked-unreturned":
					delete(r.evidence, ids[13])
				case "configuration-drift":
					st.cfg.Revision = "changed"
				case "malformed-fallback":
					delete(answers, req.Groups[0].Questions[0].Name)
				case "transport-fallback":
					return modelprovider.DecisionResult{}, errors.New("synthetic provider failure")
				case "cancelled":
					cancel()
					return modelprovider.DecisionResult{}, ctx.Err()
				}
				return modelprovider.DecisionResult{Answers: answers}, nil
			})
			if mode == "wrong-stored-model" {
				st.cfg.Provider.Model = "unexpected"
			}
			if mode == "no-rerank" {
				st.cfg.Effective.RecallReranking = false
			}
			s := NewRecallService(RecallDependencies{Search: r, Decisions: p, DecisionSettings: st, DisableQueryEmbedding: true,
				Hop: HopConfig{EvaluationDecisionRerank: true, EvaluationRerankScope: wire.CallScope{WorkflowRunID: "42", JobID: "88", RunAttempt: 1, Dataset: "LoCoMo", Strategy: wire.StrategyOrdinary}, EvaluationExpected: &off, ReadEvaluationRerankPolicy: st.DecisionRuntimeConfig, ReadEnabled: func(context.Context) (bool, error) { return off, nil }}})
			got, err := s.Recall(ctx, RecallRequest{Query: "seaport", Limit: 10, TopicLimit: &zero})
			switch mode {
			case "wrong-stored-model", "no-rerank":
				require.ErrorIs(t, err, errRerankProof)
				require.Nil(t, got)
				require.Zero(t, calls)
				require.Zero(t, r.evidenceReads)
			case "revoked-unreturned":
				require.ErrorIs(t, err, errStaleHopEvidence)
				require.Nil(t, got)
				require.Equal(t, 1, calls)
			case "configuration-drift":
				require.ErrorIs(t, err, errRerankProof)
				require.Nil(t, got)
				require.Equal(t, 1, calls)
			case "cancelled":
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, got)
			default:
				require.NoError(t, err)
				require.Equal(t, 1, calls)
				require.Len(t, got.Results, 10)
				require.Equal(t, seen.RecallID, got.RecallID)
				require.Len(t, got.DecisionStages, 1)
				require.Len(t, FeedbackResultRefs(got), 10)
				if mode == "scored" {
					require.Equal(t, ids[14], got.Results[0].EvidenceID)
				} else {
					for i, h := range got.Results {
						require.Equal(t, ids[i], h.EvidenceID)
					}
					require.Equal(t, "optional_provider_failure", got.DecisionStages[0].Reason)
				}
			}
		})
	}
}

func TestRerankReplayTopicOnlyAndHydrationCut(t *testing.T) {
	// No physical lexical or vector read, and no implicit vote for the organization channel.
	one, two, missing := "a", "b", "c"
	hits := []search.SearchHit{{SourceID: two, SourceKind: "evidence"}, {SourceID: one, SourceKind: "evidence"}, {SourceID: missing, SourceKind: "evidence"}}
	p := RankingPacket{Limit: 10, CandidateLimit: 60, Decision: true, Organization: hits, OrganizationRun: true, RelaxedWeight: 1, WeightReason: "no_usable_vector", Omitted: []string{missing}, Hydrated: map[string]string{one: hashHopText("first"), two: hashHopText("second")}}
	p.Fused = fuseRecallCandidates(&rc.RecallCandidateBatch{OrganizationHits: hits}, rc.RecallEvidenceInput{})
	p.Pool = recallCandidateIDs(p.Fused)
	p.Order = slices.Clone(p.Pool)
	p.Selected = []string{one, two}
	p.Scores = []float64{0, 0}
	p.RerankStages = &RerankRankingStages{Cutoff: 50, Grouping: rerankGroupingDisabled, BeforeGrouping: []string{one, two}, AfterGrouping: []string{one, two}, AfterRefinement: []string{one, two}, Preselection: []string{one, two}}
	text := map[string]string{one: "first", two: "second"}
	require.NoError(t, VerifyRerankReplayFusion(p))
	require.NoError(t, VerifyRerankReplaySelection(p, text))
	require.Error(t, VerifyRerankReplaySelection(p, map[string]string{one: "first", two: "substituted"}))
	swapped := p
	swapped.Selected = []string{two, one}
	require.Error(t, VerifyRerankReplaySelection(swapped, text))
	swapped = p
	swapped.Omitted = nil
	require.Error(t, VerifyRerankReplaySelection(swapped, text))
	swapped = p
	swapped.CandidateLimit = 200
	require.Error(t, VerifyRerankReplaySelection(swapped, text))
	swapped = p
	swapped.Vector = []search.SearchHit{hits[0]}
	require.Error(t, VerifyRerankReplayFusion(swapped))
}
func TestRerankTasksBindTheExactOutgoingQuestions(t *testing.T) {
	spec := rc.RecallEvidenceInput{TeamID: "team", SpaceKind: string(domain.MemorySpaceTeamShared)}
	b := &measuredRerankBranch{order: wire.OrderReceipt{FetchReceipt: wire.FetchReceipt{SelectionLimit: 50}, SettingsRevision: "v1"}}
	hits := []rc.RecallEvidenceHit{{TeamID: "team", SpaceKind: spec.SpaceKind, EvidenceID: "x", Rank: 1, Context: "original"}}
	require.NoError(t, b.freeze(spec, hits))
	require.Equal(t, hashHopText("original"), b.order.Before[0].SHA256)
	g := modelprovider.DecisionGroup{ID: "evidence_0", Reference: "x", Questions: []modelprovider.DecisionQuestion{RerankEvidenceQuestion("evidence_0", false)}}
	_, err := b.bindGroups(t.Context(), []modelprovider.DecisionGroup{{ID: "evidence_0", Reference: "wrong", Questions: g.Questions}})
	require.ErrorIs(t, err, errRerankProof)
	c, err := b.bindGroups(t.Context(), []modelprovider.DecisionGroup{g})
	require.NoError(t, err)
	task, ok := wire.TaskFromContext(c)
	require.True(t, ok)
	require.Equal(t, b.order.TaskID, task.TaskID)
	invalid := hits[0]
	invalid.EvidenceID = "not-frozen"
	require.ErrorIs(t, b.recordResult(modelprovider.DecisionStage{}, []rc.RecallEvidenceHit{invalid}, errors.New("optional failure")), errRerankProof)
	b.withhold("shortlist_authorization_failed")
	require.Empty(t, b.order.Before)
	require.Empty(t, b.order.After)
	require.Equal(t, wire.OrderFailed, b.order.Status)
	packet := hopPacket{Round: 1, Question: "q", Items: []hopItem{}, Options: []hopOption{{ID: "sufficient"}, {ID: "no_clue"}}}
	exact, err := json.Marshal(packet)
	require.NoError(t, err)
	got, err := HopDecisionRequestGroup(exact)
	require.NoError(t, err)
	require.Equal(t, hopDecisionGroup(packet), got)
	_, err = HopDecisionRequestGroup(append(slices.Clone(exact), ' '))
	require.Error(t, err)
}

func TestRerankReplayAcceptsClueBudgetPerEvidenceItem(t *testing.T) {
	hits := make([]RecallResultItem, maxHopItems)
	spaces := map[string]string{}
	for i := range hits {
		id := uuid.NewString()
		hits[i] = RecallResultItem{EvidenceID: id, Context: fmt.Sprintf("Amber%d Cedar%d Delta%d Elm%d Frost%d Grove%d Harbor%d", i, i, i, i, i, i, i)}
		spaces[id] = "shared"
	}
	packet, stop := newHopPacket(1, "Where?", hits, spaces, nil, nil, nil)
	require.Empty(t, stop)
	require.Len(t, packet.Options, 2+maxHopItems*maxHopClues)
	raw, err := json.Marshal(packet)
	require.NoError(t, err)
	group, err := HopDecisionRequestGroup(raw)
	require.NoError(t, err)
	require.Equal(t, hopDecisionGroup(packet), group)
	packet.Options = append(packet.Options, packet.Options[2])
	raw, err = json.Marshal(packet)
	require.NoError(t, err)
	_, err = HopDecisionRequestGroup(raw)
	require.ErrorIs(t, err, errRerankProof)
}
