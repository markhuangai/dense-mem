//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recall "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

type hopPGSettings struct{ rerank bool }

func (s hopPGSettings) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "pg-fixture-v1", Effective: domain.DecisionTasks{RecallReranking: s.rerank}, LastVerifiedAt: time.Now().UTC(), Provider: domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "fixture", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000}}, nil
}

type hopPGProvider struct {
	name       string
	waitRound  int
	secondClue bool
	packets    []string
	calls      int
	admitted   chan struct{}
	release    chan struct{}
}

func (p *hopPGProvider) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if req.Workload != "recall_evidence_assessment" || len(req.Groups) != 1 || len(req.Groups[0].Questions) != 1 {
		return modelprovider.DecisionResult{}, errors.New("unexpected assessment work")
	}
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return modelprovider.DecisionResult{}, err
	}
	p.calls++
	group := req.Groups[0]
	q := group.Questions[0]
	buf, err := json.Marshal(group.Input)
	if err != nil {
		return modelprovider.DecisionResult{}, err
	}
	p.packets = append(p.packets, string(buf))
	var packet struct {
		Items []struct{ Clues []struct{ ID, Text string } }
	}
	if err = json.Unmarshal(buf, &packet); err != nil {
		return modelprovider.DecisionResult{}, err
	}
	chosen := "sufficient"
	if p.calls == 1 {
		for _, item := range packet.Items {
			for _, c := range item.Clues {
				if c.Text == p.name {
					chosen = c.ID
					break
				}
			}
		}
		if chosen == "sufficient" {
			return modelprovider.DecisionResult{}, fmt.Errorf("fixture clue was absent from the real allowlist")
		}
	}
	if p.calls == 2 && p.secondClue {
		for _, item := range packet.Items {
			for _, c := range item.Clues {
				if strings.Contains(c.Text, "Blue Raven") {
					chosen = c.ID
					break
				}
			}
		}
		if chosen == "sufficient" {
			return modelprovider.DecisionResult{}, errors.New("second grounded clue is missing")
		}
	}
	if p.calls == p.waitRound {
		close(p.admitted)
		select {
		case <-p.release:
		case <-ctx.Done():
			return modelprovider.DecisionResult{}, ctx.Err()
		}
	}
	dist := map[string]float64{}
	for _, o := range q.Choices {
		dist[o.Value] = 0
	}
	if _, ok := dist[chosen]; !ok {
		return modelprovider.DecisionResult{}, errors.New("fixture chose unsupported label")
	}
	dist[chosen] = 1
	confidence := 1.0
	return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{q.Name: {Type: modelprovider.DecisionChoice, Choice: chosen, Probabilities: dist, Confidence: &confidence}}}, nil
}

