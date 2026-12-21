package postgres

import (
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestHeadingUnitRanking(t *testing.T) {
	c := &ActiveSearchContract{EmbeddingContractID: uuid.NewString(), SearchIndexGenerationID: uuid.NewString(), EmbeddingDimensions: 3}
	in := RecallEvidenceInput{TeamID: uuid.NewString(), SpaceID: uuid.NewString(), KnownEvidenceIDs: []string{uuid.NewString()}, TopicIDs: []string{"topic"}, TopicEvidenceIDs: []string{uuid.NewString()}}
	relation, args, err := headingRelation(in, c)
	require.NoError(t, err)
	require.Equal(t, len(args), strings.Count(relation, "?"))
	require.Contains(t, relation, "fragment.fragment_id<>ALL")
	require.Contains(t, relation, "fragment.fragment_id=ANY")
	q := headingANNQuery("'"+c.EmbeddingContractID+"'", 3, "", "embedding::vector(3) <=> ?::vector(3)", relation)
	require.Equal(t, 2, strings.Count(q, "LIMIT ?"))
	require.Equal(t, 2, strings.Count(q, "CASE WHEN full_list THEN 0"))
	require.Contains(t, q, "NOT EXISTS (SELECT FROM (SELECT v.*")
	require.Contains(t, q, "ORDER BY hv.embedding")
	require.Contains(t, q, "ORDER BY search_documents.embedding")
}
