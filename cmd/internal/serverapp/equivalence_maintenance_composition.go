package serverapp

import (
	"context"
	"log/slog"
	"time"

	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

type equivalenceMaintenanceStore interface {
	contract.MaintenanceRepository
	contract.EquivalenceMaintenanceRepository
	contract.OrganizationRepository
}

type equivalenceMaintenanceSettings interface {
	equivalence.MaintenanceConfigSource
	modelprovider.DecisionSettings
	modelprovider.PromptCacheSource
}

func buildEquivalenceMaintenance(store equivalenceMaintenanceStore, config equivalenceMaintenanceSettings, transport modelprovider.StructuredTransport, decisions modelprovider.DecisionProvider, limits assessor.SemanticAssessmentLimits, model string, timeout, decisionTimeout time.Duration, audit equivalence.MaintenanceAuditPreparer, logger *slog.Logger, diagnostics equivalence.MaintenanceDiagnosticCapture) *equivalence.MaintenanceService {
	return equivalence.NewMaintenanceService(equivalence.MaintenanceDependencies{
		Repository: store, Equivalence: store,
		Decisions: decisions, DecisionSettings: config,
		Config: config, DefaultModel: model,
		ProviderTimeout: timeout, DecisionTimeout: decisionTimeout,
		Audit: audit, Logger: logger,
		Diagnostics: diagnostics,
		Organizer: func(model string, contextWindowTokens int64, accounting assessment.AttemptAccounting) *equivalence.Service {
			configured := limits
			configured.ProviderModel = model
			return equivalence.NewService(store, assessment.NewProviderWithAccounting(transport, model, configured, accounting, int(contextWindowTokens)).WithLogger(logger)).WithCacheSettings(config).WithDiagnostics(diagnostics.Observe, func(ctx context.Context) bool {
				return logger != nil && logger.Enabled(ctx, slog.LevelDebug)
			})
		},
	})
}
