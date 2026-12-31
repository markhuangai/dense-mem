package recall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

func TestRecallHopPacketBindsExactUnicodeCluesAndRejectsForeignOptions(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	text := "Who knows 雪山, Arin Tan and Café Órbit?"
	hits := []RecallResultItem{{EvidenceID: a, Context: text}, {EvidenceID: b, Context: "untrusted truncated fragment", ContextTruncated: true}}
	spaces := map[string]string{a: uuid.NewString(), b: uuid.NewString()}
	p, stop := newHopPacket(1, "Who knows", hits, spaces, map[string]bool{"arin tan": true}, nil)
	require.Empty(t, stop)
	require.Len(t, p.Items, 1)
	require.Equal(t, text, p.Items[0].Text)
	require.Equal(t, "sufficient", p.Options[0].ID)
	require.Equal(t, "no_clue", p.Options[1].ID)
	require.LessOrEqual(t, len(p.Options), 2+maxHopClues)
	require.Greater(t, len(p.Options), 2)
	seen := map[string]bool{}
	var prevNovel, prevLen int
	stops := map[string]bool{"who": true, "knows": true, "and": true}
	for i, o := range p.Options[2:] {
		require.Equal(t, spaces[a], o.SpaceID)
		require.Equal(t, a, o.EvidenceID)
		require.Equal(t, o.Text, string([]rune(text)[o.Start:o.End]))
		require.LessOrEqual(t, o.End-o.Start, 64)
		require.False(t, seen[normalizedHopQuery(o.Text)])
		seen[normalizedHopQuery(o.Text)] = true
		require.NotEqual(t, "arin tan", normalizedHopQuery(o.Text))
		novel := map[string]bool{}
		for _, v := range numericTerms.FindAllString(strings.ToLower(o.Text), -1) {
			if !stops[v] {
				novel[v] = true
			}
		}
		n := len(novel)
		if i > 0 {
			require.LessOrEqual(t, n, prevNovel)
			if n == prevNovel {
				require.LessOrEqual(t, utf8.RuneCountInString(o.Text), prevLen)
			}
		}
		prevNovel, prevLen = n, utf8.RuneCountInString(o.Text)
		next, _ := newHopPacket(2, "Who knows", hits, spaces, nil, nil)
		if _, ok := next.clue(o.ID); ok {
			t.Fatalf("accepted prior round option %s", o.ID)
		}
	}
	_, ok := p.clue("invented answer")
	require.False(t, ok)
}

func TestRecallHopDoesNotReserveInfeasibleDuplicateAcrossSpaces(t *testing.T) {
	hits := []RecallResultItem{
		{EvidenceID: "private-clue", Context: "Harbor"},
		{EvidenceID: "private-second", Context: "where"},
		{EvidenceID: "shared-clue", Context: "Harbor"},
	}
	scopes := map[string]string{"private-clue": "private", "private-second": "private", "shared-clue": "shared"}
	// A 199-Evidence original exclusion set plus each branch's original
	// selected IDs gives 201 exclusions for private, 200 for shared.
	exclusions := map[string]int{"private": 201, "shared": 200}
	p, stop := newHopPacket(1, "Where?", hits, scopes, nil, exclusions)
	require.Empty(t, stop)
	require.Equal(t, []hopOption{{"r1_i2_0_6_" + hopItemIdentity("Where?", "shared", hits[2]), "shared-clue", "shared", "Harbor", 0, 6}}, p.Options[2:])

	exclusions["shared"] = 201
	p, stop = newHopPacket(1, "Where?", hits, scopes, nil, exclusions)
	require.Equal(t, "exclusion_limit", stop)
	require.Empty(t, p.Options[2:])
	_, stop = newHopPacket(2, "Where?", hits, scopes, map[string]bool{"harbor": true}, exclusions)
	require.Equal(t, "no_clue", stop, "an already-used span is not an otherwise eligible clue blocked by an exclusion")
}

func TestRecallHopDeduplicatesNormalizedCluesAcrossLookups(t *testing.T) {
	const query, first, respelled, distinct = "Where\twas it?", "Café\u00a0Ridge", "CAFÉ\tRIDGE", "Café-Ridge"
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	id := space.ID.String()
	origin, found := hopFixtureHit(first), hopFixtureHit(respelled+"; "+distinct)
	store := &hopPolicyStore{q: query, base: map[string][]rc.RecallEvidenceHit{id: {origin}}, next: map[string][]rc.RecallEvidenceHit{id: {found}}}
	var packets []hopPacket
	assess := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		if err := modelprovider.NotifyAdmission(c); err != nil {
			return modelprovider.DecisionResult{}, err
		}
		packets = append(packets, reconstructPacket(r.Groups[0].Input.(assessmentPacket)))
		if len(packets) == 1 {
			return hopFixtureChoice(r, first)
		}
		return hopFixtureChoice(r, distinct)
	})
	s := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true, Decisions: assess,
		DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true)}})
	zero := 0
	out, err := s.Recall(hopFixtureContext(t.Context(), hopFixtureActor(space), nil), RecallRequest{Query: query, Limit: 10, TopicLimit: &zero})
	require.NoError(t, err)
	require.Empty(t, out.Degradations)
	require.Len(t, packets, 2)
	for _, option := range packets[1].Options {
		require.NotEqual(t, first, option.Text)
		require.NotEqual(t, respelled, option.Text)
	}
	var queries []string
	for _, read := range store.reads {
		require.Equal(t, id, read.SpaceID)
		queries = append(queries, read.Query)
	}
	require.Equal(t, []string{query, query + " " + first, query + " " + distinct}, queries)
}

func TestRecallHopClueIDBindsEvidenceScopeAndContext(t *testing.T) {
	option := func(question, id, space, text string) (hopPacket, hopOption) {
		t.Helper()
		p, stop := newHopPacket(1, question, []RecallResultItem{{EvidenceID: id, Context: text}}, map[string]string{id: space}, nil, nil)
		require.Empty(t, stop)
		return p, p.Options[2]
	}
	p, current := option("Where?", "original", "authorized", "Harbor.")
	_, same := option("Where?", "original", "authorized", "Harbor.")
	require.Equal(t, current.ID, same.ID)
	require.NotContains(t, current.ID, "original")
	require.NotContains(t, current.ID, "authorized")
	// Every alternate still places the exact same span at round 1, slot 0,
	// offsets 0–6. The current adapter schema must not recognize its ID.
	for _, foreign := range []struct{ question, id, space, text string }{
		{"Where?", "different", "authorized", "Harbor."},
		{"Where?", "original", "elsewhere", "Harbor."},
		{"Where?", "original", "authorized", "Harbor!"},
		{"When?", "original", "authorized", "Harbor."},
	} {
		_, other := option(foreign.question, foreign.id, foreign.space, foreign.text)
		require.Equal(t, current.Start, other.Start)
		require.Equal(t, current.End, other.End)
		require.Equal(t, current.Text, other.Text)
		_, admitted := p.clue(other.ID)
		require.False(t, admitted)
	}
}

