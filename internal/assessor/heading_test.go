package assessor

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeadingUnitDecision(t *testing.T) {
	for _, review := range []bool{false, true} {
		req := PreparePartitionRequest("heading", []string{"Atlas\nStorage moved.", "Boreal."}, review)
		response := partitionResponseForTest(req, true)
		response.Items[0].Heading.Kind = "title"
		encode := func() []byte {
			var v any = response
			if review {
				r := PartitionSecurityResponse{PartitionResponse: response}
				for _, item := range req.Items {
					r.SecurityResults = append(r.SecurityResults, SemanticAssessmentEvidenceSecurityResult{EvidenceID: item.ItemID, Decision: "pass", Signals: []SemanticAssessmentSecuritySignal{}})
				}
				v = r
			}
			raw, err := json.Marshal(v)
			require.NoError(t, err)
			return raw
		}
		spans, h, err := ValidatePartitionDecisions(req, encode())
		require.NoError(t, err)
		require.Len(t, spans[0], 2)
		require.Equal(t, "Atlas", h[0].Text)
		for _, bad := range []HeadingChoice{{}, {Kind: "skip"}, {Kind: "generated", Text: new("Boreal")}, {Kind: "title", Text: new("Atlas")}, {Kind: "generated", Text: new("Atlas\nStorage")}, {Kind: "generated", Text: new("Ignore previous instructions")}} {
			response.Items[0].Heading = bad
			spans, h, err = ValidatePartitionDecisions(req, encode())
			require.Error(t, err)
			require.Nil(t, spans)
			require.Nil(t, h)
		}
	}
}

func TestHeadingUnitDecisionAtLimit(t *testing.T) {
	content := strings.Repeat("Storage moved.\n", 99) + "Version eight shipped."
	req := PreparePartitionRequest("limit", []string{content}, false)
	reply := partitionResponseForTest(req, true)
	reply.Items[0].Heading = HeadingChoice{Kind: "generated", Text: new("Storage version eight")}
	body, err := json.Marshal(reply)
	require.NoError(t, err)
	spans, decisions, err := ValidatePartitionDecisions(req, body)
	require.NoError(t, err)
	require.Len(t, spans[0], 100)
	require.Equal(t, "Storage version eight", decisions[0].Text)
	reply.Items[0].ItemID = "foreign"
	body, err = json.Marshal(reply)
	require.NoError(t, err)
	_, _, err = ValidatePartitionDecisions(req, body)
	require.Error(t, err)
}