// Searchable decoys share the qualifying exact span, full-text terms, and
// metadata. Only the authorized space differs, so leakage cannot hide behind lexical mismatch.
func seedHopDecoys(t *testing.T, f *recallOntologyFixture) []string {
	t.Helper()
	foreign := createLedgerTeam(t, f.admin, f.rls, "other hop team")
	owner := createLedgerProfile(t, f.admin, f.rls, foreign, "other reader")
	reader := access.NewCredentialRepository(f.admin, f.rls, nil)
	c, e := reader.GetByIDForTeam(context.Background(), uuid.MustParse(foreign), uuid.MustParse(owner))
	require.True(t, e == nil, "fixture operation failed")
	var ids []string
	for _, v := range []struct {
		c     *domain.Credential
		space uuid.UUID
		gen   int64
		kind  string
		label string
	}{{f.credentials[1], f.credentials[1].MemorySpaceID, f.credentials[1].MemorySpaceGeneration, "private", "private fixture phrase"}, {c, c.TeamSharedSpaceID, c.TeamSharedSpaceGeneration, "team_shared", "foreign fixture phrase"}} {
		text := "citrine project Arin Tan " + v.label
		ctx := inventoryCredentialContext(t.Context(), v.c, []string{"read", "write"})
		in, e := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: v.c.TeamID.String(), OwnerProfileID: v.c.OwnerID.String(), SpaceID: v.space.String(), SpaceGeneration: v.gen, IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(text), Evidence: []knowledge.EvidenceInput{{FragmentID: uuid.NewString(), Content: text, ForceInsert: true, SourceType: "document", Metadata: map[string]any{"cohort": "hop"}}}})
		require.True(t, e == nil, "fixture operation failed")
		id := in.Evidence[0].FragmentID
		_, e = f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: v.c.TeamID.String(), OwnerProfileID: v.c.OwnerID.String(), SpaceID: v.space.String(), SpaceKind: v.kind, SpaceGeneration: v.gen, SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: text})
		require.True(t, e == nil, "fixture operation failed")
		// The case needs searchable decoys, not vector work. Positive controls
		// prove that each exact same-query row is visible to its actual reader.
		for _, q := range []string{"citrine project", "citrine project Arin Tan"} {
			got, e := f.search.RecallEvidence(ctx, RecallEvidenceInput{TeamID: v.c.TeamID.String(), SpaceID: v.space.String(), SpaceKind: v.kind, Query: q, Limit: 10, MetadataFilter: map[string]string{"cohort": "hop"}})
			require.True(t, e == nil, "fixture operation failed")
			require.Equal(t, 1, len(got.Results))
			require.True(t, id == got.Results[0].EvidenceID, "returned evidence identity mismatch")
		}
		ids = append(ids, id)
	}
	return ids
}

type heldInitialReranker struct {
	prefer            string
	fail              bool
	calls             int
	admitted, release chan struct{}
}

func (p *heldInitialReranker) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	p.calls++
	if req.Workload != "recall_reranking" || p.calls != 1 {
		return modelprovider.DecisionResult{}, errors.New("unexpected provider call")
	}
	if e := modelprovider.NotifyAdmission(ctx); e != nil {
		return modelprovider.DecisionResult{}, e
	}
	if !slices.ContainsFunc(req.Groups, func(g modelprovider.DecisionGroup) bool { return g.Reference == p.prefer }) {
		return modelprovider.DecisionResult{}, errors.New("required initial reranking fixture candidate missing")
	}
	close(p.admitted)
	select {
	case <-p.release:
	case <-ctx.Done():
		return modelprovider.DecisionResult{}, ctx.Err()
	}
	if p.fail {
		return modelprovider.DecisionResult{}, errors.New("controlled initial reranker unavailability")
	}
	out := modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{}}
	for _, g := range req.Groups {
		q := g.Questions[0]
		winner := 0
		if g.Reference == p.prefer {
			winner = len(q.Levels) - 1
		}
		probabilities := map[string]float64{}
		for i := range q.Levels {
			probabilities[strconv.Itoa(i)] = 0
		}
		probabilities[strconv.Itoa(winner)] = 1
		score, confidence := float64(winner), 1.0
		out.Answers[q.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionScore, Score: &score, Confidence: &confidence, Probabilities: probabilities}
	}
	return out, nil
}

func verifiedHopPostgresReader(t *testing.T, f *recallOntologyFixture) context.Context {
	t.Helper()
	ctx := requestctx.WithAuthenticationVerified(f.actor(2, "member"))
	actor, ok := requestctx.ActorFromContext(ctx)
	require.True(t, ok)
	repo := access.NewCredentialRepository(f.app, f.rls, nil)
	return requestctx.WithRecallReadAuthority(ctx, func(c context.Context) (requestctx.Actor, error) {
		v, e := repo.GetByIDForTeam(c, actor.TeamID, *actor.CredentialID)
		if e != nil {
			return requestctx.Actor{}, e
		}
		if v == nil || v.RevokedAt != nil {
			return requestctx.Actor{}, requestctx.ErrRecallReadDenied
		}
		return requestctx.Actor{TeamID: v.TeamID, OwnerID: v.OwnerID, IdentityID: v.ActorIdentityID, MembershipID: v.MembershipID, CredentialID: &v.ID, KeyRevision: v.KeyRevision, ReadRevision: v.ReadRevision, AuthMethod: "api_key", Grants: v.EffectiveMemoryGrants, AllowedSpaces: []domain.MemorySpaceAccess{{ID: v.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared, Generation: v.TeamSharedSpaceGeneration}}}, nil
	})
}