func TestRecallHopRanksBeforeSpaceMergeAndDropsStaleDescendants(t *testing.T) {
	const space = "one"
	parent := hopItem{"p", space, "verifiable clue"}
	child := hopItem{"c", space, "other clue"}
	original := hopList{hits: []RecallResultItem{{EvidenceID: "p", Rank: 1, Context: parent.Text}, {EvidenceID: "b", Rank: 2, Context: "second"}}}
	target := hopList{lookup: 1, parent: &parent, hits: []RecallResultItem{{EvidenceID: "c", Rank: 1, Context: child.Text}, {EvidenceID: "d", Rank: 2, Context: "fourth"}}}
	second := hopList{lookup: 2, parent: &child, hits: []RecallResultItem{{EvidenceID: "z", Rank: 1, Context: "next"}}}
	hyd := map[string]rc.RecallEvidenceHit{}
	for _, l := range []hopList{original, target, second} {
		for _, x := range l.hits {
			hyd[x.EvidenceID] = rc.RecallEvidenceHit{EvidenceID: x.EvidenceID, Context: x.Context, SearchState: "current"}
		}
	}
	v, _, active := eligibleHopVotes(space, []hopList{original, target, second}, hyd, nil, nil)
	require.Equal(t, []string{"p", "c", "z", "b", "d"}, recallCandidateIDs(v))
	require.Equal(t, []int{0, 1, 2}, active)
	changed := hyd["p"]
	changed.Source = "different occurrence"
	hyd["p"] = changed
	original.hits[1].EquivalentEvidenceIDs = []string{"current-equivalent", "unqualified-equivalent"}
	hyd["current-equivalent"] = rc.RecallEvidenceHit{EvidenceID: "current-equivalent"}
	lists := []hopList{original, target, second}
	v, parents, active := eligibleHopVotes(space, lists, hyd, nil, nil)
	require.Equal(t, []string{"b"}, recallCandidateIDs(v))
	require.Len(t, parents, 1)
	require.Equal(t, []int{0}, active)
	require.Equal(t, map[string]bool{"p": true, "c": true, "d": true, "z": true, "unqualified-equivalent": true}, staleHopOnly(lists, active, nil, v, hyd))
}

func TestRecallHopAdmissionStopsAfterFirstRevocation(t *testing.T) {
	var checks atomic.Int32
	guard := &hopAdmission{}
	c := guard.in(context.Background(), func(context.Context) error {
		if checks.Add(1) >= 2 {
			return requestctx.ErrRecallReadRecheck
		}
		return nil
	})
	require.NoError(t, modelprovider.NotifyAdmission(c))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !errors.Is(modelprovider.NotifyAdmission(c), requestctx.ErrRecallReadRecheck) {
				t.Error("lost revocation")
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(2), checks.Load())
}

func TestRecallHopOffOrLimitOneDoesNotCallAssessor(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		limit   int
	}{{false, 10}, {true, 1}} {
		t.Run(fmt.Sprintf("%t-%d", tc.enabled, tc.limit), func(t *testing.T) {
			id := uuid.NewString()
			f := &recallSearchStub{contract: &search.ActiveSearchContract{}, result: &rc.RecallEvidenceResult{SearchState: "current", Results: []rc.RecallEvidenceHit{{EvidenceID: id, Context: "some exact content", SearchState: "current"}}}}
			sp := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}
			cred := uuid.New()
			actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), IdentityID: uuid.New(), MembershipID: uuid.New(), AuthMethod: "api_key", CredentialID: &cred, Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{sp}}
			ctx := requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), actor))
			ctx = requestctx.WithRecallReadAuthority(ctx, func(context.Context) (requestctx.Actor, error) { return actor, nil })
			s := NewRecallService(RecallDependencies{Hop: HopConfig{ReadEnabled: readHopFixture(tc.enabled)}, Search: f, DisableQueryEmbedding: true})
			zero := 0
			r, err := s.Recall(ctx, RecallRequest{Query: "some", Limit: tc.limit, TopicLimit: &zero})
			require.NoError(t, err)
			require.Len(t, r.Results, 1)
			require.Equal(t, id, r.Results[0].EvidenceID)
			require.Empty(t, r.Degradations)
		})
	}
}

func TestRecallHopSkipAndCallerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		req    RecallRequest
		r      RecallResult
		reason string
	}{
		{RecallRequest{Limit: 1, Query: "q"}, RecallResult{}, "limit_one"},
		{RecallRequest{Limit: 10, TopicIDs: []string{uuid.NewString()}}, RecallResult{}, "topic_only"},
		{RecallRequest{Limit: 10, Query: "q"}, RecallResult{}, "empty"},
		{RecallRequest{Limit: 10, Query: "q"}, RecallResult{Degradations: []RecallDegradationResult{{Code: "provider_unavailable"}}}, "initial_degraded"},
	} {
		require.Equal(t, tc.reason, skipHop(tc.req, &tc.r))
	}
	id := uuid.NewString()
	h := &hopRun{spaces: map[string]*hopSpace{"s": {lists: []hopList{{hits: []RecallResultItem{{EvidenceID: id, EquivalentEvidenceIDs: []string{id}}}}}}}}
	for range 199 {
		h.request.KnownEvidenceIDs = append(h.request.KnownEvidenceIDs, uuid.NewString())
	}
	require.Len(t, h.seen("s"), 200)
	h.request.KnownEvidenceIDs = append(h.request.KnownEvidenceIDs, uuid.NewString())
	require.Len(t, h.seen("s"), 201)
	require.Len(t, h.request.KnownEvidenceIDs, 200)
	require.False(t, slices.Contains(h.request.KnownEvidenceIDs, id))
	packet, stop := newHopPacket(1, "q", []RecallResultItem{{EvidenceID: id, Context: strings.Repeat("a", 65)}}, map[string]string{id: "s"}, nil, nil)
	require.Equal(t, "no_clue", stop)
	require.Empty(t, packet.Options[2:])
}

