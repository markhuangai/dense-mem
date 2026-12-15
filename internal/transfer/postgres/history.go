package postgres

import (
	"context"
	"encoding/json"
	"unicode"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func historyToken(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if character > unicode.MaxASCII || !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '_' || character == '-' || character == '.') {
			return false
		}
	}
	return true
}

func importHistoryTx(tx *gorm.DB, job transfer.Job, row json.RawMessage) error {
	var source struct {
		ID         uuid.UUID       `json:"id"`
		TeamID     uuid.UUID       `json:"team_id"`
		Timestamp  json.RawMessage `json:"timestamp"`
		Operation  string          `json:"operation"`
		EntityType string          `json:"entity_type"`
		EntityID   string          `json:"entity_id"`
		Actor      *uuid.UUID      `json:"actor_profile_id"`
		Space      *uuid.UUID      `json:"memory_space_id"`
	}
	if err := json.Unmarshal(row, &source); err != nil {
		return transfer.ErrIntegrity
	}
	if source.ID == uuid.Nil || source.TeamID != job.Review.Inventory.TeamID || !historyToken(source.Operation) || !historyToken(source.EntityType) {
		return transfer.ErrIntegrity
	}
	entityID := ""
	if parsed, err := uuid.Parse(source.EntityID); err == nil {
		entityID = parsed.String()
	}
	var timestamp string
	if err := json.Unmarshal(source.Timestamp, &timestamp); err != nil {
		return transfer.ErrIntegrity
	}
	actor := ""
	if source.Actor != nil {
		actor = source.Actor.String()
	}
	return tx.Exec(`INSERT INTO team_transfer_history(job_id,source_event_id,team_id,occurred_at,operation,entity_type,entity_id,actor_reference,memory_space_id,entity_reference_omitted)
		VALUES(?,?,?,?::timestamptz,?,?,?,?,?,?)`, job.ID, source.ID, source.TeamID, timestamp, source.Operation, source.EntityType, entityID, actor, source.Space, entityID == "" && source.EntityID != "").Error
}

func (r *store) History(ctx context.Context, jobID uuid.UUID, limit, offset int) ([]transfer.HistoryEntry, error) {
	if limit < 1 || limit > 100 || offset < 0 || offset > int(transfer.MaxTeamRows) {
		return nil, transfer.ErrInvalid
	}
	result := []transfer.HistoryEntry{}
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, jobID, false)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || !job.Activated {
			return transfer.ErrConflict
		}
		return tx.Raw(`SELECT source_event_id,team_id,occurred_at,operation,entity_type,entity_id,
			NULLIF(actor_reference,'')::uuid AS actor_id,memory_space_id,entity_reference_omitted
			FROM team_transfer_history WHERE job_id=? ORDER BY occurred_at DESC,source_event_id DESC LIMIT ? OFFSET ?`, jobID, limit, offset).Scan(&result).Error
	})
	return result, storageError(err)
}