func TestRecallHopRevalidatesSkippedInitialRerank(t *testing.T) {
	for _, mode := range []string{"limit_one", "initial_degraded", "historical_conflict"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallOntologyFixture(t)
			zero := 0
			req := recall.RecallRequest{Query: "citrine", Limit: 1, TopicLimit: &zero}
			var survivor, withdrawn, preference string
			if mode == "historical_conflict" {
				req.Query = "approved"
				submitted := citedEvidenceRememberInput(f.team, f.owners[0], "historical-hop", "Alice approved the change.", "Alice rejected the change.", f.space, f.generation)
				commitCitedEvidenceFixture(t, f.actor(0, "member"), f.knowledge, submitted)
				survivor, withdrawn = submitted.Evidence[0].FragmentID, submitted.Evidence[1].FragmentID
				knownAt := serverBoundary(t, f.admin)
				req.KnownAt = &knownAt
				preference = survivor
			} else {
				withdrawn = f.evidence(t, 0, "citrine citrine strong score", nil).ID
				survivor = f.evidence(t, 0, "citrine remaining passage", nil).ID
				preference = withdrawn
				if mode == "initial_degraded" {
					req.Limit = 10
				}
			}
			ctx, stop := context.WithTimeout(verifiedHopPostgresReader(t, f), 30*time.Second)
			defer stop()
			provider := &heldInitialReranker{prefer: preference, fail: mode == "initial_degraded", admitted: make(chan struct{}), release: make(chan struct{})}
			svc := recall.NewRecallService(recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true, Decisions: provider, DecisionSettings: hopPGSettings{rerank: true}, Hop: recall.HopConfig{ReadEnabled: enabledHopFixture}})
			type response struct {
				r   *recall.RecallResult
				err error
			}
			done := make(chan response, 1)
			go func() { r, e := svc.Recall(ctx, req); done <- response{r, e} }()
			select {
			case <-provider.admitted:
			case <-done:
				t.Fatal("did not reach held original reranker")
			case <-ctx.Done():
				t.Fatal("fixture wait expired")
			}
			pool, e := f.app.DB()
			require.True(t, e == nil, "fixture operation failed")
			require.Zero(t, pool.Stats().InUse)
			_, e = f.knowledge.RetractEvidence(f.actor(0, "member"), RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{withdrawn}, Reason: "fixture withdrawal during original rerank", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(withdrawn)})
			require.True(t, e == nil, "fixture operation failed")
			if mode == "historical_conflict" {
				prior, e := f.search.RecallEvidence(ctx, RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: req.Query, Limit: 1, KnownAt: req.KnownAt})
				require.True(t, e == nil, "fixture operation failed")
				require.Equal(t, 1, len(prior.EvidenceConflicts), "ordinary point-in-time conflict remains available")
			}
			close(provider.release)
			select {
			case got := <-done:
				require.True(t, got.err == nil, "fixture operation failed")
				require.NotNil(t, got.r)
				require.Equal(t, 1, len(got.r.Results))
				require.True(t, survivor == got.r.Results[0].EvidenceID, "returned evidence identity mismatch")
				require.Equal(t, 1, got.r.Results[0].Rank)
				require.Zero(t, len(got.r.Conflicts))
				require.Zero(t, len(got.r.DecisionStages))
				refs := recall.SelectionRefs(got.r)
				require.Equal(t, 1, len(refs))
				require.True(t, survivor == refs[0].ID, "returned evidence identity mismatch")
				require.Equal(t, 1, provider.calls)
				if mode == "initial_degraded" {
					require.NotNil(t, got.r.Degradation)
					require.Equal(t, "decision_reranking_stale", got.r.Degradation.Code)
				}
			case <-ctx.Done():
				t.Fatal("fixture wait expired")
			}
		})
	}
}

