package recall

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
)

type retrievalReadFixture struct {
	evidenceBatch  *recallcontract.RecallCandidateBatch
	evidence       map[string]recallcontract.RecallEvidenceHit
	conflicts      *recallcontract.RecallConflicts
	candidateError error
	hydrationError error
	conflictError  error
	evidenceInput  recallcontract.RecallEvidenceInput
	candidateLimit int
	evidenceReads  int
	hydrationReads int
	conflictReads  int
}

func (f *retrievalReadFixture) GetActiveSearchContract(context.Context) (*searchcontract.ActiveSearchContract, error) {
	return &searchcontract.ActiveSearchContract{}, nil
}
func (f *retrievalReadFixture) ReadEvidenceCandidates(_ context.Context, input recallcontract.RecallEvidenceInput, _ *searchcontract.ActiveSearchContract, limit int) (*recallcontract.RecallCandidateBatch, error) {
	f.evidenceReads++
	f.evidenceInput = input
	f.candidateLimit = limit
	return f.evidenceBatch, f.candidateError
}

func (f *retrievalReadFixture) HydrateEvidence(context.Context, recallcontract.RecallEvidenceInput, *searchcontract.ActiveSearchContract, []string) (map[string]recallcontract.RecallEvidenceHit, error) {
	f.hydrationReads++
	return f.evidence, f.hydrationError
}

func (f *retrievalReadFixture) LoadRecallConflicts(context.Context, recallcontract.RecallEvidenceInput, []recallcontract.RecallEvidenceHit) (*recallcontract.RecallConflicts, error) {
	f.conflictReads++
	if f.conflicts == nil {
		return &recallcontract.RecallConflicts{}, f.conflictError
	}
	return f.conflicts, f.conflictError
}

func TestRecallIDNormalizationCanonicalizesUUIDSpellings(t *testing.T) {
	id := "aa112233-4455-6677-8899-aabbccddeeff"
	values := []string{" AA112233-4455-6677-8899-AABBCCDDEEFF ", id, "aa112233445566778899aabbccddeeff", "{" + id + "}", "urn:uuid:" + id, " invalid ", ""}
	require.Equal(t, []string{id, "invalid"}, normalizeRecallRequestIDs(values))
	require.Equal(t, " AA112233-4455-6677-8899-AABBCCDDEEFF ", values[0], "normalization cannot mutate caller input")
}

func TestRetrievalFusesEvidenceAtOriginalBranchPositions(t *testing.T) {
	team := uuid.NewString()
	known := uuid.NewString()
	a := uuid.NewString()
	b := uuid.NewString()
	fixture := &retrievalReadFixture{
		evidenceBatch: &recallcontract.RecallCandidateBatch{
			SearchState: string(domain.SearchProjectionCurrent),
			TextHits: []searchcontract.SearchHit{
				{SourceKind: "evidence", SourceID: known, SearchState: "current"},
				{SourceKind: "evidence", SourceID: b, SearchState: "failed"},
				{SourceKind: "evidence", SourceID: a, SearchState: "pending"},
			},
			VectorHits: []searchcontract.SearchHit{
				{SourceKind: "evidence", SourceID: a, SearchState: "current"},
				{SourceKind: "evidence", SourceID: b, SearchState: "current"},
			},
			ExpansionHits: []searchcontract.SearchHit{
				{SourceKind: "relationship", SourceID: uuid.NewString()},
				{SourceKind: "evidence", SourceID: a, SearchState: "current"},
			},
		},
		evidence: map[string]recallcontract.RecallEvidenceHit{
			a: {TeamID: team, EvidenceID: a, Context: "A", SearchState: "current"},
			b: {TeamID: team, EvidenceID: b, Context: "B", SearchState: "current"},
		},
	}
	result, err := NewRetrieval(fixture).RecallEvidence(t.Context(), recallcontract.RecallEvidenceInput{
		TeamID: team, Query: "  memory  ", KnownEvidenceIDs: []string{known, known},
		Limit: 2,
	})
	require.NoError(t, err)
	require.Equal(t, []string{a, b}, []string{result.Results[0].EvidenceID, result.Results[1].EvidenceID})
	require.Equal(t, []int{1, 2}, []int{result.Results[0].Rank, result.Results[1].Rank})
	require.InDelta(t, 1.0/63+1.0/61+0.5/62, result.Results[0].Score, 1e-12)
	require.Equal(t, "pending", result.Results[0].SearchState)
	require.Equal(t, "failed", result.SearchState)
	require.Equal(t, "memory", fixture.evidenceInput.Query)
	require.Equal(t, []string{known}, fixture.evidenceInput.KnownEvidenceIDs)
	require.Equal(t, 60, fixture.candidateLimit)
	require.Equal(t, 1, fixture.hydrationReads)
	require.Equal(t, 1, fixture.conflictReads)
}

