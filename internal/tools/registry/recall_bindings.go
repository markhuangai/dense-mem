package registry

import (
	"context"
	"fmt"

	"github.com/markhuangai/dense-mem/internal/recall"
)

func bindRecallTool(tool Tool, deps Dependencies) Tool {
	if tool.Name != ToolRecallMemory {
		return tool
	}
	tool.Invoke = func(ctx context.Context, _ string, input map[string]any) (map[string]any, error) {
		if deps.RecallBindings.Service == nil {
			return nil, ErrToolUnavailable
		}
		if err := validateBindingInput(ctx, tool, input); err != nil {
			return nil, fmt.Errorf("recall_memory: invalid input: %w", err)
		}
		var req recall.RecallRequest
		if err := remapInput(input, &req); err != nil {
			return nil, fmt.Errorf("recall_memory: invalid input: %w", err)
		}
		res, err := deps.RecallBindings.Service.Recall(ctx, req)
		if err != nil {
			return nil, err
		}
		return recallContractOutput(res), nil
	}
	return tool
}
