package registry

import (
	"context"

	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
)

func bindInventoryTool(tool Tool, deps Dependencies) Tool {
	if tool.Name != ToolListEvidence {
		return tool
	}
	tool.Invoke = func(ctx context.Context, _ string, input map[string]any) (map[string]any, error) {
		if deps.RecallBindings.Inventory == nil {
			return nil, ErrToolUnavailable
		}
		if err := validateBindingInput(ctx, tool, input); err != nil {
			return nil, err
		}
		var req recallcontract.InventoryRequest
		if err := remapInput(input, &req); err != nil {
			return nil, recallcontract.ErrInventoryInvalidInput
		}
		result, err := deps.RecallBindings.Inventory.ListEvidence(ctx, req)
		if err != nil {
			return nil, err
		}
		return structToMap(result)
	}
	return tool
}

func inventoryInputSchema() map[string]any {
	cursor := uuidStringSchema("Canonical lowercase nonzero UUID boundary from next_cursor. It grants no access or snapshot.")
	cursor["pattern"] = "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"
	return contractInput([]string{"space"}, map[string]any{
		"space":     schemaEnum([]string{"private", "team_shared"}),
		"page_size": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 20},
		"cursor":    cursor,
	})
}

func inventoryOutputSchema() map[string]any {
	entry := closedObject([]string{"evidence_id", "created_at", "preview", "preview_truncated"}, map[string]any{
		"evidence_id":       uuidStringSchema("Canonical Evidence ID."),
		"created_at":        map[string]any{"type": "string", "format": "date-time"},
		"preview":           schemaString("Exact first up to 256 Unicode code points. Trace provides exact text and provenance within requested budgets.", recallcontract.InventoryPreviewRunes),
		"preview_truncated": map[string]any{"type": "boolean"},
	})
	return closedObject([]string{"space", "evidence"}, map[string]any{
		"space":       schemaEnum([]string{"private", "team_shared"}),
		"evidence":    array(entry, 0, 50),
		"next_cursor": uuidStringSchema("Present only if another eligible row exists. Pass as cursor with the same space."),
	})
}

func validateInventoryInput(input map[string]any) error {
	var req recallcontract.InventoryRequest
	if err := remapInput(input, &req); err != nil {
		return recallcontract.ErrInventoryInvalidInput
	}
	return req.Validate()
}