func TestRetrievalTieBreakers(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	if a > b {
		a, b = b, a
	}
	evidence := fuseRecallCandidates(&recallcontract.RecallCandidateBatch{
		TextHits: []searchcontract.SearchHit{
			{SourceKind: "evidence", SourceID: b},
			{SourceKind: "evidence", SourceID: a},
		},
		VectorHits: []searchcontract.SearchHit{
			{SourceKind: "evidence", SourceID: a},
			{SourceKind: "evidence", SourceID: b},
		},
	}, "evidence", nil)
	require.Equal(t, []string{a, b}, recallCandidateIDs(evidence))
	require.Equal(t, evidence[0].Score, evidence[1].Score)

}

func TestRetrievalOntologyMembershipDoesNotAddRankingVotes(t *testing.T) {
	for _, kind := range []string{"evidence"} {
		t.Run(kind, func(t *testing.T) {
			batch := &recallcontract.RecallCandidateBatch{}
			for index := range 60 {
				batch.VectorHits = append(batch.VectorHits, searchcontract.SearchHit{
					SourceKind: kind, SourceID: fmt.Sprintf("candidate-%02d", index), SearchState: "current",
				})
			}
			ordinary := fuseRecallCandidates(batch, kind, nil)
			batch.OrganizationHits = []searchcontract.SearchHit{batch.VectorHits[59], batch.VectorHits[0], batch.VectorHits[59]}
			withOntology := fuseRecallCandidates(batch, kind, nil)
			require.Equal(t, ordinary, withOntology)
			require.InDelta(t, 1.0/120, withOntology[59].Score, 1e-12)
			batch.ExpansionHits = []searchcontract.SearchHit{batch.VectorHits[59]}
			explicit := fuseRecallCandidates(batch, kind, nil)
			require.Equal(t, batch.VectorHits[59].SourceID, explicit[0].ID)
			require.InDelta(t, 1.0/120+0.5/61, explicit[0].Score, 1e-12)
		})
	}
}

func TestRetrievalOntologyFallbackIsUniqueUnweightedAndKnownScoped(t *testing.T) {
	for _, kind := range []string{"evidence"} {
		t.Run(kind, func(t *testing.T) {
			batch := &recallcontract.RecallCandidateBatch{
				TextHits: []searchcontract.SearchHit{{SourceKind: kind, SourceID: "scored", SearchState: "current"}},
				OrganizationHits: []searchcontract.SearchHit{
					{SourceKind: kind, SourceID: "b", SearchState: "pending"},
					{SourceKind: kind, SourceID: "a", SearchState: "failed"},
					{SourceKind: kind, SourceID: "a", SearchState: "failed"},
					{SourceKind: kind, SourceID: "known", SearchState: "current"},
					{SourceKind: kind, SourceID: "scored", SearchState: "current"},
					{SourceKind: "other", SourceID: "foreign-kind"},
					{SourceKind: kind},
				},
			}
			result := fuseRecallCandidates(batch, kind, []string{"known"})
			require.Equal(t, []string{"scored", "a", "b"}, recallCandidateIDs(result))
			require.Positive(t, result[0].Score)
			require.Zero(t, result[1].Score)
			require.Zero(t, result[2].Score)
			require.Equal(t, "failed", result[1].SearchState)
			batch.TextHits = nil
			require.Equal(t, []string{"a", "b", "scored"}, recallCandidateIDs(fuseRecallCandidates(batch, kind, []string{"known"})))
			require.Empty(t, fuseRecallCandidates(&recallcontract.RecallCandidateBatch{}, kind, nil))
		})
	}
}