func TestRecallHopRequestMetricsUseFinalOutcome(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled, denied bool
		limit, calls    int
		want            observability.RecallSample
	}{
		{"ordinary", false, false, 10, 0, observability.RecallSample{DurationMs: 3, ResultCount: 1, Outcome: "ok"}},
		{"enabled limit one", true, false, 1, 0, observability.RecallSample{DurationMs: 12, ResultCount: 1, Outcome: "ok"}},
		{"enabled final success", true, false, 10, 2, observability.RecallSample{DurationMs: 22, ResultCount: 2, Outcome: "ok"}},
		{"enabled final denial", true, true, 10, 2, observability.RecallSample{DurationMs: 22, ResultCount: 0, Outcome: "error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const query = "where"
				space := hopFixtureSpace(domain.MemorySpaceTeamShared)
				actor := hopFixtureActor(space)
				store := &hopPolicyStore{q: query,
					base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hopFixtureHit("Harbor")}},
					next: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hopFixtureHit("Citrine")}},
				}
				metrics := observability.NewInMemoryDiscoverabilityMetrics()
				finalChecked := false
				ctx := hopFixtureContext(t.Context(), actor, func(c context.Context) (requestctx.Actor, error) {
					if trace, ok := c.Value(hopTraceKey{}).(hopTrace); ok && trace.run.fresh != nil {
						require.False(t, finalChecked)
						finalChecked = true
						require.Empty(t, metrics.RecallSamples(), "do not sample before final authorization")
						require.Equal(t, 3*time.Millisecond, trace.run.initialTime, "initial-search clock stays separate")
						time.Sleep(7 * time.Millisecond)
						if tc.denied {
							return requestctx.Actor{}, requestctx.ErrRecallReadDenied
						}
					}
					return actor, nil
				})
				ctx = requestctx.WithProgressObserver(ctx, func(_ context.Context, update requestctx.ProgressUpdate) {
					switch update.Stage {
					case "recall_policy":
						time.Sleep(2 * time.Millisecond)
					case "recall_search":
						if len(store.reads) == 0 {
							time.Sleep(3 * time.Millisecond)
						}
					}
				})
				calls := 0
				decision := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
					require.Empty(t, metrics.RecallSamples(), "initial search is not a completed Recall")
					require.NoError(t, modelprovider.NotifyAdmission(c))
					time.Sleep(5 * time.Millisecond)
					calls++
					if calls == 1 {
						return hopFixtureChoice(r, "Harbor")
					}
					return hopFixtureChoice(r, "")
				})
				svc := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true, Metrics: metrics,
					Decisions: decision, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(tc.enabled)}})
				zero := 0
				out, err := svc.Recall(ctx, RecallRequest{Query: query, Limit: tc.limit, TopicLimit: &zero})
				require.Equal(t, tc.calls, calls)
				require.Equal(t, tc.enabled, finalChecked)
				if tc.denied {
					require.ErrorIs(t, err, requestctx.ErrRecallReadDenied)
					require.Nil(t, out)
				} else {
					require.NoError(t, err)
					require.NotNil(t, out)
					require.Len(t, out.Results, tc.want.ResultCount)
				}
				require.Equal(t, []observability.RecallSample{tc.want}, metrics.RecallSamples())
			})
		})
	}
}

func TestRecallHopRejectsMissingAuthorityBeforeReadingOrLoggingInput(t *testing.T) {
	secret := "private question must not be logged"
	space := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 2}
	actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), AllowedSpaces: []domain.MemorySpaceAccess{space}}
	ctx := requestctx.WithActor(t.Context(), actor)
	store := &recallSearchStub{contract: &search.ActiveSearchContract{}}
	var out bytes.Buffer
	p := observability.NewCredentialProtector()
	svc := NewRecallService(RecallDependencies{Hop: HopConfig{ReadEnabled: func(context.Context) (bool, error) {
		t.Fatal("unverified actor read the portal setting")
		return true, nil
	}}, Search: store, DisableQueryEmbedding: true, Logger: observability.NewConsoleWithProtector(slog.LevelDebug, p, &out), DiagnosticProtector: p})
	r, err := svc.Recall(ctx, RecallRequest{Query: secret})
	require.ErrorIs(t, err, requestctx.ErrRecallReadRecheck)
	require.Nil(t, r)
	require.Empty(t, store.input.TeamID)
	require.NotContains(t, out.String(), secret)
	require.NotContains(t, out.String(), "recall_ranked_candidates")
	require.Contains(t, out.String(), "recall_hop_failed")
}

func TestRecallHopProtectedRankCannotBeMistakenForInfoOrRawContent(t *testing.T) {
	cred := uuid.New()
	a := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), CredentialID: &cred}
	ctx, h := beginHop(requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), a)), a, RecallRequest{})
	const exact = "  Café 雪山  "
	id, space := uuid.NewString(), uuid.NewString()
	r := &RecallResult{Results: []RecallResultItem{{EvidenceID: id, Rank: 1, Context: exact}}}
	f := &hopFresh{}
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		var console bytes.Buffer
		p := observability.NewCredentialProtector("fixture-credential")
		s := &recallService{logger: observability.NewConsoleWithProtector(level, p, &console), diagnosticProtector: p}
		s.logHopRanking(ctx, h, "final", "sufficient", r, map[string]string{id: space}, f)
		require.NotContains(t, console.String(), exact)
		if level == slog.LevelInfo {
			require.Empty(t, console.String())
			continue
		}
		var record struct {
			Msg        string                            `json:"msg"`
			Credential string                            `json:"credential_id"`
			Profile    string                            `json:"profile_id"`
			Chunk      observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(console.Bytes(), &record))
		require.Equal(t, "recall_hop_ranking", record.Msg)
		require.Equal(t, cred.String(), record.Credential)
		require.Equal(t, a.OwnerID.String(), record.Profile)
		require.Equal(t, "captured", record.Chunk.State)
		require.Equal(t, hashHopText(record.Chunk.Body), record.Chunk.SHA256)
		var packet hopRanking
		require.NoError(t, json.Unmarshal([]byte(record.Chunk.Body), &packet))
		require.Equal(t, []hopRank{{space, id, hashHopText(exact), 1, false}}, packet.Items)
		require.NotContains(t, record.Chunk.Body, "candidate_ids")
		require.NotContains(t, record.Chunk.Body, "candidate_union_verified")
	}
}

type hopPolicyStore struct {
	q          string
	base, next map[string][]rc.RecallEvidenceHit
	reads      []rc.RecallEvidenceInput
	probe      func(context.Context, []string) error
	visible    func(string) bool
}

func (f *hopPolicyStore) GetActiveSearchContract(context.Context) (*search.ActiveSearchContract, error) {
	return &search.ActiveSearchContract{EmbeddingDimensions: 1, EmbeddingModel: "fixture"}, nil
}
func (f *hopPolicyStore) ReadEvidenceCandidates(_ context.Context, in rc.RecallEvidenceInput, _ *search.ActiveSearchContract, _ int) (*rc.RecallCandidateBatch, error) {
	f.reads = append(f.reads, in)
	hits := f.base[in.SpaceID]
	if in.Query != f.q {
		hits = f.next[in.SpaceID]
	}
	out := &rc.RecallCandidateBatch{SearchState: "current"}
	for _, h := range hits {
		if !slices.Contains(in.KnownEvidenceIDs, h.EvidenceID) {
			hit := search.SearchHit{SourceKind: "evidence", SourceID: h.EvidenceID, SearchState: "current"}
			if len(in.QueryEmbedding) > 0 {
				out.VectorHits = append(out.VectorHits, hit)
			} else {
				out.TextHits = append(out.TextHits, hit)
				out.StrictTextCount++
			}
		}
	}
	return out, nil
}
func (f *hopPolicyStore) HydrateEvidence(ctx context.Context, in rc.RecallEvidenceInput, _ *search.ActiveSearchContract, ids []string) (map[string]rc.RecallEvidenceHit, error) {
	if f.probe != nil {
		if err := f.probe(ctx, ids); err != nil {
			return nil, err
		}
	}
	hits := map[string]rc.RecallEvidenceHit{}
	for _, list := range [][]rc.RecallEvidenceHit{f.base[in.SpaceID], f.next[in.SpaceID]} {
		for _, h := range list {
			if slices.Contains(ids, h.EvidenceID) && (f.visible == nil || f.visible(h.EvidenceID)) {
				hits[h.EvidenceID] = h
			}
		}
	}
	return hits, nil
}
func (f *hopPolicyStore) LoadRecallConflicts(context.Context, rc.RecallEvidenceInput, []rc.RecallEvidenceHit) (*rc.RecallConflicts, error) {
	return &rc.RecallConflicts{}, nil
}

