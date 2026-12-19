package contract

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

func TestRerankJobBinding(t *testing.T) {
	const src = "73142e30cdc66e0f48157b27fa6292e086e46895"
	base := rerankwire.JobBinding{
		Version:               rerankwire.MatrixVersion,
		WorkflowRunID:         "50330398182",
		RunAttempt:            1,
		JobID:                 "155000000001",
		WorkflowSHA:           src,
		HeadRef:               "refs/heads/feat/1081-decision-reranking",
		PreviewStatusID:       "10001",
		ProductionE2EStatusID: "10002",
		RepositoryCIStatusID:  "10003",
	}
	if !base.ValidFor(base.WorkflowRunID, src) {
		t.Fatal("current native job and status identity rejected")
	}
	if base.ValidFor("50330398183", src) || base.ValidFor(base.WorkflowRunID, "0000000000000000000000000000000000000000") {
		t.Fatal("job binding can be attached to a different run or source")
	}

	for _, tc := range []struct {
		name string
		set  func(*rerankwire.JobBinding)
	}{
		{"legacy version", func(b *rerankwire.JobBinding) { b.Version = 2 }},
		{"job retry", func(b *rerankwire.JobBinding) { b.RunAttempt = 2 }},
		{"missing job", func(b *rerankwire.JobBinding) { b.JobID = "" }},
		{"fractional job", func(b *rerankwire.JobBinding) { b.JobID = "1.5" }},
		{"noncanonical job", func(b *rerankwire.JobBinding) { b.JobID = "010" }},
		{"overflowing job", func(b *rerankwire.JobBinding) { b.JobID = "18446744073709551616" }},
		{"tag", func(b *rerankwire.JobBinding) { b.HeadRef = "refs/tags/v2.9.6" }},
		{"main", func(b *rerankwire.JobBinding) { b.HeadRef = "refs/heads/main" }},
		{"unknown workflow SHA", func(b *rerankwire.JobBinding) { b.WorkflowSHA = "" }},
		{"missing status", func(b *rerankwire.JobBinding) { b.ProductionE2EStatusID = "" }},
		{"reused status", func(b *rerankwire.JobBinding) { b.RepositoryCIStatusID = b.PreviewStatusID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := base
			tc.set(&binding)
			if binding.ValidFor(base.WorkflowRunID, src) {
				t.Fatal("invalid binding accepted")
			}
		})
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var restored rerankwire.JobBinding
	if err := json.Unmarshal(raw, &restored); err != nil || restored != base {
		t.Fatalf("valid job binding failed wire round trip: %v", err)
	}
	for _, invalid := range []string{
		"null", "{}",
		strings.Replace(string(raw), `"job_id":"155000000001"`, `"job_id":null`, 1),
		strings.Replace(string(raw), `"job_id":"155000000001"`, `"job_id":"155000000001","job_id":"155000000001"`, 1),
		strings.Replace(string(raw), `"job_id":"155000000001"`, `"job_id":"155000000001","foreign":true`, 1),
	} {
		if err := json.Unmarshal([]byte(invalid), &restored); err == nil || restored != base {
			t.Fatalf("invalid binding replaced the verified value: %s; %v", invalid, err)
		}
	}
}

func TestRerankWireDistinguishesUnavailableAndZeroUsage(t *testing.T) {
	exchange := rerankwire.ExchangeReceipt{
		Task: rerankwire.Task{
			LookupScope: rerankwire.LookupScope{
				CallScope: rerankwire.CallScope{WorkflowRunID: "50330398182", RunAttempt: 1, JobID: "155000000001"},
			},
			Version: rerankwire.ReceiptVersion,
			TaskID:  "00000000-0000-4000-8000-000000000010",
			Phase:   rerankwire.PhaseRerank,
		},
		RequestedModel: rerankwire.DecisionModel,
	}
	raw, err := json.Marshal(exchange)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"decision_receipt_version": "1", "round": "0", "lookup": "0",
		"requested_model": `"gpt-6-luna"`, "resolved_model": `""`, "usage": "null",
		"admitted": "false", "dispatched": "false", "request_present": "false",
	} {
		if string(fields[key]) != want {
			t.Fatalf("%s recorded as %s, want %s", key, fields[key], want)
		}
	}
	if _, ok := fields["exchange_id"]; ok {
		t.Fatal("a pre-dispatch receipt cannot claim a physical exchange")
	}
	exchange.Admitted = true
	exchange.Dispatched = true
	exchange.ExchangeID = "00000000-0000-4000-8000-000000000011"
	exchange.Usage = &rerankwire.DecisionUsage{}
	raw, err = json.Marshal(exchange)
	if err != nil {
		t.Fatal(err)
	}
	var decoded rerankwire.ExchangeReceipt
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Usage == nil || *decoded.Usage != (rerankwire.DecisionUsage{}) {
		t.Fatalf("reported zero usage collapsed or omitted: %v", err)
	}
}
