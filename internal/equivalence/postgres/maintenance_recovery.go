package postgres

import (
	"context"
	"errors"
	"time"

	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
)

func maintenanceFinalizationError(ctx context.Context, claim group.MaintenanceClaim, phase string, started time.Time, err error) error {
	if err == nil {
		return nil
	}
	return &group.MaintenanceFinalizationError{BatchID: claim.ID, RunID: claim.RunID, Phase: phase,
		Duration: time.Since(started), Cause: errors.Join(err, ctx.Err())}
}
