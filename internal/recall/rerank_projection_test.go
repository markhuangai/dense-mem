package recall

import (
	"slices"
	"strings"
	"testing"

	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestRerankMergePreservesPerSpaceProofAndRejectsIncoherentOrders(t *testing.T) {
	orders := func() []wire.OrderReceipt {
		candidate := func(id string) wire.Candidate {
			return wire.Candidate{GroupRef: wire.GroupRef{EvidenceID: id}, SHA256: strings.Repeat("a", 64), Rank: 1}
		}
		return []wire.OrderReceipt{
			{SpaceID: "synthetic-shared", SpaceKind: "team_shared", Status: wire.OrderScored, Before: []wire.Candidate{candidate("shared")}, After: []string{"shared"}},
			{SpaceID: "synthetic-private", SpaceKind: "private", Status: wire.OrderDegraded, Before: []wire.Candidate{candidate("private")}, After: []string{"private"}},
		}
	}
	before, after, err := MergeRerankOrders(orders(), 2)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Len(t, before, 2)
	for i, row := range before {
		require.Equal(t, i+1, row.Rank)
		require.Equal(t, "synthetic-"+row.EvidenceID, row.SpaceID)
	}
	_, _, err = MergeRerankOrders(orders(), 0)
	require.ErrorIs(t, err, errRerankProof)
	for _, tc := range []struct {
		name  string
		alter func([]wire.OrderReceipt)
	}{
		{"competing receipts for one space", func(v []wire.OrderReceipt) { v[1].SpaceID = v[0].SpaceID }},
		{"claimed successful scoring on empty pool", func(v []wire.OrderReceipt) { v[0].Before, v[0].After = nil, nil }},
		{"unknown branch disposition", func(v []wire.OrderReceipt) { v[1].Status = "unknown" }},
		{"optional fallback cannot replace the pool", func(v []wire.OrderReceipt) { v[1].After[0] = "other" }},
		{"a rank cannot claim the wrong position", func(v []wire.OrderReceipt) { v[0].Before[0].Rank++ }},
		{"two spaces cannot claim the same scoped candidate", func(v []wire.OrderReceipt) {
			v[1].SpaceKind, v[1].Before, v[1].After = v[0].SpaceKind, slices.Clone(v[0].Before), slices.Clone(v[0].After)
		}},
		{"scored order still must be a permutation", func(v []wire.OrderReceipt) { v[0].After[0] = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := orders()
			tc.alter(v)
			_, after, err := MergeRerankOrders(v, 2)
			require.ErrorIs(t, err, errRerankProof)
			require.Empty(t, after)
		})
	}
}
