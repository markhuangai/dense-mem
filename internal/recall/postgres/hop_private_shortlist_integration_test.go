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
	"sync/atomic"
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
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// Fail exactly the rehydrating statement after the controlled provider wait,
// inside the established PostgreSQL snapshot. All ordinary search, admission,
// original branch reselection and scope checks still use the real repository.
type hopShortlistFaultStore struct {
	*Store
	space, target string
	armed         atomic.Bool
	statements    atomic.Int32
}
type hopFaultSnapshot struct {
	*Store
	parent *hopShortlistFaultStore
}

func (f *hopShortlistFaultStore) WithEvidenceSnapshot(ctx context.Context, team string, read func(rc.SearchRepository) error) error {
	return f.Store.WithEvidenceSnapshot(ctx, team, func(repo rc.SearchRepository) error {
		bound, ok := repo.(*Store)
		if !ok || bound.snapshot == nil {
			return errors.New("fixture did not enter the required PostgreSQL snapshot")
		}
		return read(&hopFaultSnapshot{Store: bound, parent: f})
	})
}
func (f *hopFaultSnapshot) HydrateEvidence(ctx context.Context, in RecallEvidenceInput, contract *ActiveSearchContract, ids []string) (map[string]RecallEvidenceHit, error) {
	if f.parent.armed.Load() && in.SpaceID == f.parent.space && in.Query == "citrine project Arin Tan" && slices.Contains(ids, f.parent.target) {
		f.parent.statements.Add(1)
		err := f.snapshot.WithContext(ctx).Exec("SELECT 1 / 0").Error
		if err == nil {
			return nil, errors.New("fixture did not receive a PostgreSQL statement error")
		}
		return nil, err
	}
	return f.Store.HydrateEvidence(ctx, in, contract, ids)
}

type hopShortlistWaitProbe struct {
	target               string
	admitted, release    chan struct{}
	assessments, reranks int
}