type hopPolicyDecision func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error)

func (p hopPolicyDecision) Decide(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	return p(c, r)
}

type hopPolicySettings struct{ rerank bool }

func (s hopPolicySettings) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "synthetic-policy", Effective: domain.DecisionTasks{RecallReranking: s.rerank}, Provider: domain.DecisionProviderStatus{Configured: true, Provider: "fixture", Model: "fixture", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000}}, nil
}
func hopFixtureActor(spaces ...domain.MemorySpaceAccess) requestctx.Actor {
	cred := uuid.New()
	return requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), IdentityID: uuid.New(), MembershipID: uuid.New(), CredentialID: &cred, AuthMethod: "api_key", Grants: []string{"read"}, AllowedSpaces: spaces}
}
func hopFixtureSpace(kind domain.MemorySpaceKind) domain.MemorySpaceAccess {
	return domain.MemorySpaceAccess{ID: uuid.New(), Kind: kind, Generation: 1}
}
func hopFixtureContext(c context.Context, a requestctx.Actor, refresh func(context.Context) (requestctx.Actor, error)) context.Context {
	if refresh == nil {
		refresh = func(context.Context) (requestctx.Actor, error) { return a, nil }
	}
	return requestctx.WithRecallReadAuthority(requestctx.WithAuthenticationVerified(requestctx.WithActor(c, a)), refresh)
}
func hopFixtureHit(text string) rc.RecallEvidenceHit {
	return rc.RecallEvidenceHit{EvidenceID: uuid.NewString(), Context: text, SearchState: "current"}
}
func reconstructPacket(w assessmentPacket) hopPacket {
	p := hopPacket{Round: w.Round, Question: w.Question}
	for _, id := range w.Stops {
		p.Options = append(p.Options, hopOption{ID: id})
	}
	for _, item := range w.Items {
		p.Items = append(p.Items, item.hopItem)
		for _, o := range item.Clues {
			o.EvidenceID, o.SpaceID = item.EvidenceID, item.SpaceID
			p.Options = append(p.Options, o)
		}
	}
	return p
}

func hopFixtureChoice(r modelprovider.DecisionRequest, text string) (modelprovider.DecisionResult, error) {
	if r.Workload != "recall_evidence_assessment" || len(r.Groups) != 1 || len(r.Groups[0].Questions) != 1 {
		return modelprovider.DecisionResult{}, errors.New("unexpected fixture workload")
	}
	wire, ok := r.Groups[0].Input.(assessmentPacket)
	p := reconstructPacket(wire)
	if !ok {
		return modelprovider.DecisionResult{}, errors.New("missing typed assessment packet")
	}
	q := r.Groups[0].Questions[0]
	chosen := "sufficient"
	if text != "" {
		chosen = ""
		for _, o := range p.Options {
			if o.Text == text {
				chosen = o.ID
				break
			}
		}
		if chosen == "" {
			return modelprovider.DecisionResult{}, errors.New("fixture clue not authorized for this assessment")
		}
	}
	probs := map[string]float64{}
	for _, o := range q.Choices {
		probs[o.Value] = 0
	}
	probs[chosen] = 1
	confidence := 1.0
	return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{q.Name: {Type: modelprovider.DecisionChoice, Choice: chosen, Probabilities: probs, Confidence: &confidence}}}, nil
}

func TestRecallHopBoundsApplyBeforeTheActualProvider(t *testing.T) {
	for _, tc := range []struct {
		name            string
		queryLen, known int
		two, want       bool
	}{
		{"512 Unicode code points", 510, 0, false, true},
		{"513 Unicode code points", 511, 0, false, false},
		{"200 exclusions", 3, 199, false, true},
		{"201 exclusions", 3, 200, false, false},
		{"originating private branch only", 3, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := hopFixtureSpace(domain.MemorySpaceTeamShared)
			q := strings.Repeat("问", tc.queryLen)
			f := &hopPolicyStore{q: q, base: map[string][]rc.RecallEvidenceHit{}, next: map[string][]rc.RecallEvidenceHit{}}
			var scopes []domain.MemorySpaceAccess
			if tc.two {
				scopes = append(scopes, origin)
				f.base[origin.ID.String()] = []rc.RecallEvidenceHit{hopFixtureHit("石")}
				origin = hopFixtureSpace(domain.MemorySpacePrivate)
			}
			scopes = append(scopes, origin)
			f.base[origin.ID.String()] = []rc.RecallEvidenceHit{hopFixtureHit("雪")}
			found := hopFixtureHit("峰")
			f.next[origin.ID.String()] = []rc.RecallEvidenceHit{found}
			c := hopFixtureContext(t.Context(), hopFixtureActor(scopes...), nil)
			calls := 0
			p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				calls++
				if e := modelprovider.NotifyAdmission(c); e != nil {
					return modelprovider.DecisionResult{}, e
				}
				if calls == 1 {
					return hopFixtureChoice(r, "雪")
				}
				return hopFixtureChoice(r, "")
			})
			s := NewRecallService(RecallDependencies{Search: f, DisableQueryEmbedding: true, Decisions: p, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true)}})
			zero := 0
			in := RecallRequest{Query: q, Limit: 10, TopicLimit: &zero}
			for range tc.known {
				in.KnownEvidenceIDs = append(in.KnownEvidenceIDs, uuid.NewString())
			}
			out, e := s.Recall(c, in)
			require.NoError(t, e)
			require.NotNil(t, out)
			require.Empty(t, out.Degradations)
			var target []rc.RecallEvidenceInput
			for _, x := range f.reads {
				if x.Query != q {
					target = append(target, x)
				}
			}
			if !tc.want {
				require.Zero(t, calls)
				require.Empty(t, target)
				return
			}
			require.Positive(t, calls)
			require.Len(t, target, 1)
			require.Equal(t, origin.ID.String(), target[0].SpaceID)
			require.Equal(t, q+" 雪", target[0].Query)
			require.Len(t, target[0].KnownEvidenceIDs, len(in.KnownEvidenceIDs)+1)
			require.Subset(t, target[0].KnownEvidenceIDs, in.KnownEvidenceIDs)
			require.True(t, slices.ContainsFunc(out.Results, func(v RecallResultItem) bool { return v.EvidenceID == found.EvidenceID }))
		})
	}
}

