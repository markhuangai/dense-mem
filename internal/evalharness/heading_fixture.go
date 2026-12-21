//go:build integration

package evalharness

import (
	"context"
	"database/sql"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

// PrepareHeadingsForTest runs the production admission boundary without scoring.
func (n *Native) PrepareHeadingsForTest(ctx context.Context) (*sql.Conn, *HeadingMeasurement, error) {
	return n.prepareHeadings(ctx, knowledge.HeadingPolicy)
}
