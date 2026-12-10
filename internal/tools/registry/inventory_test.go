package registry

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	recallapp "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func TestInventoryContractIsBoundedAndReadOnly(t *testing.T) {
	tool, err := requireTool(toolMap(t), ToolListEvidence)
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, tool.RequiredScopes)
	for _, input := range []map[string]any{
		{"space": "private"},
		{"space": "team_shared", "page_size": 50, "cursor": uuid.NewString()},
	} {
		require.NoError(t, ValidateContractInput(tool, input, []string{"read"}))
	}
	for _, input := range []map[string]any{
		{},
		{"space": "other"},
		{"space": "private", "page_size": 0},
		{"space": "private", "page_size": 51},
		{"space": "private", "cursor": ""},
		{"space": "private", "cursor": uuid.Nil.String()},
		{"space": "private", "cursor": "11111111-1111-1111-1111-11111111111A"},
		{"space": "private", "team_id": uuid.NewString()},
		{"space": "private", "sort": "created_at"},
	} {
		require.Error(t, ValidateContractInput(tool, input, []string{"read"}))
	}
	require.Error(t, ValidateContractInput(tool, map[string]any{"space": "private"}, nil))
	entry := map[string]any{
		"evidence_id": uuid.NewString(), "created_at": "2026-12-05T00:00:00Z",
		"preview": strings.Repeat("界", 256), "preview_truncated": true,
	}
	output := map[string]any{"space": "private", "evidence": []any{entry}}
	require.NoError(t, ValidateInput(Tool{InputSchema: tool.OutputSchema}, output))
	entry["preview"] = strings.Repeat("界", 257)
	require.Error(t, ValidateInput(Tool{InputSchema: tool.OutputSchema}, output))
}

func TestInventoryBindingUsesAuthenticatedServiceAndTypedErrors(t *testing.T) {
	reg, err := BuildActive(Dependencies{
		RecallBindings: RecallBindings{Inventory: recallapp.NewInventoryService(nil, nil)},
	})
	require.NoError(t, err)
	tool, ok := reg.Get(ToolListEvidence)
	require.True(t, ok)
	require.NotNil(t, tool.Invoke)
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{Grants: []string{"read"}})
	_, err = tool.Invoke(ctx, "ignored-caller", map[string]any{"space": "private"})
	require.ErrorIs(t, err, recallcontract.ErrInventoryAccessDenied)
	data := ActionableErrorData(ctx, ToolListEvidence, err)
	require.Equal(t, "authorization_required", data["reason_code"])
	invalid := map[string]any{"space": "private", "cursor": "11111111-1111-1111-1111-11111111111A"}
	require.NotEmpty(t, ValidateContractInputIssues(tool, invalid, []string{"read"}).Issues)
	_, err = tool.Invoke(ctx, "ignored-caller", invalid)
	require.Error(t, err)
}