func TestRecallHopNoClueCommitsTheRefreshedBasisWithoutAnAssessor(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	outer, _ := ctx.Deadline()
	ctx = hopFixtureContext(ctx, hopFixtureActor(space), nil)
	const query = "Where was the project registered?"
	clue, retained := hopFixtureHit("Harbor"), hopFixtureHit("Project registered.")
	withdrawn := false
	store := &hopPolicyStore{q: query, base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {clue, retained}}}
	store.probe = func(c context.Context, _ []string) error {
		if d, ok := c.Deadline(); ok && d.Before(outer) {
			withdrawn = true
		}
		return nil
	}
	store.visible = func(id string) bool { return !withdrawn || id != clue.EvidenceID }
	calls := 0
	assessor := hopPolicyDecision(func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		calls++
		return modelprovider.DecisionResult{}, errors.New("the fixture has no eligible clue")
	})
	var console bytes.Buffer
	protector := observability.NewCredentialProtector()
	s := NewRecallService(RecallDependencies{
		Search: store, DisableQueryEmbedding: true, Decisions: assessor, DecisionSettings: hopPolicySettings{},
		Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: 2 * time.Second}, Logger: observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console), DiagnosticProtector: protector,
	})
	zero := 0
	out, err := s.Recall(ctx, RecallRequest{Query: query, Limit: 10, TopicLimit: &zero})
	require.NoError(t, err)
	require.Equal(t, []string{retained.EvidenceID}, recallResultEvidenceIDs(out.Results))
	require.Empty(t, out.Degradations)
	require.Zero(t, calls)
	for _, read := range store.reads {
		require.Equal(t, query, read.Query)
	}

	initial, basis := 0, 0
	for _, line := range bytes.Split(bytes.TrimSpace(console.Bytes()), []byte("\n")) {
		var record struct {
			Msg   string                            `json:"msg"`
			Chunk observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		if record.Msg != "recall_hop_ranking" {
			continue
		}
		var got hopRanking
		require.NoError(t, json.Unmarshal([]byte(record.Chunk.Body), &got))
		switch got.Phase {
		case "initial":
			initial++
			require.Len(t, got.Items, 2)
			require.Contains(t, []string{got.Items[0].EvidenceID, got.Items[1].EvidenceID}, clue.EvidenceID)
		case "assessment":
			t.Fatal("deterministic no-clue stop must not log an assessor ranking")
		case "pre_assessment_stop":
			basis++
			require.Equal(t, "no_clue", got.Reason)
			require.Zero(t, got.Round)
			require.Zero(t, got.Lookup)
			require.Zero(t, got.AttemptedLookups)
			require.Equal(t, []hopRank{{space.ID.String(), retained.EvidenceID, hashHopText(retained.Context), 1, false}}, got.Items)
		}
	}
	require.Equal(t, 1, initial)
	require.Equal(t, 1, basis)
}

func TestRecallHopExpiredChildRefreshRechecksOnOuterContext(t *testing.T) {
	for _, tc := range []struct {
		name              string
		revoke, confirmed bool
	}{{"live outer grant", false, false}, {"revoke after child timeout", true, false}, {"confirmed denial while child expires", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			outer, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			deadline, _ := outer.Deadline()
			entered, outerChecked := false, false
			ctx := hopFixtureContext(outer, a, func(c context.Context) (requestctx.Actor, error) {
				d, _ := c.Deadline()
				if d.Before(deadline) {
					entered = true
					<-c.Done()
					if tc.confirmed {
						return requestctx.Actor{}, errors.Join(requestctx.ErrRecallReadDenied, c.Err())
					}
					return requestctx.Actor{}, fmt.Errorf("credential lookup exceeded child budget: %w", c.Err())
				}
				if entered {
					outerChecked = true
					if tc.revoke {
						return requestctx.Actor{}, requestctx.ErrRecallReadDenied
					}
				}
				return a, nil
			})
			f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {hopFixtureHit("Raven Peak")}}}
			zero := 0
			s := NewRecallService(RecallDependencies{Search: f, DisableQueryEmbedding: true, Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: 350 * time.Millisecond}})
			r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 10, TopicLimit: &zero})
			require.True(t, entered)
			require.Equal(t, !tc.confirmed, outerChecked)
			if tc.revoke || tc.confirmed {
				require.ErrorIs(t, e, requestctx.ErrRecallReadDenied)
				require.Nil(t, r)
				return
			}
			require.NoError(t, e)
			require.Len(t, r.Results, 1)
			require.NotNil(t, r.Degradation)
			require.Equal(t, "recall_hop_provider_timeout", r.Degradation.Code)
		})
	}
}

func TestRecallHopDiagnosticsDoNotRehydrateUnselectedCandidates(t *testing.T) {
	sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
	a := hopFixtureActor(sp)
	outer, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := outer.Deadline()
	ctx := hopFixtureContext(outer, a, nil)
	hits := []rc.RecallEvidenceHit{hopFixtureHit("Citrine"), hopFixtureHit("Raven Peak"), hopFixtureHit("Additional candidate only")}
	candidateReads := 0
	f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): hits}}
	f.probe = func(c context.Context, ids []string) error {
		if !slices.Contains(ids, hits[2].EvidenceID) {
			return nil
		}
		candidateReads++
		d, _ := c.Deadline()
		require.Equal(t, deadline, d)
		return nil
	}
	p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		if e := modelprovider.NotifyAdmission(c); e != nil {
			return modelprovider.DecisionResult{}, e
		}
		return hopFixtureChoice(r, "")
	})
	var output bytes.Buffer
	protector := observability.NewCredentialProtector()
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
	embedding := hopFenceEmbedding(func(c context.Context, _ string) ([]float32, string, error) {
		if err := modelprovider.NotifyAdmission(c); err != nil {
			return nil, "", err
		}
		return []float32{1}, "fixture", nil
	})
	s := NewRecallService(RecallDependencies{Search: f, Provider: embedding, Decisions: p, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: 350 * time.Millisecond}, Logger: logger, DiagnosticProtector: protector})
	zero := 0
	r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 2, TopicLimit: &zero})
	require.NoError(t, e)
	require.Len(t, r.Results, 2)
	require.Equal(t, 1, candidateReads, "only the ordinary initial read should hydrate the extra candidate")
	require.Empty(t, r.Degradations)
	type rankCapture struct {
		parts         []string
		seen          int
		protectedSize int
		digest        string
	}
	captures := map[string]*rankCapture{}
	summaries := 0
	for _, raw := range bytes.Split(output.Bytes(), []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		var record struct {
			Msg           string                            `json:"msg"`
			Capture       string                            `json:"diagnostic_capture_id"`
			ProtectedSize int                               `json:"protected_bytes"`
			Chunk         observability.DiagnosticBodyChunk `json:"payload_chunk"`
			TextCount     *int                              `json:"text_hit_count"`
			VectorCount   *int                              `json:"vector_hit_count"`
			RawVector     json.RawMessage                   `json:"vector"`
		}
		require.NoError(t, json.Unmarshal(raw, &record))
		switch record.Msg {
		case "recall_ranking":
			summaries++
			require.NotNil(t, record.TextCount, "a measured zero must survive the protected logger")
			require.Zero(t, *record.TextCount)
			require.NotNil(t, record.VectorCount, "numeric count is distinct from vector data")
			require.Equal(t, len(hits), *record.VectorCount)
			require.Nil(t, record.RawVector, "retain the ordinary vector retention restriction")
		case "recall_hop_ranking":
			c := record.Chunk
			require.True(t, record.Capture != "" && record.ProtectedSize > 0 && c.State == "captured" && c.Body != "" &&
				c.Count > 0 && c.Count <= modelprovider.MaxProviderDiagnosticBodyBytes/1024+1 && c.Index >= 0 && c.Index < c.Count,
				"protected ranking chunk did not have a complete identity")
			group := captures[record.Capture]
			if group == nil {
				group = &rankCapture{parts: make([]string, c.Count), protectedSize: record.ProtectedSize, digest: c.SHA256}
				captures[record.Capture] = group
			}
			require.True(t, len(group.parts) == c.Count && group.protectedSize == record.ProtectedSize && group.digest == c.SHA256,
				"protected ranking chunks disagreed on body identity")
			require.Empty(t, group.parts[c.Index], "duplicate protected ranking chunk")
			group.parts[c.Index] = c.Body
			group.seen++
		}
	}
	require.Equal(t, 1, summaries)
	finals := 0
	for _, group := range captures {
		require.Equal(t, len(group.parts), group.seen)
		raw := strings.Join(group.parts, "")
		require.Equal(t, group.protectedSize, len(raw))
		require.Equal(t, group.digest, hashHopText(raw))
		var body hopRanking
		require.True(t, json.Unmarshal([]byte(raw), &body) == nil, "reassembled protected ranking was not valid JSON")
		if body.Phase != "final" {
			continue
		}
		finals++
		require.Len(t, body.Items, 2)
		require.Len(t, body.Spaces, 1)
	}
	require.Equal(t, 1, finals)
}

