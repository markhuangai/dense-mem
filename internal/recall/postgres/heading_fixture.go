//go:build integration

package postgres

import (
	"context"

	"gorm.io/gorm"
)

// ScoreExpandedSourcesForTest lets the server fixture measure the real
// organization augmentation query with Remember-published heading vectors.
func ScoreExpandedSourcesForTest(ctx context.Context, tx *gorm.DB, in RecallEvidenceInput, contract *ActiveSearchContract, ids []string) ([]SearchHit, error) {
	return searchRecallExactVectorSources(ctx, tx, in, contract, len(ids), ids)
}