func (p *hopShortlistWaitProbe) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if e := modelprovider.NotifyAdmission(ctx); e != nil {
		return modelprovider.DecisionResult{}, e
	}
	switch req.Workload {
	case "recall_reranking":
		p.reranks++
		if slices.ContainsFunc(req.Groups, func(g modelprovider.DecisionGroup) bool { return g.Reference == p.target }) {
			close(p.admitted)
			select {
			case <-p.release:
			case <-ctx.Done():
				return modelprovider.DecisionResult{}, ctx.Err()
			}
		}
		out := modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{}}
		for _, g := range req.Groups {
			q := g.Questions[0]
			dist := map[string]float64{}
			for i := range q.Levels {
				dist[strconv.Itoa(i)] = 0
			}
			dist["0"] = 1
			zero, confidence := 0.0, 1.0
			out.Answers[q.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionScore, Score: &zero, Probabilities: dist, Confidence: &confidence}
		}
		return out, nil
	case "recall_evidence_assessment":
		p.assessments++
		if p.assessments != 1 || len(req.Groups) != 1 || len(req.Groups[0].Questions) != 1 {
			return modelprovider.DecisionResult{}, errors.New("fixture unexpectedly left the first assessment")
		}
		buf, e := json.Marshal(req.Groups[0].Input)
		if e != nil {
			return modelprovider.DecisionResult{}, e
		}
		var packet struct {
			Options []struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"options"`
		}
		if e = json.Unmarshal(buf, &packet); e != nil {
			return modelprovider.DecisionResult{}, e
		}
		chosen := ""
		for _, o := range packet.Options {
			if o.Text == "Arin Tan" {
				chosen = o.ID
				break
			}
		}
		if chosen == "" {
			return modelprovider.DecisionResult{}, errors.New("fixture clue was unavailable")
		}
		q := req.Groups[0].Questions[0]
		dist := map[string]float64{}
		for _, o := range q.Choices {
			dist[o.Value] = 0
		}
		dist[chosen] = 1
		confidence := 1.0
		return modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{q.Name: {Type: modelprovider.DecisionChoice, Choice: chosen, Probabilities: dist, Confidence: &confidence}}}, nil
	default:
		return modelprovider.DecisionResult{}, errors.New("fixture received an unrelated provider workload")
	}
}

func seedShortlistScopeEvidence(t *testing.T, f *recallOntologyFixture, credential *domain.Credential, space domain.MemorySpaceAccess, body string) string {
	t.Helper()
	ctx := inventoryCredentialContext(t.Context(), credential, []string{"read", "write"})
	ingest, e := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{
		TeamID: f.team, OwnerProfileID: credential.OwnerID.String(), SpaceID: space.ID.String(), SpaceGeneration: space.Generation,
		IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(body), Evidence: []knowledge.EvidenceInput{{FragmentID: uuid.NewString(), Content: body, ForceInsert: true, SourceType: "document", Metadata: map[string]any{"cohort": "shortlist"}}},
	})
	require.True(t, e == nil && ingest != nil && len(ingest.Evidence) == 1, "scoped fixture evidence unavailable")
	id := ingest.Evidence[0].FragmentID
	doc, e := f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{
		TeamID: f.team, OwnerProfileID: credential.OwnerID.String(), SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: body,
		SpaceID: space.ID.String(), SpaceGeneration: space.Generation, SpaceKind: string(space.Kind),
	})
	require.True(t, e == nil && doc != nil, "scoped fixture projection unavailable")
	if doc.SearchState != "current" {
		e = f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
			change := tx.Exec(`UPDATE search_documents
				SET search_state='current',embedding='[1,0,0]'::vector,embedding_updated_at=clock_timestamp(),embedding_error=''
				WHERE team_id=?::uuid AND search_document_id=?::uuid AND space_id=?::uuid AND search_state='pending'`, f.team, doc.SearchDocumentID, space.ID)
			if change.Error != nil {
				return change.Error
			}
			if change.RowsAffected != 1 {
				return errors.New("fixture could not complete one projection")
			}
			return nil
		})
		require.True(t, e == nil, "fixture could not complete scoped projection")
	}
	return id
}

func TestRecallHopPrivateShortlistStatementFailure(t *testing.T) {
	for _, mode := range []string{"optional_private_keeps_shared", "private_only_is_required", "shared_target_is_required", "live_grant_is_required"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecallOntologyFixture(t)
			credential := f.credentials[0]
			shared := domain.MemorySpaceAccess{ID: credential.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared, Generation: credential.TeamSharedSpaceGeneration}
			private := domain.MemorySpaceAccess{ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: credential.MemorySpaceGeneration}
			privateOnly := mode == "private_only_is_required"
			targetSpace := private
			if mode == "shared_target_is_required" {
				targetSpace = shared
			}
			rootText, otherText := "citrine project citrine project Arin Tan", "citrine project records a separate unit."
			sharedText, privateText := otherText, rootText
			if targetSpace.Kind == domain.MemorySpaceTeamShared {
				sharedText, privateText = rootText, otherText
			}
			sharedID := seedShortlistScopeEvidence(t, f, credential, shared, sharedText)
			privateID := seedShortlistScopeEvidence(t, f, credential, private, privateText)
			target := seedShortlistScopeEvidence(t, f, credential, targetSpace, "Arin Tan represents Blue Raven.")
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			project := func(c *domain.Credential) requestctx.Actor {
				spaces := c.MemorySpaces()
				if privateOnly {
					spaces = slices.DeleteFunc(spaces, func(space domain.MemorySpaceAccess) bool { return space.Kind != domain.MemorySpacePrivate })
				}
				return requestctx.Actor{TeamID: c.TeamID, OwnerID: c.OwnerID, IdentityID: c.ActorIdentityID, MembershipID: c.MembershipID, CredentialID: &c.ID,
					AuthMethod: "api_key", Grants: c.EffectiveMemoryGrants, AllowedSpaces: spaces}
			}
			original := project(credential)
			credentials := access.NewCredentialRepository(f.app, f.rls, nil)
			ctx = requestctx.WithRecallReadAuthority(requestctx.WithAuthenticationVerified(requestctx.WithActor(ctx, original)), func(c context.Context) (requestctx.Actor, error) {
				got, e := credentials.GetByIDForTeam(c, original.TeamID, *original.CredentialID)
				if e != nil {
					return requestctx.Actor{}, e
				}
				if got == nil || got.RevokedAt != nil {
					return requestctx.Actor{}, requestctx.ErrRecallReadDenied
				}
				return project(got), nil
			})
			zero := 0
			query := recall.RecallRequest{Query: "citrine project", Limit: 10, TopicLimit: &zero, MetadataFilter: map[string]string{"cohort": "shortlist"}}
			contains := func(r *recall.RecallResult, id string) bool {
				return r != nil && slices.ContainsFunc(r.Results, func(hit recall.RecallResultItem) bool { return hit.EvidenceID == id })
			}
			deps := recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true}
			baseline, e := recall.NewRecallService(deps).Recall(ctx, query)
			require.True(t, e == nil && baseline != nil && baseline.SearchStates.Evidence == "current" && contains(baseline, privateID) && contains(baseline, sharedID) == !privateOnly, "fixture original scopes were not healthy")
			advanced := query
			advanced.Query += " Arin Tan"
			earlier, e := recall.NewRecallService(deps).Recall(ctx, advanced)
			require.True(t, e == nil && contains(earlier, target), "fixture target was not ordinarily eligible")
			store := &hopShortlistFaultStore{Store: f.search.recall, space: targetSpace.ID.String(), target: target}
			p := &hopShortlistWaitProbe{target: target, admitted: make(chan struct{}), release: make(chan struct{})}
			var console bytes.Buffer
			protector := observability.NewCredentialProtector()
			deps.Search = store
			deps.Hop = recall.HopConfig{ReadEnabled: enabledHopFixture, Timeout: 25 * time.Second}
			deps.Decisions, deps.DecisionSettings = p, hopPGSettings{rerank: true}
			deps.Logger, deps.DiagnosticProtector = observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console), protector
			type answer struct {
				r   *recall.RecallResult
				err error
			}
			done := make(chan answer, 1)
			go func() { r, e := recall.NewRecallService(deps).Recall(ctx, query); done <- answer{r, e} }()
			select {
			case <-p.admitted:
			case <-done:
				t.Fatal("fixture failed to reach the targeted reranker")
			case <-ctx.Done():
				t.Fatal("fixture wait expired")
			}
			pool, e := f.app.DB()
			require.True(t, e == nil, "fixture database pool unavailable")
			require.Zero(t, pool.Stats().InUse, "targeted provider work should not hold a PostgreSQL connection")
			store.armed.Store(true)
			if mode == "live_grant_is_required" {
				n, e := access.NewCredentialRepository(f.admin, f.rls, nil).RevokeForTeam(ctx, original.TeamID, *original.CredentialID)
				require.True(t, e == nil && n == 1, "fixture failed to revoke live read permission")
			}
			close(p.release)
			var got answer
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal("fixture did not finish")
			}
			require.Equal(t, 1, p.assessments)
			reranks := 3
			if privateOnly {
				reranks = 2
			}
			require.Equal(t, reranks, p.reranks, "the failed target must not be reranked again")
			switch mode {
			case "live_grant_is_required":
				require.True(t, got.r == nil && errors.Is(got.err, requestctx.ErrRecallReadDenied), "live denial must fail closed before optional classification")
				require.Zero(t, store.statements.Load())
				assertHopProjectionConsole(t, console.Bytes(), "scope_denied", 1, 0, "")
			case "optional_private_keeps_shared":
				require.EqualValues(t, 1, store.statements.Load())
				require.True(t, got.err == nil && contains(got.r, sharedID) && contains(got.r, privateID) && !contains(got.r, target), "failed private target lost fresh required evidence or leaked the failed slate")
				require.True(t, len(got.r.Degradations) == 1 && got.r.Degradations[0].Code == "recall_hop_search_degraded", "optional private fault must be reported explicitly")
				require.Zero(t, len(got.r.DecisionStages))
				assertHopProjectionConsole(t, console.Bytes(), "search_unavailable", 1, 0, "")
			default:
				require.EqualValues(t, 1, store.statements.Load())
				require.True(t, got.r == nil && got.err != nil, "shared or private-only proof failures must remain required")
			}
		})
	}
}