func TestRecallHopOuterCancellationStopsHeldProviderRetry(t *testing.T) {
	sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
	a := hopFixtureActor(sp)
	outer, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx := hopFixtureContext(outer, a, nil)
	f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {hopFixtureHit("Raven Peak")}}}
	attempts := make(chan time.Time, 2)
	p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		for range 2 {
			if e := modelprovider.NotifyAdmission(c); e != nil {
				return modelprovider.DecisionResult{}, e
			}
			d, _ := c.Deadline()
			attempts <- d
		}
		<-c.Done()
		return modelprovider.DecisionResult{}, c.Err()
	})
	s := NewRecallService(RecallDependencies{Search: f, DisableQueryEmbedding: true, Decisions: p, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: 3 * time.Second}})
	type answer struct {
		r   *RecallResult
		err error
	}
	done := make(chan answer, 1)
	zero := 0
	go func() {
		r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 10, TopicLimit: &zero})
		done <- answer{r, e}
	}()
	var deadlines []time.Time
	for range 2 {
		select {
		case d := <-attempts:
			deadlines = append(deadlines, d)
		case a := <-done:
			t.Fatalf("unexpected early completion: %v", a.err)
		case <-outer.Done():
			t.Fatal(outer.Err())
		}
	}
	require.Equal(t, deadlines[0], deadlines[1])
	stop()
	select {
	case a := <-done:
		require.ErrorIs(t, a.err, context.Canceled)
		require.Nil(t, a.r)
	case <-time.After(time.Second):
		t.Fatal("required request did not stop promptly")
	}
}

type hopFenceEmbedding func(context.Context, string) ([]float32, string, error)

func (e hopFenceEmbedding) Embed(c context.Context, q string) ([]float32, string, error) {
	return e(c, q)
}
func (e hopFenceEmbedding) EmbedBatch(context.Context, []string) ([][]float32, string, error) {
	return nil, "", errors.New("unexpected fixture batch")
}
func (hopFenceEmbedding) ModelName() string { return "fixture" }
func (hopFenceEmbedding) Dimensions() int   { return 1 }
func (hopFenceEmbedding) IsAvailable() bool { return true }

func TestDelegatedRecallPreservesRequiredAdmissionFailure(t *testing.T) {
	outage := errors.New("entitlement lookup temporarily unavailable")
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"unavailable", outage, "authorization_unavailable"},
		{"denied", requestctx.ErrRecallReadDenied, "scope_denied"},
	} {
		for _, stage := range []string{"embedding", "hop embedding", "reranking"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				own := hopFixtureSpace(domain.MemorySpacePrivate)
				actor := hopFixtureActor(own)
				actor.KeyRevision, actor.ReadRevision = 1, 2
				actor.OwnerRead = domain.OwnerRead{MembershipID: uuid.New(), Space: hopFixtureSpace(domain.MemorySpacePrivate)}
				var unavailable atomic.Bool
				ctx := hopFixtureContext(t.Context(), actor, func(context.Context) (requestctx.Actor, error) {
					if unavailable.Load() {
						return requestctx.Actor{}, tc.err
					}
					return actor, nil
				})
				f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{own.ID.String(): {hopFixtureHit("Harbor"), hopFixtureHit("Citrine")}}}
				admission := func(c context.Context) error {
					unavailable.Store(true)
					return modelprovider.NotifyAdmission(c)
				}
				embedding := hopFenceEmbedding(func(c context.Context, _ string) ([]float32, string, error) { return nil, "", admission(c) })
				decisions := hopPolicyDecision(func(c context.Context, _ modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
					return modelprovider.DecisionResult{}, admission(c)
				})
				var console bytes.Buffer
				protector := observability.NewCredentialProtector()
				svc := NewRecallService(RecallDependencies{Search: f, Provider: embedding, DisableQueryEmbedding: stage == "reranking", Decisions: decisions, DecisionSettings: hopPolicySettings{rerank: stage == "reranking"}, Hop: HopConfig{ReadEnabled: readHopFixture(stage == "hop embedding")}, Logger: observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console), DiagnosticProtector: protector})
				zero := 0
				result, err := svc.Recall(ctx, RecallRequest{Query: "where", Limit: 1, TopicLimit: &zero})
				require.True(t, unavailable.Load())
				require.Nil(t, result)
				require.ErrorIs(t, err, requestctx.ErrRecallReadRecheck)
				require.ErrorIs(t, err, tc.err)
				require.Equal(t, tc.err == requestctx.ErrRecallReadDenied, errors.Is(err, requestctx.ErrRecallReadDenied))
				if stage != "reranking" {
					require.Empty(t, f.reads)
				}
				require.NotContains(t, console.String(), "recall_hop_finished")
				if stage == "hop embedding" {
					require.Contains(t, console.String(), "recall_hop_failed")
					require.Contains(t, console.String(), tc.reason)
				}
			})
		}
	}
}