func TestRecallHopAuthorizationAndFreshness(t *testing.T) {
	t.Run("direct_topic_membership_removed_during_assessment", testHopDirectTopicRemovalDuringAssessment)
	for _, mode := range []string{"recover_in_full_ten", "two_completed_lookups", "known_and_filtered", "known_at_lookup", "known_at_revoked", "parent_retracted_during_second_assessment", "grant_revoked_during_assessment", "generation_changed_during_assessment"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallOntologyFixture(t)
			ctx := requestctx.WithAuthenticationVerified(f.actor(2, "member"))
			actor, _ := requestctx.ActorFromContext(ctx)
			repo := access.NewCredentialRepository(f.app, f.rls, nil)
			ctx = requestctx.WithRecallReadAuthority(ctx, func(c context.Context) (requestctx.Actor, error) {
				v, e := repo.GetByIDForTeam(c, actor.TeamID, *actor.CredentialID)
				if e != nil {
					return requestctx.Actor{}, e
				}
				if v == nil || v.RevokedAt != nil {
					return requestctx.Actor{}, requestctx.ErrRecallReadDenied
				}
				return requestctx.Actor{TeamID: v.TeamID, OwnerID: v.OwnerID, IdentityID: v.ActorIdentityID, MembershipID: v.MembershipID, CredentialID: &v.ID, KeyRevision: v.KeyRevision, ReadRevision: v.ReadRevision, AuthMethod: "api_key", Grants: v.EffectiveMemoryGrants, AllowedSpaces: []domain.MemorySpaceAccess{{ID: v.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared, Generation: v.TeamSharedSpaceGeneration}}}, nil
			})
			actual, ok := requestctx.ActorFromContext(ctx)
			require.True(t, ok)
			require.True(t, requestctx.RecheckRecallRead(ctx, actual.AllowedSpaces[0]) == nil, "fixture reader is not authorized")
			hidden := seedHopDecoys(t, f)
			m := map[string]any{"cohort": "hop"}
			p := f.evidence(t, 0, "citrine project citrine project citrine project Arin Tan", m)
			target := f.evidence(t, 1, "Arin Tan represents Blue Raven.", m)
			var secondTarget string
			if mode == "two_completed_lookups" {
				secondTarget = f.evidence(t, 1, "Blue Raven was founded in Parma.", m).ID
			}
			other := f.evidence(t, 1, "Arin Tan has an office in another city.", map[string]any{"cohort": "namesake"})
			for i := range 9 {
				f.evidence(t, 0, fmt.Sprintf("citrine project note %d", i), m)
			}
			zero := 0
			req := recall.RecallRequest{Query: "citrine project", Limit: 10, TopicLimit: &zero, MetadataFilter: map[string]string{"cohort": "hop"}}
			if mode == "known_at_lookup" || mode == "known_at_revoked" {
				cutoff := serverBoundary(t, f.admin)
				req.KnownAt = &cutoff
				hidden = append(hidden, f.evidence(t, 1, "Arin Tan represents the newer agency.", m).ID)
			}
			revoked := mode == "grant_revoked_during_assessment" || mode == "known_at_revoked"
			if mode == "known_and_filtered" {
				req.KnownEvidenceIDs = []string{target.ID}
			}
			provider := &hopPGProvider{name: "Arin Tan", secondClue: mode == "two_completed_lookups", admitted: make(chan struct{}), release: make(chan struct{})}
			if mode == "parent_retracted_during_second_assessment" {
				provider.waitRound = 2
			} else if revoked || mode == "generation_changed_during_assessment" {
				provider.waitRound = 1
			}
			deps := recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true, Decisions: provider, DecisionSettings: hopPGSettings{}}
			base, err := recall.NewRecallService(deps).Recall(ctx, req)
			require.True(t, err == nil, "fixture operation failed")
			require.Equal(t, 10, len(base.Results))
			require.Zero(t, provider.calls)
			ids := func(r *recall.RecallResult) []string {
				var ids []string
				for _, h := range r.Results {
					ids = append(ids, h.EvidenceID)
				}
				return ids
			}
			require.True(t, slices.Contains(ids(base), p.ID), "evidence membership disagrees with the fixture expectation")
			require.False(t, slices.Contains(ids(base), target.ID), "evidence membership disagrees with the fixture expectation")
			require.False(t, slices.Contains(ids(base), other.ID), "evidence membership disagrees with the fixture expectation")
			var console bytes.Buffer
			protector := observability.NewCredentialProtector("fixture-protected-credential")
			deps.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console)
			deps.DiagnosticProtector = protector
			deps.Hop = recall.HopConfig{ReadEnabled: enabledHopFixture, Timeout: 30 * time.Second}
			type answer struct {
				result *recall.RecallResult
				err    error
			}
			ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			done := make(chan answer, 1)
			go func() { r, e := recall.NewRecallService(deps).Recall(ctx, req); done <- answer{r, e} }()
			if provider.waitRound > 0 {
				released := false
				defer func() {
					if !released {
						close(provider.release)
					}
				}()
				select {
				case <-provider.admitted:
				case <-done:
					t.Fatal("did not reach the delayed assessment")
				case <-ctx.Done():
					t.Fatal("fixture wait expired")
				}
				appSQL, e := f.app.DB()
				require.True(t, e == nil, "fixture operation failed")
				require.Zero(t, appSQL.Stats().InUse, "the request must not retain a PostgreSQL connection during provider work")
				if mode == "parent_retracted_during_second_assessment" {
					_, e = f.knowledge.RetractEvidence(f.actor(0, "member"), RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{p.ID}, Reason: "fixture source withdrawn", IdempotencyKey: uuid.NewString(), RequestHash: "sha256:fixture-hop-retraction"})
					require.True(t, e == nil, "fixture operation failed")
				} else if mode == "generation_changed_during_assessment" {
					require.True(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
						return tx.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE id=?::uuid", f.space).Error
					}) == nil, "could not change fixture generation")
				} else {
					n, e := access.NewCredentialRepository(f.admin, f.rls, nil).RevokeForTeam(context.Background(), actor.TeamID, *actor.CredentialID)
					require.True(t, e == nil, "fixture operation failed")
					require.EqualValues(t, 1, n)
				}
				close(provider.release)
				released = true
			}
			var got answer
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal("fixture wait expired")
			}
			log := console.String()
			packets := strings.Join(provider.packets, "\n")
			for _, id := range hidden {
				require.False(t, strings.Contains(packets, id), "protected assertion failed without rendering the captured material")
				require.False(t, strings.Contains(log, id), "protected assertion failed without rendering the captured material")
			}
			for _, restricted := range []string{"private fixture phrase", "foreign fixture phrase", "fixture-protected-credential"} {
				require.False(t, strings.Contains(log, restricted), "protected assertion failed without rendering the captured material")
				require.False(t, strings.Contains(packets, restricted), "protected assertion failed without rendering the captured material")
			}
			if revoked || mode == "generation_changed_during_assessment" {
				require.True(t, errors.Is(got.err, requestctx.ErrRecallReadRecheck), "withdrawn grant did not fail closed")
				require.True(t, got.result == nil, "revoked read returned data")
				require.True(t, strings.Contains(log, "recall_hop_failed"), "expected protected lifecycle event missing")
				require.False(t, strings.Contains(log, "recall_hop_finished"), "protected assertion failed without rendering the captured material")
				return
			}
			require.True(t, got.err == nil, "fixture operation failed")
			require.NotNil(t, got.result)
			actualIDs := ids(got.result)
			require.False(t, slices.Contains(actualIDs, other.ID), "evidence membership disagrees with the fixture expectation")
			for _, id := range hidden {
				require.False(t, slices.Contains(actualIDs, id), "evidence membership disagrees with the fixture expectation")
			}
			require.True(t, strings.Contains(log, "recall_hop_finished"), "expected protected lifecycle event missing")
			require.False(t, strings.Contains(log, "recall_hop_failed"), "protected assertion failed without rendering the captured material")
			if mode == "parent_retracted_during_second_assessment" {
				require.True(t, strings.Contains(log, "recall_hop_discarded"), "expected protected lifecycle event missing")
				require.True(t, strings.Contains(log, "lineage_no_longer_eligible"), "expected protected lifecycle event missing")
				require.False(t, slices.Contains(actualIDs, p.ID), "evidence membership disagrees with the fixture expectation")
				require.False(t, slices.Contains(actualIDs, target.ID), "evidence membership disagrees with the fixture expectation")
				require.Zero(t, len(got.result.DecisionStages))
				for _, ref := range recall.SelectionRefs(got.result) {
					require.True(t, slices.Contains(actualIDs, ref.ID))
				}
				return
			}
			if mode == "known_and_filtered" {
				require.False(t, slices.Contains(actualIDs, target.ID), "evidence membership disagrees with the fixture expectation")
				return
			}
			if mode == "two_completed_lookups" {
				require.True(t, slices.Contains(actualIDs, secondTarget), "evidence membership disagrees with the fixture expectation")
				require.True(t, strings.Contains(log, "exhausted"), "expected protected lifecycle event missing")
			}
			require.Equal(t, 10, len(got.result.Results))
			require.True(t, base.Results[0].EvidenceID == got.result.Results[0].EvidenceID, "returned evidence identity mismatch")
			require.True(t, slices.Contains(actualIDs, target.ID), "evidence membership disagrees with the fixture expectation")
			require.Equal(t, 2, provider.calls)
			require.Zero(t, len(got.result.Degradations))
		})
	}
}

