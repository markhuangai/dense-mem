//go:build integration

package evalharness

import (
	"context"
	"database/sql"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

// PrepareHeadingsForTest runs the production admission boundary without scoring.
func (n *Native) PrepareHeadingsForTest(ctx context.Context) (*sql.Conn, *HeadingMeasurement, error) {
	return n.acquireHeadings(ctx, Manifest{HeadingPolicy: knowledge.HeadingPolicy, Operation: "backfill-headings"})
}

func (n *Native) HeadingReadinessForTest(ctx context.Context) (int, string, error) {
	return n.headingReadiness(ctx)
}

func (n *Native) VerifyHeadingsForTest(ctx context.Context, proof HeadingMeasurement) (*sql.Conn, *HeadingMeasurement, error) {
	return n.verifyHeadings(ctx, Manifest{HeadingPolicy: knowledge.HeadingPolicy, ExpectedHeadings: &proof})
}

func (n *Native) FinishFreshHeadingsForTest(ctx context.Context, outputDir string) error {
	return n.finishFreshHeadings(ctx, outputDir)
}

func (h HeadingMeasurement) VerifyFrozenForTest(ctx context.Context, lock *sql.Conn) error {
	return h.verifyFrozen(ctx, lock)
}