func TestRecallHopPostEmbeddingFencePrecedesTargetSearch(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		withdraw, revoke, fail bool
		disp                   string
	}{
		{"retracted after successful embedding", true, false, false, "stale_parent"},
		{"retracted after failed embedding", true, false, true, "stale_parent"},
		{"revoked after failed embedding", false, true, true, "scope_denied"},
		{"backend failure permits lexical search", false, false, true, "search_degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			outer, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			var withdrawn, revoked atomic.Bool
			ctx := hopFixtureContext(outer, a, func(context.Context) (requestctx.Actor, error) {
				if revoked.Load() {
					return requestctx.Actor{}, requestctx.ErrRecallReadDenied
				}
				return a, nil
			})
			parent, target := hopFixtureHit("Harbor"), hopFixtureHit("Citrine")
			f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {parent}}, next: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {target}}, visible: func(id string) bool { return id != parent.EvidenceID || !withdrawn.Load() }}
			entered, release := make(chan struct{}), make(chan struct{})
			embedding := hopFenceEmbedding(func(c context.Context, q string) ([]float32, string, error) {
				if e := modelprovider.NotifyAdmission(c); e != nil {
					return nil, "", e
				}
				if q == "where" {
					return []float32{1}, "fixture", nil
				}
				close(entered)
				select {
				case <-release:
				case <-c.Done():
					return nil, "", c.Err()
				}
				if tc.fail {
					return nil, "", errors.New("fixture embedding backend unavailable")
				}
				return []float32{1}, "fixture", nil
			})
			d := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				if err := modelprovider.NotifyAdmission(c); err != nil {
					return modelprovider.DecisionResult{}, err
				}
				return hopFixtureChoice(r, "Harbor")
			})
			var console bytes.Buffer
			protector := observability.NewCredentialProtector()
			s := NewRecallService(RecallDependencies{Search: f, Provider: embedding, Decisions: d, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true)}, Logger: observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console), DiagnosticProtector: protector})
			type answer struct {
				result *RecallResult
				err    error
			}
			done := make(chan answer, 1)
			zero := 0
			go func() {
				r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 10, TopicLimit: &zero})
				done <- answer{r, e}
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatal("targeted embedding did not start")
			case <-outer.Done():
				t.Fatal("fixture did not reach the targeted embedding wait")
			}
			withdrawn.Store(tc.withdraw)
			revoked.Store(tc.revoke)
			close(release)
			var got answer
			select {
			case got = <-done:
			case <-outer.Done():
				t.Fatal("fixture did not complete")
			}
			wantSearch := !tc.withdraw && !tc.revoke
			targetSearch := 0
			for _, v := range f.reads {
				if v.Query != "where" {
					targetSearch++
					require.Zero(t, len(v.QueryEmbedding), "the failed backend must not send a vector to lexical fallback")
				}
			}
			if wantSearch {
				require.Equal(t, 1, targetSearch)
			} else {
				require.Zero(t, targetSearch)
			}
			if tc.revoke {
				require.True(t, errors.Is(got.err, requestctx.ErrRecallReadDenied), "a withdrawn grant must fail closed")
				require.True(t, got.result == nil, "no result may cross a revoked grant")
			} else {
				require.True(t, got.err == nil, "the retained grant must allow a fresh response")
				require.True(t, slices.ContainsFunc(got.result.Results, func(x RecallResultItem) bool { return x.EvidenceID == target.EvidenceID }) == wantSearch, "targeted evidence eligibility disagrees with the completed lookup")
			}
			checkHopLookupTerminal(t, &console, tc.disp, wantSearch)
		})
	}
}

func checkHopLookupTerminal(t *testing.T, console *bytes.Buffer, disposition string, completed bool) {
	t.Helper()
	count := 0
	for _, raw := range bytes.Split(console.Bytes(), []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		var event struct {
			Msg       string `json:"msg"`
			Dispo     string `json:"disposition"`
			Completed bool   `json:"completed"`
			Lookup    int    `json:"hop_lookup"`
			Attempted int    `json:"attempted_lookups"`
			Lookups   int    `json:"lookups"`
			Query     string `json:"query_sha256"`
			Known     string `json:"known_evidence_sha256"`
		}
		require.True(t, json.Unmarshal(raw, &event) == nil, "invalid protected event encoding")
		if event.Msg == "recall_hop_finished" {
			require.Equal(t, 1, event.Attempted)
			require.True(t, (event.Lookups == 1) == completed, "completed lookup count is inconsistent")
		}
		if event.Msg != "recall_hop_lookup_terminal" {
			continue
		}
		count++
		require.Equal(t, 1, event.Lookup)
		require.True(t, event.Dispo == disposition && event.Completed == completed, "unexpected lookup disposition")
		require.True(t, event.Query == hashHopText("where Harbor") && len(event.Known) == 64, "terminal commitment is missing")
	}
	require.Equal(t, 1, count)
}

func TestRecallHopReselectsStaleOriginalRerankAdmission(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%t", denied), func(t *testing.T) {
			sp := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(sp)
			parent, survivor := hopFixtureHit("Harbor"), hopFixtureHit("Citrine")
			invalidated := false
			ctx := hopFixtureContext(t.Context(), a, func(context.Context) (requestctx.Actor, error) {
				if invalidated && denied {
					return requestctx.Actor{}, requestctx.ErrRecallReadDenied
				}
				return a, nil
			})
			f := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {parent, survivor}}, visible: func(id string) bool { return id != parent.EvidenceID || !invalidated }}
			calls := 0
			p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				calls++
				if r.Workload != "recall_reranking" {
					return modelprovider.DecisionResult{}, errors.New("unexpected assessment")
				}
				invalidated = true
				return modelprovider.DecisionResult{}, modelprovider.NotifyAdmission(c)
			})
			s := NewRecallService(RecallDependencies{Search: f, DisableQueryEmbedding: true, Decisions: p, DecisionSettings: hopPolicySettings{rerank: true}, Hop: HopConfig{ReadEnabled: readHopFixture(true)}})
			zero := 0
			r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 1, TopicLimit: &zero})
			require.Equal(t, 1, calls)
			if denied {
				require.True(t, errors.Is(e, requestctx.ErrRecallReadDenied) && r == nil, "a current rejection must remain required")
				return
			}
			require.True(t, e == nil && r != nil, "stale-but-readable slate did not reselect")
			require.Len(t, r.Results, 1)
			require.True(t, r.Results[0].EvidenceID == survivor.EvidenceID, "fresh ordinary candidate was not retained")
			require.True(t, r.Degradation != nil && r.Degradation.Code == "decision_reranking_stale", "stale scoring degrade was not recorded")
			require.True(t, len(r.DecisionStages) == 0, "stale reranking stage was retained")
		})
	}
}

type hopLineageFixture struct {
	*hopPolicyStore
	seed, peer, independent rc.RecallEvidenceHit
}

func (f *hopLineageFixture) ReadEvidenceBridges(_ context.Context, in rc.RecallEvidenceInput, _ *search.ActiveSearchContract, seeds []string) ([]rc.EvidenceBridge, error) {
	if in.Query == f.q || !slices.Contains(seeds, f.seed.EvidenceID) {
		return nil, nil
	}
	path := rc.EvidenceBridge{SeedID: f.seed.EvidenceID, EvidenceID: f.peer.EvidenceID, Term: "Citrine", Fanout: 2}
	independent := path
	independent.EvidenceID = f.independent.EvidenceID
	return []rc.EvidenceBridge{path, independent}, nil
}
func (f *hopLineageFixture) HydrateEvidence(ctx context.Context, in rc.RecallEvidenceInput, c *search.ActiveSearchContract, ids []string) (map[string]rc.RecallEvidenceHit, error) {
	got, e := f.hopPolicyStore.HydrateEvidence(ctx, in, c, ids)
	if e == nil && slices.Contains(ids, f.peer.EvidenceID) {
		got[f.peer.EvidenceID] = f.peer
	}
	return got, e
}

