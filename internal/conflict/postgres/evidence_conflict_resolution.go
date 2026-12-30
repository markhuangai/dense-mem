package postgres

import (
	"context"
	"github.com/markhuangai/dense-mem/internal/conflict/postgres/casewrite"
	"gorm.io/gorm"
)

func (r *Store) ResolveEvidenceConflict(ctx context.Context, input EvidenceConflictResolutionInput) (*EvidenceConflictCaseRecord, error) {
	return casewrite.ResolveEvidenceConflict(ctx, input, func(ctx context.Context, fn func(*gorm.DB) error) error {
		return r.withActiveTeam(ctx, input.TeamID, fn)
	})
}
