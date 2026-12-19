package contract

import (
	"encoding/json"
	"testing"

	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

func TestRerankTrialStrategy(t *testing.T) {
	for _, row := range []struct {
		trial, reader, strategy string
		valid                   bool
	}{
		{"split", "single", "ordinary", true},
		{"split", "multi_turn", "ordinary", true},
		{"hop", "single", "generation_hop", true},
		{"hop", "multi_turn", "ordinary", true},
		{rerankwire.Trial, "single", "decision_hop", true},
		{rerankwire.Trial, "multi_turn", "ordinary", true},
		{rerankwire.Trial, "", "", false},
		{rerankwire.Trial, "decision_hop", "", false},
		{"", "single", "", false},
		{"unexpected", "multi_turn", "", false},
	} {
		got, ok := TrialStrategy(row.trial, row.reader)
		if got != row.strategy || ok != row.valid {
			t.Errorf("TrialStrategy(%q, %q) = (%q, %t), want (%q, %t)", row.trial, row.reader, got, ok, row.strategy, row.valid)
		}
	}
}

func TestRerankJobBindingWireCompatibility(t *testing.T) {
	legacy := SplitBinding{RunID: "1-hotpotqa-off-single", Trial: "split", ReaderPolicy: "single", ManifestHash: "matrix"}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"run_id":"1-hotpotqa-off-single","profile":"","recall_trial":"split","reader_policy":"single","manifest_sha256":"matrix"}`
	if string(raw) != want {
		t.Fatalf("legacy binding changed: %s", raw)
	}
	var read SplitBinding
	if err := json.Unmarshal(raw, &read); err != nil || read != legacy {
		t.Fatalf("legacy binding failed round trip: %v", err)
	}

	current := legacy
	current.Trial = rerankwire.Trial
	current.Strategy = rerankwire.StrategyDecisionHop
	current.RerankBinding = rerankwire.JobBinding{
		Version:               rerankwire.MatrixVersion,
		WorkflowRunID:         "1",
		RunAttempt:            1,
		JobID:                 "2",
		WorkflowSHA:           "73142e30cdc66e0f48157b27fa6292e086e46895",
		HeadRef:               "refs/heads/feat/1081-decision-reranking",
		PreviewStatusID:       "10001",
		ProductionE2EStatusID: "10002",
		RepositoryCIStatusID:  "10003",
	}
	raw, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &read); err != nil || read != current {
		t.Fatalf("rerank job binding failed round trip: %v", err)
	}
}