func testHopDirectTopicRemovalDuringAssessment(t *testing.T) {
	f := newRecallOntologyFixture(t)
	const oldText, liveText = "North houses Citrine.", "South houses Citrine."
	submitted := citedEvidenceRememberInput(f.team, f.owners[0], "held-topic-conflict", oldText, liveText, f.space, f.generation)
	commitCitedEvidenceFixture(t, f.actor(0, "member"), f.knowledge, submitted)
	removed, survivor := submitted.Evidence[0].FragmentID, submitted.Evidence[1].FragmentID
	definition := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "office", Label: "Office"}}
	assign := func(id string) topic.Record {
		return f.assignment(t, definition.ID, topic.SourceHandle{Kind: topic.EvidenceSource, ID: id, Version: 1})
	}
	membership := assign(removed)
	f.publication(t, definition, membership, assign(survivor))
	current, err := f.topicStore.GetRecord(f.actor(0, "manager"), f.team, membership.ID, 0)
	require.True(t, err == nil && current.Current, "fixture membership was not published")
	ctx, cancel := context.WithTimeout(verifiedHopPostgresReader(t, f), 45*time.Second)
	defer cancel()
	zero := 0
	req := recall.RecallRequest{Query: "citrine", Limit: 10, TopicLimit: &zero, TopicIDs: []string{definition.ID}}
	deps := recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true, TopicMaintenanceConfig: evidenceOnlyTopicConfig(true)}
	off := recall.NewRecallService(deps)
	ordinary := func(q recall.RecallRequest, want ...string) {
		t.Helper()
		r, err := off.Recall(ctx, q)
		require.True(t, err == nil && r != nil && len(r.Results) == len(want), "ordinary selection did not reflect current qualification")
		for _, id := range want {
			require.True(t, slices.ContainsFunc(r.Results, func(hit recall.RecallResultItem) bool { return hit.EvidenceID == id }), "ordinary qualification control missing")
		}
		require.True(t, len(r.Conflicts) == 1 && len(r.Conflicts[0].Positions) == 2, "expected the complete authorized conflict")
		for id, quote := range map[string]string{removed: "North", survivor: "South"} {
			require.True(t, slices.ContainsFunc(r.Conflicts[0].Positions, func(p recall.RecallConflictPosition) bool {
				return p.EvidenceID == id && p.Quote == quote
			}), "expected authorized conflict position and quote")
		}
	}
	ordinary(req, removed, survivor)
	p := &hopPGProvider{name: "North", waitRound: 1, admitted: make(chan struct{}), release: make(chan struct{})}
	deps.Hop, deps.Decisions, deps.DecisionSettings = recall.HopConfig{ReadEnabled: enabledHopFixture, Timeout: 30 * time.Second}, p, hopPGSettings{}
	svc := recall.NewRecallService(deps)
	type answer struct {
		r   *recall.RecallResult
		err error
	}
	done, stopped := make(chan answer, 1), make(chan struct{})
	go func() {
		defer close(stopped)
		r, e := svc.Recall(ctx, req)
		done <- answer{r, e}
	}()
	defer func() { cancel(); <-stopped }()
	select {
	case <-p.admitted:
	case <-done:
		t.Fatal("did not reach the held assessment")
	case <-ctx.Done():
		t.Fatal("fixture assessment wait expired")
	}
	require.True(t, len(p.packets) == 1 && strings.Contains(p.packets[0], removed) && strings.Contains(p.packets[0], survivor), "both ranked occurrences must reach the held assessment")
	pool, err := f.app.DB()
	require.True(t, err == nil, "fixture pool unavailable")
	require.Zero(t, pool.Stats().InUse, "the held assessor must not retain a PostgreSQL connection")
	current.Retired = true
	f.publication(t, current.Record)
	close(p.release)
	var got answer
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("fixture Recall did not finish")
	}
	require.True(t, got.err == nil && got.r != nil, "retaining the read grant must preserve the qualified result")
	require.True(t, len(got.r.Results) == 1 && got.r.Results[0].EvidenceID == survivor && got.r.Results[0].Context == liveText, "only the still-qualified occurrence should remain")
	require.Zero(t, len(got.r.Results[0].EquivalentEvidenceIDs))
	require.Zero(t, len(got.r.Conflicts), "a stale position must suppress its whole conflict even when the other side still ranks")
	require.Zero(t, len(got.r.DecisionStages))
	require.Zero(t, len(got.r.Degradations))
	refs := recall.SelectionRefs(got.r)
	require.True(t, len(refs) == 1 && refs[0].ID == survivor && refs[0].EquivalentTo == "", "diagnostic selection included nonfinal evidence")

	unfiltered := req
	unfiltered.TopicIDs = nil
	ordinary(unfiltered, removed, survivor)
	ordinary(req, survivor)
	// In a fresh request the opponent was never used as qualified Evidence.
	// Its authorized conflict context must remain available through the survivor.
	freshReq := req
	freshReq.Limit = 1
	fresh, err := svc.Recall(ctx, freshReq)
	require.True(t, err == nil && fresh != nil && len(fresh.Results) == 1 && fresh.Results[0].EvidenceID == survivor, "expected the qualified survivor on a fresh read")
	require.True(t, len(fresh.Conflicts) == 1 && slices.ContainsFunc(fresh.Conflicts[0].Positions, func(pos recall.RecallConflictPosition) bool {
		return pos.EvidenceID == removed && pos.Quote == "North"
	}), "never-ranked authorized conflict context should not be blacklisted")
	require.Equal(t, 1, p.calls)
}

// A synthetic settings reader, not a production startup flag.
func enabledHopFixture(context.Context) (bool, error) { return true, nil }
