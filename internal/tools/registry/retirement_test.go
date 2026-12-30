package registry

import (
	"testing"

	"github.com/markhuangai/dense-mem/internal/domain"
	recall "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/stretchr/testify/require"
)

func TestRetiredDreamToolsAndHypothesisInputsAreAbsent(t *testing.T) {
	reg, err := BuildActive(Dependencies{})
	require.NoError(t, err)
	for _, name := range []string{"list_dreams", "get_dream", "resolve_dream_feedback", "eval_run_dream_cycle"} {
		_, present := reg.Get(name)
		require.False(t, present, name)
	}
	tool, present := reg.Get(ToolRecallMemory)
	require.True(t, present)
	require.NotContains(t, schemaProperties(tool.OutputSchema), "related_hypotheses")
	require.Error(t, ValidateContractInput(tool, map[string]any{"query": "memory", "include_hypotheses": true}, []string{"read"}))
	_, present = reg.Get("submit_recall_session_feedback")
	require.False(t, present)
	require.NotContains(t, ContractToolNames(), "submit_recall_session_feedback")
	require.NotContains(t, schemaProperties(tool.OutputSchema), "suggested_actions")
	degradation := schemaProperties(tool.OutputSchema)["degradations"]["items"].(map[string]any)
	require.ElementsMatch(t, []string{"evidence", "topics"}, schemaProperties(degradation)["frontier"]["enum"])
}

func TestRetiredMemoryPackToolsAreAbsent(t *testing.T) {
	reg, err := BuildActive(Dependencies{})
	require.NoError(t, err)
	for _, name := range []string{"export_memory_pack", "find_memory_pack_candidates", "inspect_memory_pack", "import_memory_pack", "rollback_memory_pack_import"} {
		_, present := reg.Get(name)
		require.False(t, present, name)
		require.NotContains(t, ContractToolNames(), name)
	}
	require.Equal(t, "dense-mem.v2.8.0", domain.ContractVersion)
}

func TestRecallDoesNotPromptForOptionalFeedback(t *testing.T) {
	output := recallContractOutput(&recall.RecallResult{RecallID: "rec-1"})
	require.NotContains(t, output, "related_hypotheses")
	require.NotContains(t, output, "suggested_actions")
	require.Equal(t, "dense-mem.v2.8.0", domain.ContractVersion)
}
