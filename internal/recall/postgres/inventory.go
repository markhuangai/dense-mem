package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
)

var _ recallcontract.InventoryRepository = (*Store)(nil)

func (r *Store) ListEvidence(ctx context.Context, input recallcontract.InventoryInput) (*recallcontract.InventoryResult, error) {
	if err := input.Request.Validate(); err != nil {
		return nil, err
	}
	if input.TeamID == uuid.Nil || input.Space.ID == uuid.Nil || input.Space.Generation < 1 || input.Space.Kind != input.Request.Space {
		return nil, recallcontract.ErrInventoryAccessDenied
	}
	result := &recallcontract.InventoryResult{Space: input.Space.Kind, Evidence: []recallcontract.InventoryEntry{}}
	err := r.withTeamTx(ctx, input.TeamID.String(), func(tx *gorm.DB) error {
		statement, parameters := inventoryStatement(input)
		rows, err := tx.WithContext(ctx).Raw(statement, parameters...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var entry recallcontract.InventoryEntry
			if err := rows.Scan(&entry.EvidenceID, &entry.CreatedAt, &entry.Preview, &entry.PreviewTruncated); err != nil {
				return err
			}
			if len(result.Evidence) == input.Request.Limit() {
				result.NextCursor = result.Evidence[len(result.Evidence)-1].EvidenceID
				break
			}
			result.Evidence = append(result.Evidence, entry)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("recall: list evidence: %w", err)
	}
	return result, nil
}

func inventoryStatement(input recallcontract.InventoryInput) (string, []any) {
	filter, args := recallEvidenceEligibility(RecallEvidenceInput{
		TeamID: input.TeamID.String(), SpaceID: input.Space.ID.String(), SpaceKind: string(input.Space.Kind),
	}, "fragment", false)
	parameters := []any{recallcontract.InventoryPreviewRunes, recallcontract.InventoryPreviewRunes, input.TeamID, input.Space.Generation, input.Space.ID}
	parameters = append(parameters, args...)
	if input.Request.Cursor != "" {
		filter += " AND fragment.fragment_id > ?::uuid"
		parameters = append(parameters, input.Request.Cursor)
	}
	parameters = append(parameters, input.Request.Limit()+1)
	return `SELECT fragment.fragment_id::text, fragment.created_at,
		left(fragment.content, ?), char_length(fragment.content) > ?
		FROM evidence_fragments AS fragment
		WHERE fragment.team_id = ?::uuid AND fragment.space_generation = ?
		AND (SELECT dense_mem_space_allowed(?::uuid))
		` + filter + ` ORDER BY fragment.fragment_id ASC LIMIT ?`, parameters
}
