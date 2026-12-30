package registry

import (
	"context"
	"errors"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// ContractToolRuntimeOptional reports whether a contract tool may be omitted
// from discovery while its runtime feature is disabled.
func ContractToolRuntimeOptional(name string) bool {
	return name == ToolIngestSession
}

// ErrToolDisabled is returned when a registered tool is unavailable under the
// current runtime feature configuration.
var ErrToolDisabled = errors.New("tool disabled")

// ToolVisible admits only active contract tools to discovery and invocation.
// A custom binding cannot opt in by copying a name alone.
func ToolVisible(ctx context.Context, tool Tool) bool {
	if !IsContractTool(tool) || tool.Visibility != domain.ToolVisibility {
		return false
	}
	if tool.Name == ToolRemember || tool.Name == ToolRetractEvidence {
		actor, ok := requestctx.ActorFromContext(ctx)
		if !ok {
			return false
		}
		access := domain.MemoryCapabilities(actor.Grants, actor.AllowedSpaces)
		return access.Private.Write || access.TeamShared.Write
	}
	if tool.Name == ToolIngestSession {
		return tool.Available != nil && tool.Available(ctx)
	}
	return true
}
