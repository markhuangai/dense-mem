package registry

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
	rememberapp "github.com/markhuangai/dense-mem/internal/remember/service"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
)

func TestContractToolExamplesValidateAgainstCurrentSchemas(t *testing.T) {
	tools := toolMap(t)
	examples := contractToolExamples()
	if len(examples) != len(ContractToolNames()) {
		t.Fatalf("example count = %d, want %d", len(examples), len(ContractToolNames()))
	}
	for _, name := range ContractToolNames() {
		example, ok := examples[name]
		if !ok {
			t.Fatalf("missing example for %s", name)
		}
		tool, err := requireTool(tools, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, request := range append([]map[string]any{example.Request}, continuationRequests(example.Continuations)...) {
			input := instantiateContractExampleRequest(t, request)
			if err := ValidateContractInput(tool, input, tool.RequiredScopes); err != nil {
				t.Fatalf("%s example validation: %v\ninput: %#v", name, err, input)
			}
		}
		description := contractToolDescription(name)
		if got, want := strings.Count(description, contractExampleRequestInstruction), 1+len(example.Continuations); got != want {
			t.Fatalf("%s example instructions = %d, want %d", name, got, want)
		}
		for _, section := range []string{"When to use:", "Prerequisites:", "Example request", "Result:", "Next action:"} {
			if !strings.Contains(description, section) {
				t.Fatalf("%s description missing %q", name, section)
			}
		}
	}
}

func TestRememberExampleRetainsTheWholePayloadForReplay(t *testing.T) {
	tools := toolMap(t)
	remember, err := requireTool(tools, ToolRemember)
	if err != nil {
		t.Fatal(err)
	}
	original := instantiateContractExampleRequest(t, contractToolExamples()[ToolRemember].Request)
	replay := cloneContractExampleRequest(t, original)
	if err := ValidateContractInput(remember, original, remember.RequiredScopes); err != nil {
		t.Fatal(err)
	}
	if err := ValidateContractInput(remember, replay, remember.RequiredScopes); err != nil {
		t.Fatal(err)
	}
	originalRequest, err := rememberRequestFromContractInput(original)
	if err != nil {
		t.Fatal(err)
	}
	replayRequest, err := rememberRequestFromContractInput(replay)
	if err != nil {
		t.Fatal(err)
	}
	originalHash, err := rememberapp.CanonicalRequestBodyHash(originalRequest.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	replayHash, err := rememberapp.CanonicalRequestBodyHash(replayRequest.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if originalHash != replayHash || !reflect.DeepEqual(original, replay) {
		t.Fatalf("unchanged request did not retain replay identity")
	}

	changed := cloneContractExampleRequest(t, original)
	changedEvidence := changed["evidence"].([]any)[0].(map[string]any)
	changedEvidence["metadata"] = map[string]any{"origin": "changed-example"}
	if err := ValidateContractInput(remember, changed, remember.RequiredScopes); err != nil {
		t.Fatal(err)
	}
	changedRequest, err := rememberRequestFromContractInput(changed)
	if err != nil {
		t.Fatal(err)
	}
	changedHash, err := rememberapp.CanonicalRequestBodyHash(changedRequest.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if original["idempotency_key"] != changed["idempotency_key"] || originalHash == changedHash {
		t.Fatalf("metadata change did not distinguish the request")
	}
}

func TestContractToolExamplesDescribeBoundedRecovery(t *testing.T) {
	feedback := contractToolDescription(ToolSubmitRecallSessionFeedback)
	for _, want := range []string{
		"failed_index",
		"Items before failed_index were recorded; omit them",
		"correct the failed item and submit it with all later unprocessed items",
		"resend the failed item and all later unprocessed items unchanged",
		"next_action",
		"remediation",
		"correct_and_resubmit",
		"retry_same_request",
		"stop",
	} {
		if !strings.Contains(feedback, want) {
			t.Fatalf("feedback guidance missing %q", want)
		}
	}

}

func continuationRequests(continuations []contractToolExampleContinuation) []map[string]any {
	requests := make([]map[string]any, 0, len(continuations))
	for _, continuation := range continuations {
		requests = append(requests, continuation.Request)
	}
	return requests
}

func instantiateContractExampleRequest(t *testing.T, request map[string]any) map[string]any {
	t.Helper()
	bindings := map[string]string{
		returnedEvidenceID:        uuid.NewString(),
		returnedRecallID:          "rec_" + uuid.NewString(),
		returnedSubmissionID:      uuid.NewString(),
		returnedConfirmationToken: uuid.NewString(),
		newOperationKey:           "example-operation-" + uuid.NewString(),
		newConfirmationKey:        "example-confirmation-" + uuid.NewString(),
	}
	return replaceContractExamplePlaceholders(t, cloneContractExampleRequest(t, request), bindings).(map[string]any)
}

func replaceContractExamplePlaceholders(t *testing.T, value any, bindings map[string]string) any {
	t.Helper()
	switch typed := value.(type) {
	case string:
		if replacement, ok := bindings[typed]; ok {
			return replacement
		}
		return typed
	case map[string]any:
		for key, item := range typed {
			typed[key] = replaceContractExamplePlaceholders(t, item, bindings)
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = replaceContractExamplePlaceholders(t, item, bindings)
		}
		return typed
	default:
		return value
	}
}

func cloneContractExampleRequest(t *testing.T, request map[string]any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var cloned map[string]any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

type connectionExampleSessionStub struct {
	session.API
	enabled bool
}

func (s connectionExampleSessionStub) Available(context.Context) bool { return s.enabled }

func TestContractToolExamplesRespectConnectionCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		privateWrite, intakeEnabled bool
		want                        []string
	}{
		{"private-write connection", true, true, []string{ToolRecallMemory, ToolTraceMemory, ToolRemember, ToolIngestSession}},
		{"intake disabled", true, false, []string{ToolRecallMemory, ToolTraceMemory, ToolRemember}},
		{"read-only connection", false, true, []string{ToolRecallMemory, ToolTraceMemory}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := BuildActive(Dependencies{SessionBindings: SessionBindings{Service: connectionExampleSessionStub{enabled: tc.intakeEnabled}}})
			if err != nil {
				t.Fatal(err)
			}
			actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), Grants: []string{"read"},
				AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}}}
			if tc.privateWrite {
				actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1})
			}
			got := ConnectionExampleRequests(requestctx.WithActor(t.Context(), actor), reg, RuntimeToolPolicy{}, actor.Grants, tc.privateWrite)
			if len(got) != len(tc.want) {
				t.Fatalf("example count = %d, want %d", len(got), len(tc.want))
			}
			examples := contractToolExamples()
			for _, name := range tc.want {
				if !reflect.DeepEqual(got[name], examples[name].Request) {
					t.Errorf("missing or changed canonical request for %q", name)
				}
			}
		})
	}
}
