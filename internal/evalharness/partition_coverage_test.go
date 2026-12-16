package evalharness

import (
	"encoding/json"
	"github.com/google/uuid"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPartitionCoverageBudgetsAndRecovery(t *testing.T) {
	q, _, c, m, k := scoringFixture()
	seed := &RetrievalSeed{Corpus: c, Mapping: m, Canonical: k}
	idx, err := NewPartitionIndex(seed)
	require.NoError(t, err)
	original := []ReplayHit{{testEvidenceA1, "Alpha. "}, {testEvidenceOther, "Unjudged."}, {testEvidenceB, "Gamma."}}
	cost, err := measurePacket(original)
	require.NoError(t, err)
	fit, err := measurePacket([]ReplayHit{original[0], {testEvidenceA2, "Beta."}})
	require.NoError(t, err)
	for _, limit := range []packetCost{{fit.Bytes - 1, cost.Tokens}, {cost.Bytes, fit.Tokens - 1}} {
		hits, steps, err := idx.pack(t.Context(), original, limit, true)
		require.NoError(t, err)
		require.Equal(t, original, hits)
		require.Equal(t, "budget_rollback", steps[0].Outcome)
	}
	single, _, err := idx.pack(t.Context(), original, fit, false)
	require.NoError(t, err)
	require.Equal(t, original, single)
	multiple, steps, err := idx.pack(t.Context(), original, fit, true)
	require.NoError(t, err)
	require.Equal(t, []int{3, 2}, steps[0].Removed)
	fact := SupportFact{"source-a", 4, 10}
	require.False(t, idx.covered(fact, original))
	require.True(t, idx.covered(fact, multiple))
	counts := map[string]int64{}
	var receipts []string
	emit := func(kind string, event any) error {
		data, err := json.Marshal(event)
		receipts = append(receipts, kind+string(data))
		return err
	}
	require.NoError(t, idx.Compare(t.Context(), PartitionReceipt{}, q, []SupportFact{fact, {}}, original, counts, emit))
	require.Len(t, receipts, 2)
	require.NotContains(t, strings.Join(receipts, ""), "Alpha.")
	require.EqualValues(t, 1, counts["partition_v1.multiple.facts.gained"])
	require.EqualValues(t, 1, counts["partition_v1.multiple.all.lost"])
	require.EqualValues(t, 1, counts["partition_v1.single.facts.unavailable"])
	idx.occurrences[testEvidenceA1] = append(idx.occurrences[testEvidenceA1], m.Partitions["source-a"][0])
	require.NoError(t, idx.Compare(t.Context(), PartitionReceipt{}, q, nil, original, counts, emit))
	require.EqualValues(t, 1, counts["partition_v1.multiple.all.unavailable"])
	m.Partitions["source-a"][0].SpanEnd++
	_, err = NewPartitionIndex(seed)
	require.Error(t, err)
}

func TestPartitionCoverageUnicodeAndProtectedSlots(t *testing.T) {
	seed := &RetrievalSeed{Corpus: map[string]CorpusItem{}, Canonical: map[string]CanonicalEvidence{}, Mapping: KnowledgeMapping{Partitions: map[string][]ImportedPartition{}}}
	add := func(source, title string, chunks ...string) []ReplayHit {
		seed.Corpus[source] = CorpusItem{SourceDocID: source, Title: title, Content: strings.Join(chunks, "")}
		item := uuid.NewString()
		var hits []ReplayHit
		start := 0
		for i, text := range chunks {
			id := uuid.NewString()
			end := start + len([]rune(text))
			part := ImportedPartition{EvidenceID: id, SourceItemID: item, OccurrenceID: uuid.NewString(), PartitionIndex: i, SpanStart: start, SpanEnd: end, ContentHash: knowledge.EvidenceContentHash(text)}
			seed.Mapping.Partitions[source] = append(seed.Mapping.Partitions[source], part)
			seed.Canonical[id] = CanonicalEvidence{SourceID: source, Content: text}
			hits = append(hits, ReplayHit{id, text})
			start = end
		}
		return hits
	}
	a := add("A", "名", "名\n", "é", "🍎", "last")
	b := add("B", "Long", "Lo", "ng\nx", "y")
	c := add("C", "C", "C\n"+strings.Repeat("long ", 18))
	d := add("D", "D", "D\n"+strings.Repeat("more ", 18))
	e := add("E", "E", "E\n", "longer than either small slot")
	f := add("F", "F", "F\nx")
	g := add("G", "G", "G\ny")
	index, err := NewPartitionIndex(seed)
	require.NoError(t, err)
	q := Question{ID: "q", GoldSources: []string{"A"}}
	fact := SupportFact{"A", 2, 4}
	counts := map[string]int64{}
	emit := func(string, any) error { return nil }
	require.NoError(t, index.Compare(t.Context(), PartitionReceipt{}, q, []SupportFact{fact}, []ReplayHit{a[0], a[1], a[2], b[1], f[0]}, counts, emit))
	for _, key := range []string{"first.title_only", "first.title_body", "later.title_body", "later.body_only", "multiple.facts.before"} {
		require.Positive(t, counts["partition_v1."+key], key)
	}
	require.Zero(t, counts["partition_v1.multiple.whole.before"])
	require.False(t, index.covered(fact, a[1:2]))
	require.True(t, index.covered(fact, a[1:3]))
	original := []ReplayHit{f[0], a[1], c[0], d[0]}
	limit, err := measurePacket(original)
	require.NoError(t, err)
	packed, steps, err := index.pack(t.Context(), original, limit, true)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	require.Equal(t, a[0].ID, steps[0].Neighbor)
	require.Equal(t, a[2].ID, steps[1].Neighbor)
	require.Equal(t, []ReplayHit{f[0], a[1], a[2], a[0]}, packed)
	require.NotContains(t, packed, a[3])
	index.occurrences[a[0].ID] = append(index.occurrences[a[0].ID], seed.Mapping.Partitions["A"][0])
	packed, steps, err = index.pack(t.Context(), original, limit, true)
	require.NoError(t, err)
	require.Equal(t, "ambiguous_neighbor", steps[0].Outcome)
	require.NotContains(t, packed, a[0])
	counts = map[string]int64{}
	q.GoldSources = []string{"E"}
	require.NoError(t, index.Compare(t.Context(), PartitionReceipt{}, q, []SupportFact{{"E", 2, 6}}, []ReplayHit{e[0], f[0], g[0]}, counts, emit))
	require.EqualValues(t, 1, counts["partition_v1.single.facts.unchanged"])
	require.EqualValues(t, 1, counts["partition_v1.multiple.facts.gained"])
	require.EqualValues(t, 1, counts["partition_v1.multiple.whole.gained"])
}