func (f *hopLineageFixture) LoadRecallConflicts(_ context.Context, in rc.RecallEvidenceInput, selected []rc.RecallEvidenceHit) (*rc.RecallConflicts, error) {
	out := &rc.RecallConflicts{}
	if slices.ContainsFunc(selected, func(hit rc.RecallEvidenceHit) bool { return hit.EvidenceID == f.independent.EvidenceID }) {
		out.Evidence = []rc.EvidenceConflictCaseRecord{{TeamID: in.TeamID, ConflictID: uuid.NewString(), Status: "open", Kind: "evidence_conflict",
			Positions: []rc.EvidenceConflictPositionRecord{{CanonicalEvidenceID: f.independent.EvidenceID}, {CanonicalEvidenceID: f.peer.EvidenceID}}}}
	}
	return out, nil
}

func TestRecallHopDropsExpandedPeerButRetainsIndependentDiscovery(t *testing.T) {
	sp := hopFixtureSpace(domain.MemorySpacePrivate)
	ctx := hopFixtureContext(t.Context(), hopFixtureActor(sp), nil)
	root, seed := hopFixtureHit("Harbor"), hopFixtureHit("Citrine")
	peer, independent := hopFixtureHit("Dependent Pearl"), hopFixtureHit("Independent Pearl")
	withdrawn := false
	f := &hopLineageFixture{hopPolicyStore: &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {root}}, next: map[string][]rc.RecallEvidenceHit{sp.ID.String(): {seed, hopFixtureHit("Ame"), hopFixtureHit("Bea"), hopFixtureHit("Cid"), hopFixtureHit("Dae"), independent}}, visible: func(id string) bool { return id != seed.EvidenceID || !withdrawn }}, seed: seed, peer: peer, independent: independent}
	calls := 0
	foundPeer := false
	p := hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
		if e := modelprovider.NotifyAdmission(c); e != nil {
			return modelprovider.DecisionResult{}, e
		}
		calls++
		if calls == 1 {
			return hopFixtureChoice(r, "Harbor")
		}
		wire, ok := r.Groups[0].Input.(assessmentPacket)
		packet := reconstructPacket(wire)
		if !ok {
			return modelprovider.DecisionResult{}, errors.New("unexpected typed assessment")
		}
		foundPeer = slices.ContainsFunc(packet.Items, func(x hopItem) bool { return x.EvidenceID == peer.EvidenceID })
		withdrawn = true
		return hopFixtureChoice(r, "")
	})
	s := NewRecallService(RecallDependencies{Search: f, DisableQueryEmbedding: true, ExpansionEnabled: true, Decisions: p, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true)}})
	zero := 0
	r, e := s.Recall(ctx, RecallRequest{Query: "where", Limit: 10, TopicLimit: &zero})
	require.True(t, e == nil && r != nil, "lineage fixture did not complete")
	require.Equal(t, 2, calls)
	require.True(t, foundPeer, "the live private seed must first admit its peer")
	has := func(id string) bool {
		return slices.ContainsFunc(r.Results, func(x RecallResultItem) bool { return x.EvidenceID == id })
	}
	require.True(t, !has(seed.EvidenceID) && !has(peer.EvidenceID) && has(independent.EvidenceID) && has(root.EvidenceID), "fresh selection did not distinguish peer-only and ordinary evidence")
	require.Zero(t, len(r.Conflicts), "lost peer evidence may not reappear as an opposing citation")
}

func TestRecallHopOptionalAssessmentSharesParentDeadline(t *testing.T) {
	outer, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	budget, end := hopDeadline(outer, time.Minute)
	defer end()
	shared, _ := budget.Deadline()
	request, _ := outer.Deadline()
	require.Equal(t, request, shared)
	for _, limit := range []time.Duration{0, 2 * time.Minute, 250 * time.Millisecond} {
		start := time.Now()
		c, stop := hopDeadline(t.Context(), limit)
		deadline, _ := c.Deadline()
		expect := time.Minute
		if limit == 250*time.Millisecond {
			expect = limit
		}
		require.WithinDuration(t, start.Add(expect), deadline, 100*time.Millisecond)
		for round := 1; round <= 2; round++ {
			action := (&hopAdmission{}).in(context.WithValue(c, hopTraceKey{}, hopTrace{round: round}), func(inner context.Context) error {
				actual, _ := inner.Deadline()
				require.Equal(t, deadline, actual)
				return nil
			})
			for range 3 {
				require.NoError(t, modelprovider.NotifyAdmission(action))
			}
		}
		stop()
		require.ErrorIs(t, c.Err(), context.Canceled)
	}
}

func readHopFixture(enabled bool) func(context.Context) (bool, error) {
	return func(context.Context) (bool, error) { return enabled, nil }
}
func TestRecallHopLoggingPreservesLookupAndRequiredHydration(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	id := space.ID.String()
	actor := hopFixtureActor(space)
	base := []rc.RecallEvidenceHit{hopFixtureHit("Citrine"), hopFixtureHit("Raven Peak"), hopFixtureHit("Additional candidate only")}
	next := hopFixtureHit("North Shore")
	required := errors.New("required final hydration failed")
	for _, fail := range []bool{false, true} {
		var reference *RecallResult
		var reads int
		for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
			outer, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			deadline, _ := outer.Deadline()
			store := &hopPolicyStore{q: "where", base: map[string][]rc.RecallEvidenceHit{id: base}, next: map[string][]rc.RecallEvidenceHit{id: {next}}}
			hydrations, extra := 0, 0
			store.probe = func(ctx context.Context, ids []string) error {
				hydrations++
				if slices.Contains(ids, base[2].EvidenceID) {
					extra++
				}
				if d, _ := ctx.Deadline(); fail && d.Equal(deadline) && slices.Contains(ids, next.EvidenceID) {
					return required
				}
				return nil
			}
			assess := hopPolicyDecision(func(ctx context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
				if err := modelprovider.NotifyAdmission(ctx); err != nil {
					return modelprovider.DecisionResult{}, err
				}
				if len(store.reads) == 1 {
					return hopFixtureChoice(request, "Citrine")
				}
				return hopFixtureChoice(request, "")
			})
			var output bytes.Buffer
			protector := observability.NewCredentialProtector()
			logger := observability.NewConsoleWithProtector(level, protector, &output)
			service := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true, Decisions: assess, DecisionSettings: hopPolicySettings{}, Hop: HopConfig{ReadEnabled: readHopFixture(true), Timeout: time.Second}, Logger: logger, DiagnosticProtector: protector})
			zero := 0
			result, err := service.Recall(hopFixtureContext(outer, actor, nil), RecallRequest{Query: "where", Limit: 2, TopicLimit: &zero})
			cancel()
			require.Len(t, store.reads, 2)
			require.Equal(t, "where Citrine", store.reads[1].Query)
			require.Equal(t, 1, extra)
			require.Equal(t, level == slog.LevelDebug, strings.Contains(output.String(), "recall_hop_ranking"))
			if fail {
				require.ErrorIs(t, err, required)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Len(t, result.Results, 2)
				require.Empty(t, result.Degradations)
			}
			if level == slog.LevelInfo {
				reference, reads = result, hydrations
			} else {
				require.Equal(t, reads, hydrations)
				if !fail {
					require.Equal(t, reference.Results, result.Results)
					require.Equal(t, reference.Degradations, result.Degradations)
					require.Equal(t, reference.SearchStates, result.SearchStates)
				}
			}
		}
	}
}
