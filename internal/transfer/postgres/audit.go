package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/correlation"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type transferAuditScope struct {
	Actor                                                              transfer.Actor
	PairingID, ReviewID, JobID, TeamID, OperationID, PeerID, ConsentID uuid.UUID
	Phase, PreviousPhase                                               transfer.Phase
	ExpiresAt                                                          time.Time
}

func auditTransferTx(ctx context.Context, tx *gorm.DB, event string, scope transferAuditScope) error {
	metadata := map[string]any{}
	for key, id := range map[string]uuid.UUID{
		"operator_id": scope.Actor.IdentityID, "pairing_id": scope.PairingID,
		"review_id": scope.ReviewID, "job_id": scope.JobID, "selected_team_id": scope.TeamID,
		"operation_id": scope.OperationID, "peer_id": scope.PeerID,
		"rebuild_consent_id": scope.ConsentID,
	} {
		if id != uuid.Nil {
			metadata[key] = id.String()
		}
	}
	role := "transfer_worker"
	if scope.Actor.Class == "sso" || scope.Actor.Class == "token_session" {
		role = scope.Actor.Class
	}
	metadata["operator_class"] = role
	if scope.Phase != "" {
		metadata["phase"] = scope.Phase
	}
	if scope.PreviousPhase != "" {
		metadata["previous_phase"] = scope.PreviousPhase
	}
	if !scope.ExpiresAt.IsZero() {
		metadata["expires_at"] = scope.ExpiresAt.UTC()
	}
	body, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	var team *string
	if scope.TeamID != uuid.Nil {
		var exists bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM teams WHERE id=?)", scope.TeamID).Row().Scan(&exists); err != nil {
			return err
		}
		if exists {
			value := scope.TeamID.String()
			team = &value
		}
	}
	entity, entityType := scope.PairingID, "team_transfer_pairing"
	if scope.ReviewID != uuid.Nil {
		entity, entityType = scope.ReviewID, "team_transfer_review"
	}
	if scope.JobID != uuid.Nil {
		entity, entityType = scope.JobID, "team_transfer"
	}
	correlationID := correlation.FromContext(ctx)
	if correlation.IsClientProvided(ctx) || !correlation.IsSafeClientID(correlationID) {
		correlationID = entity.String()
	}
	return storage.InsertAuditEntryTx(ctx, tx, audit.Entry{
		ID: uuid.NewString(), ProfileID: team, Timestamp: time.Now().UTC(),
		Operation: event, EntityType: entityType, EntityID: entity.String(),
		ActorRole: role, CorrelationID: correlationID, Metadata: body,
	})
}

func jobAuditScope(job transfer.Job) transferAuditScope {
	peer := job.Review.Source.ID
	if job.Direction == "source" {
		peer = job.Review.Destination.ID
	}
	scope := transferAuditScope{Actor: job.Actor, PairingID: job.PairingID, ReviewID: job.Review.ID,
		JobID: job.ID, TeamID: job.Review.Inventory.TeamID, PeerID: peer, Phase: job.Phase, ExpiresAt: job.ExpiresAt}
	if job.RebuildReview != nil {
		scope.ConsentID = job.RebuildReview.ID
	}
	return scope
}
