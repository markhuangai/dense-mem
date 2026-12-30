package recall

import (
	"testing"

	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectionRefsPreserveEvidenceAndTopicRanks(t *testing.T) {
	result := &RecallResult{SearchState: "current", Results: []RecallResultItem{
		{EvidenceID: "evidence-1", EquivalentEvidenceIDs: []string{"alias"}, Rank: 3},
		{EvidenceID: "evidence-2", EquivalentEvidenceIDs: []string{"alias"}, Rank: 2},
	}, RelatedTopics: []recallcontract.RelatedTopic{{TopicID: "topic-1", Rank: 4}}}
	require.Equal(t, []SelectionRef{
		{Type: "evidence", ID: "evidence-1", Rank: 3, Tier: "evidence", StatusAtRecall: "current"},
		{Type: "evidence", ID: "alias", Rank: 2, EquivalentTo: "evidence-1", Tier: "evidence", StatusAtRecall: "current"},
		{Type: "evidence", ID: "evidence-2", Rank: 2, Tier: "evidence", StatusAtRecall: "current"},
		{Type: "topic", ID: "topic-1", Rank: 4, Tier: "topic", StatusAtRecall: "current"},
	}, SelectionRefs(result))
	assert.Empty(t, SelectionRefs(nil))
}
