package handler

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	recallapp "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
)

type inventoryProgressRepository struct {
	err error
}

func (r inventoryProgressRepository) ListEvidence(_ context.Context, input recallcontract.InventoryInput) (*recallcontract.InventoryResult, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &recallcontract.InventoryResult{
		Space: input.Space.Kind,
		Evidence: []recallcontract.InventoryEntry{{
			EvidenceID: "22222222-2222-2222-2222-222222222222",
			CreatedAt:  time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
			Preview:    "inventory-preview-must-stay-in-result", PreviewTruncated: false,
		}},
	}, nil
}

func TestMCPHandlerInventoryProgressDeliversActualServiceStages(t *testing.T) {
	for _, fails := range []bool{false, true} {
		name := "success"
		var backendErr error
		if fails {
			name = "read failure"
			backendErr = errors.New("inventory-backend-error-must-stay-private")
		}
		t.Run(name, func(t *testing.T) {
			service := recallapp.NewInventoryService(inventoryProgressRepository{err: backendErr}, nil)
			reg, err := registry.BuildActive(registry.Dependencies{
				RecallBindings: registry.RecallBindings{Inventory: service},
			})
			require.NoError(t, err)
			tool, ok := reg.Get(registry.ToolListEvidence)
			require.True(t, ok)
			cursor := "11111111-1111-1111-1111-111111111111"
			server := newProgressHTTPServer(t, nil, func(ctx context.Context, caller string, input map[string]any) (map[string]any, error) {
				return tool.Invoke(ctx, caller, input)
			})
			response := progressHTTPCall(t, server.URL, "2026-07-28", "text/event-stream", "9007199254740993", registry.ToolListEvidence, "1")
			defer response.Body.Close()
			frames := decodeProgressFrames(t, response.Body)
			wanted := []string{"Validating input", "Reading authorized Evidence", "Preparing result"}
			if fails {
				wanted = wanted[:2]
			}
			require.Len(t, frames, len(wanted)+1)
			for i, message := range wanted {
				frame := frames[i]
				require.Equal(t, "notifications/progress", frame.Method)
				require.JSONEq(t, "9007199254740993", string(frame.Params.Token))
				require.Equal(t, i+1, frame.Params.Progress)
				require.Equal(t, message, frame.Params.Message)
				require.NotContains(t, frame.Params.Message, cursor)
				require.NotContains(t, frame.Params.Message, "inventory-preview")
				require.NotContains(t, frame.Params.Message, "inventory-backend-error")
				require.Empty(t, frame.Result)
			}
			terminal := frames[len(frames)-1]
			require.JSONEq(t, "1", string(terminal.ID))
			require.Empty(t, terminal.Method)
			require.NotContains(t, string(terminal.Result), "inventory-backend-error-must-stay-private")
			var result struct {
				IsError           bool `json:"isError"`
				StructuredContent struct {
					Code       string `json:"code"`
					ReasonCode string `json:"reason_code"`
					Retryable  bool   `json:"retryable"`
				} `json:"structuredContent"`
			}
			require.NoError(t, json.Unmarshal(terminal.Result, &result))
			require.Equal(t, fails, result.IsError)
			if fails {
				require.Equal(t, "provider_unavailable", result.StructuredContent.Code)
				require.Equal(t, "read_unavailable", result.StructuredContent.ReasonCode)
				require.True(t, result.StructuredContent.Retryable)
			} else {
				require.Contains(t, string(terminal.Result), "inventory-preview-must-stay-in-result")
			}
		})
	}
}
