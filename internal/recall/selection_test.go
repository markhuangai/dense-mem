package recall

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectionRefsPreserveEvidenceRanks(t *testing.T) {
	result := &RecallResult{SearchState: "current", Results: []RecallResultItem{
		{EvidenceID: "evidence-1", EquivalentEvidenceIDs: []string{"alias"}, Rank: 3},
		{EvidenceID: "evidence-2", EquivalentEvidenceIDs: []string{"alias"}, Rank: 2},
	}}
	require.Equal(t, []SelectionRef{
		{Type: "evidence", ID: "evidence-1", Rank: 3, Tier: "evidence", StatusAtRecall: "current"},
		{Type: "evidence", ID: "alias", Rank: 2, EquivalentTo: "evidence-1", Tier: "evidence", StatusAtRecall: "current"},
		{Type: "evidence", ID: "evidence-2", Rank: 2, Tier: "evidence", StatusAtRecall: "current"},
	}, SelectionRefs(result))
	assert.Empty(t, SelectionRefs(nil))
}