func TestRetrievalBoundsAndRequiredReadFailures(t *testing.T) {
	team := uuid.NewString()
	id := uuid.NewString()
	for _, stage := range []string{"candidate", "hydration", "conflict"} {
		t.Run(stage, func(t *testing.T) {
			failure := errors.New(stage + " failed")
			fixture := &retrievalReadFixture{
				evidenceBatch: &recallcontract.RecallCandidateBatch{
					SearchState: "current", TextHits: []searchcontract.SearchHit{{SourceKind: "evidence", SourceID: id}},
				},
				evidence: map[string]recallcontract.RecallEvidenceHit{id: {EvidenceID: id}},
			}
			switch stage {
			case "candidate":
				fixture.candidateError = failure
			case "hydration":
				fixture.hydrationError = failure
			case "conflict":
				fixture.conflictError = failure
			}
			result, err := NewRetrieval(fixture).RecallEvidence(t.Context(), recallcontract.RecallEvidenceInput{
				TeamID: team, Query: "query", Limit: 50,
			})
			require.Nil(t, result)
			require.ErrorIs(t, err, failure)
			require.Equal(t, recallcontract.MaxRecallCandidateCount, fixture.candidateLimit)
		})
	}
	fixture := &retrievalReadFixture{}
	_, err := NewRetrieval(fixture).RecallEvidence(t.Context(), recallcontract.RecallEvidenceInput{
		TeamID: team, Query: "query", SpaceKind: string(domain.MemorySpacePrivate),
	})
	require.ErrorContains(t, err, "space_id is required")
	require.Zero(t, fixture.evidenceReads)
	_, err = NewRetrieval(fixture).RecallEvidence(t.Context(), recallcontract.RecallEvidenceInput{
		TeamID: team, Query: "query", KnownEvidenceIDs: []string{"invalid"},
	})
	require.ErrorContains(t, err, "known_evidence_ids")
	require.Zero(t, fixture.evidenceReads)
	require.Equal(t, 60, recallOverfetchLimit(1))
	require.Equal(t, recallcontract.MaxRecallCandidateCount, recallOverfetchLimit(50))
}

func TestWeightReplayRanks(t *testing.T) {
	hit := func(id string) searchcontract.SearchHit {
		return searchcontract.SearchHit{SourceKind: "evidence", SourceID: id}
	}
	batch := &recallcontract.RecallCandidateBatch{TextHits: []searchcontract.SearchHit{hit("5")}}
	for i := 1; i <= 11; i++ {
		batch.VectorHits = append(batch.VectorHits, hit(fmt.Sprint(i)))
	}
	require.Equal(t, "5", fuseWithTail(batch, "evidence", nil, 0.125)[0].ID)
	for _, rank := range []int{2, 9, 10, 11} {
		id := fmt.Sprint(rank)
		batch.TextHits = []searchcontract.SearchHit{hit("name"), hit(id)}
		batch.StrictTextCount = 1
		for _, w := range []float64{0, 0.0625, 0.125, 0.25, 1} {
			result := fuseWithTail(batch, "evidence", nil, w)
			scores := map[string]float64{}
			for _, v := range result {
				scores[v.ID] = v.Score
			}
			require.Equal(t, 1.0/61, scores["name"])
			require.Equal(t, w/62+1/float64(60+rank), scores[id])
			if w == 1 {
				require.Equal(t, fuseRecallCandidates(batch, "evidence", nil), result)
			}
		}
	}
	batch.TextHits = []searchcontract.SearchHit{hit("z"), hit("z")}
	require.Equal(t, "z", fuseWithTail(batch, "evidence", nil, 1)[0].ID)
}
