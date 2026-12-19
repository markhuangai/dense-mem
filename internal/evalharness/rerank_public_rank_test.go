package evalharness

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRerankObservationBindsPublicEvidenceArrayOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		present   bool
		rank      any
		wantExact bool
	}{
		{name: "public_omission", wantExact: true},
		{name: "matching_explicit_integer", present: true, rank: json.Number("2"), wantExact: true},
		{name: "wrong_position", present: true, rank: json.Number("1")},
		{name: "numeric_string", present: true, rank: "2"},
		{name: "noncanonical_number", present: true, rank: json.Number("2.0")},
		{name: "null", present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := func(id, content string) map[string]any {
				return map[string]any{
					"evidence_id": id, "context": content, "space_kind": "team_shared",
					"equivalent_evidence_ids": []any{}, "equivalents_truncated": false,
				}
			}
			first, second := row("synthetic-first", "First exact passage."), row("synthetic-second", "Second exact passage.")
			if tc.present {
				second["rank"] = tc.rank
			}
			original := map[string]any{"recall_id": "synthetic-recall", "results": []any{first, second}}
			call := MemoryCall{Tool: "recall_memory", Result: original}
			o := rerankObservation("synthetic-question", HostResult{Calls: []MemoryCall{call}})
			require.Equal(t, original["recall_id"], o.Initial.Result["recall_id"])
			require.Equal(t, []map[string]any{
				{"id": first["evidence_id"], "sha256": bytesHash([]byte("First exact passage.")), "space_kind": "team_shared", "rank": 1, "exact": true},
				{"id": second["evidence_id"], "sha256": bytesHash([]byte("Second exact passage.")), "space_kind": "team_shared", "rank": 2, "exact": tc.wantExact},
			}, o.Initial.Result["results"])
			require.NotContains(t, first, "rank", "the observer must not change the public rows")
			_, present := second["rank"]
			require.Equal(t, tc.present, present)
		})
	}
}
