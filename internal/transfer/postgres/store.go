package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type store struct {
	db                   *gorm.DB
	rls                  storage.RLSHelper
	rebuildConfiguration func(context.Context) (transfer.RebuildConfiguration, error)
	searchOwners         []transferSearchOwner
	privacyOwner         transferPrivacyOwner
	settings             transferTeamSettings
	accessOwner          transferAccessOwner
}

type transferAccessOwner interface {
	CheckTeamTransferDirectoryTx(context.Context, *gorm.DB, uuid.UUID, func(string) bool) (string, bool, error)
	TeamTransferOAuthAmbiguousTx(context.Context, *gorm.DB, uuid.UUID) (bool, error)
	TeamTransferProviderReadinessTx(context.Context, *gorm.DB, uuid.UUID) (bool, bool, string, error)
}

type transferTeamSettings interface {
	GetPrivateMemorySettings(context.Context) (*domain.PrivateMemoryConfigSettings, error)
	GetTopicMaintenanceSettings(context.Context) (*domain.TopicMaintenanceSettings, error)
	GetTelemetryPricingSettings(context.Context) (*domain.TelemetryPricingConfigSettings, error)
	PrepareTeamTransferOverride(map[string]domain.AppConfigEntry, string, *int) (map[string]string, error)
	PrivateMemoryConfigFromEntries(map[string]domain.AppConfigEntry) (domain.PrivateMemoryRuntimeConfig, error)
}

type transferSearchOwner interface {
	TransferSearchPlanTx(context.Context, *gorm.DB, string, search.ActiveSearchContract) ([]search.TransferDocument, error)
	PublishTransferSearchTx(context.Context, *gorm.DB, search.ActiveSearchContract, search.TransferDocument, []float32) error
}

var _ transfer.Repository = (*store)(nil)
var _ transfer.RebuildRepository = (*store)(nil)

func NewStore(db *gorm.DB, rls storage.RLSHelper) *store { return &store{db: db, rls: rls} }

func (r *store) WithRebuildConfiguration(configuration func(context.Context) (transfer.RebuildConfiguration, error)) *store {
	r.rebuildConfiguration = configuration
	return r
}

func (r *store) WithSearchOwners(owners ...transferSearchOwner) *store {
	r.searchOwners = owners
	return r
}

func (r *store) WithTeamSettings(settings transferTeamSettings) *store {
	r.settings = settings
	return r
}

func (r *store) WithAccessOwner(owner transferAccessOwner) *store { r.accessOwner = owner; return r }

func marshal(value any) ([]byte, error) { return json.Marshal(value) }

func storageError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, gorm.ErrRecordNotFound) {
		return transfer.ErrNotFound
	}
	var postgresError *pq.Error
	var pgxError *pgconn.PgError
	var code, constraint string
	if errors.As(err, &pgxError) {
		code, constraint = pgxError.Code, pgxError.ConstraintName
	} else if errors.As(err, &postgresError) {
		code, constraint = string(postgresError.Code), postgresError.Constraint
	} else {
		return err
	}
	kind := transfer.ErrIntegrity
	switch code {
	case "23505", "23503", "23514", "55000":
		kind = transfer.ErrConflict
	case "55P03", "40P01", "40001", "08006", "53300", "57P01", "57P02", "57P03":
		kind = transfer.ErrStorageUnavailable
	}
	return &persistenceFailure{kind: kind, code: code, constraint: constraint}
}

type persistenceFailure struct {
	kind             error
	code, constraint string
}

func (e *persistenceFailure) Error() string {
	return "transfer persistence " + e.code + " " + e.constraint
}
func (e *persistenceFailure) Unwrap() error { return e.kind }

func (r *store) Identity(ctx context.Context) (*transfer.PrivateIdentity, error) {
	var identity *transfer.PrivateIdentity
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(28130001)").Error; err != nil {
			return err
		}
		var raw, signing, encryption []byte
		err := tx.Raw("SELECT public_identity,signing_key,encryption_key FROM team_transfer_identity WHERE singleton").Row().Scan(&raw, &signing, &encryption)
		if errors.Is(err, sql.ErrNoRows) {
			generated, err := transfer.GenerateIdentity()
			if err != nil {
				return err
			}
			var existing bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_pairings)").Row().Scan(&existing); err != nil {
				return err
			}
			if existing {
				return transfer.ErrIntegrity
			}
			raw, err = marshal(generated.Public)
			if err != nil {
				return err
			}
			encryption, err = x509.MarshalECPrivateKey(generated.EncryptionKey)
			if err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO team_transfer_identity(installation_id,public_identity,signing_key,encryption_key) VALUES(?,?::jsonb,?,?)", generated.Public.ID, string(raw), []byte(generated.SigningKey), encryption).Error; err != nil {
				return err
			}
			identity = generated
			return nil
		}
		if err != nil {
			return err
		}
		var public transfer.Identity
		if err := json.Unmarshal(raw, &public); err != nil {
			return err
		}
		if len(signing) != ed25519.PrivateKeySize || transfer.ValidateIdentity(public) != nil {
			return transfer.ErrIntegrity
		}
		private, err := x509.ParseECPrivateKey(encryption)
		if err != nil {
			return transfer.ErrIntegrity
		}
		identity = &transfer.PrivateIdentity{Public: public, SigningKey: ed25519.PrivateKey(signing), EncryptionKey: (*ecdsa.PrivateKey)(private)}
		return transfer.ValidatePrivateIdentity(identity)
	})
	return identity, storageError(err)
}

func (r *store) CreatePairing(ctx context.Context, pairing transfer.Pairing) error {
	body, err := marshal(pairing)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(?,?,?::jsonb,?)", pairing.Request.ID, pairing.Direction, string(body), pairing.ExpiresAt).Error; err != nil {
			return err
		}
		return auditTransferTx(ctx, tx, "transfer_pairing_created", transferAuditScope{Actor: pairing.Actor, PairingID: pairing.Request.ID, PeerID: pairing.Request.Destination.ID, ExpiresAt: pairing.ExpiresAt})
	}))
}

func (r *store) ApprovePairing(ctx context.Context, pairing transfer.Pairing, teams []uuid.UUID) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		seen := map[uuid.UUID]bool{}
		for _, team := range teams {
			if team == uuid.Nil || seen[team] {
				return transfer.ErrInvalid
			}
			seen[team] = true
			var unresolved bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_copies WHERE team_id=? AND state<>'disposed') OR EXISTS(SELECT 1 FROM team_transfer_privacy_operations operation JOIN team_transfer_jobs job ON job.id=operation.job_id WHERE job.team_id=? AND operation.phase<>'completed')", team, team).Row().Scan(&unresolved); err != nil {
				return err
			}
			if unresolved {
				return transfer.ErrBlocked
			}
			if err := tx.Exec("SELECT set_config('app.current_team_id',?,true)", team.String()).Error; err != nil {
				return err
			}
			var name string
			if err := tx.Raw("SELECT name FROM teams WHERE id=? AND status='active' AND deleted_at IS NULL FOR SHARE", team).Row().Scan(&name); err != nil {
				return err
			}
			reference, err := transfer.RandomChallenge()
			if err != nil {
				return err
			}
			pairing.Choices = append(pairing.Choices, transfer.Choice{Reference: reference, Name: name})
		}
		if err := tx.Exec("SELECT set_config('app.current_team_id','',true)").Error; err != nil {
			return err
		}
		body, err := marshal(pairing)
		if err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(?,?,?::jsonb,?)", pairing.Request.ID, "source", string(body), pairing.ExpiresAt).Error; err != nil {
			return err
		}
		for index, team := range teams {
			if err := tx.Exec("INSERT INTO team_transfer_choices(pairing_id,reference,team_id) VALUES(?,?,?)", pairing.Request.ID, pairing.Choices[index].Reference, team).Error; err != nil {
				return err
			}
		}
		return auditTransferTx(ctx, tx, "transfer_preview_authorized", transferAuditScope{Actor: pairing.Actor, PairingID: pairing.Request.ID, PeerID: pairing.Request.Destination.ID, ExpiresAt: pairing.ExpiresAt})
	}))
}

func pairingTx(tx *gorm.DB, id uuid.UUID, lock bool) (*transfer.Pairing, error) {
	query := "SELECT body,revoked,expires_at FROM team_transfer_pairings WHERE id=?"
	if lock {
		query += " FOR UPDATE"
	}
	var raw []byte
	var pairing transfer.Pairing
	if err := tx.Raw(query, id).Row().Scan(&raw, &pairing.Revoked, &pairing.ExpiresAt); err != nil {
		return nil, err
	}
	revoked, expires := pairing.Revoked, pairing.ExpiresAt
	if err := json.Unmarshal(raw, &pairing); err != nil {
		return nil, err
	}
	pairing.Revoked, pairing.ExpiresAt = revoked, expires
	return &pairing, nil
}

func (r *store) GetPairing(ctx context.Context, id uuid.UUID) (*transfer.Pairing, error) {
	var result *transfer.Pairing
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; result, err = pairingTx(tx, id, false); return err })
	return result, storageError(err)
}

func (r *store) RevokePairing(ctx context.Context, actor transfer.Actor, id uuid.UUID) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		result := tx.Exec("UPDATE team_transfer_pairings SET revoked=true WHERE id=? AND NOT revoked", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			if _, err := pairingTx(tx, id, false); err != nil {
				return err
			}
			return nil
		}
		return auditTransferTx(ctx, tx, "transfer_preview_revoked", transferAuditScope{Actor: actor, PairingID: id})
	}))
}

func (r *store) PinSource(ctx context.Context, id uuid.UUID, actor transfer.Actor, source transfer.Identity) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		pairing, err := pairingTx(tx, id, true)
		if err != nil {
			return err
		}
		if pairing.Direction != "destination" || pairing.Revoked || !transfer.SameActor(actor, pairing.Actor) || (pairing.Source != nil && pairing.Source.Fingerprint != source.Fingerprint) {
			return transfer.ErrDenied
		}
		pairing.Source, pairing.Verified = &source, true
		body, err := marshal(pairing)
		if err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_pairings SET body=?::jsonb WHERE id=?", string(body), id).Error; err != nil {
			return err
		}
		return auditTransferTx(ctx, tx, "transfer_source_pinned", transferAuditScope{Actor: actor, PairingID: id, PeerID: source.ID})
	}))
}

func resolveChoiceTx(tx *gorm.DB, id uuid.UUID, reference string) (uuid.UUID, error) {
	var team uuid.UUID
	err := tx.Raw("SELECT c.team_id FROM team_transfer_choices c JOIN team_transfer_pairings p ON p.id=c.pairing_id WHERE c.pairing_id=? AND c.reference=? AND NOT p.revoked AND p.expires_at>clock_timestamp()", id, reference).Row().Scan(&team)
	return team, err
}

func (r *store) ResolveChoice(ctx context.Context, id uuid.UUID, reference string) (uuid.UUID, error) {
	var team uuid.UUID
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; team, err = resolveChoiceTx(tx, id, reference); return err })
	return team, storageError(err)
}

func (r *store) AcceptNonce(ctx context.Context, pairing, nonce uuid.UUID, expires time.Time) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM team_transfer_nonces WHERE expires_at<clock_timestamp()-interval '2 minutes'").Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO team_transfer_nonces(pairing_id,nonce,expires_at) VALUES(?,?,?)", pairing, nonce, expires).Error
	}))
}

func (r *store) SaveReview(ctx context.Context, review transfer.Review) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		pairing, err := pairingTx(tx, review.PairingID, true)
		if err != nil {
			return err
		}
		if !transfer.SameActor(pairing.Actor, review.Actor) || pairing.Revoked {
			return transfer.ErrDenied
		}
		if err := tx.Exec("UPDATE team_transfer_reviews SET superseded=true WHERE pairing_id=? AND NOT superseded", review.PairingID).Error; err != nil {
			return err
		}
		body, err := marshal(review)
		if err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO team_transfer_reviews(id,pairing_id,version,actor_reference,body,expires_at) VALUES(?,?,?,?,?::jsonb,?)", review.ID, review.PairingID, review.Version, review.Actor.Reference, string(body), review.ExpiresAt).Error; err != nil {
			return err
		}
		return auditTransferTx(ctx, tx, "transfer_review_created", transferAuditScope{Actor: review.Actor, PairingID: review.PairingID, ReviewID: review.ID, TeamID: review.Inventory.TeamID, PeerID: review.Source.ID, ExpiresAt: review.ExpiresAt})
	}))
}

func reviewTx(tx *gorm.DB, id uuid.UUID, lock bool) (*transfer.Review, error) {
	query := "SELECT body FROM team_transfer_reviews WHERE id=? AND NOT superseded"
	if lock {
		query += " FOR UPDATE"
	}
	var raw []byte
	if err := tx.Raw(query, id).Row().Scan(&raw); err != nil {
		return nil, err
	}
	var review transfer.Review
	if err := json.Unmarshal(raw, &review); err != nil {
		return nil, err
	}
	return &review, nil
}

func (r *store) GetReview(ctx context.Context, id uuid.UUID) (*transfer.Review, error) {
	var review *transfer.Review
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; review, err = reviewTx(tx, id, false); return err })
	return review, storageError(err)
}

func jobTx(tx *gorm.DB, id uuid.UUID, lock bool) (*transfer.Job, error) {
	if lock {
		if err := lockJobStateTx(tx, id); err != nil {
			return nil, err
		}
	}
	query := "SELECT body,phase,prepared_receipt,decision,worker_id,generation,lease_until,next_attempt_at,expires_at,created_at,updated_at FROM team_transfer_jobs WHERE id=?"
	if lock {
		query += " FOR UPDATE"
	}
	var raw []byte
	var state transfer.Job
	if err := tx.Raw(query, id).Row().Scan(&raw, &state.Phase, &state.PreparedReceipt, &state.Decision, &state.LeaseOwner, &state.LeaseGeneration, &state.LeaseUntil, &state.NextAttemptAt, &state.ExpiresAt, &state.CreatedAt, &state.UpdatedAt); err != nil {
		return nil, err
	}
	var job transfer.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	job.Phase, job.PreparedReceipt, job.Decision = state.Phase, state.PreparedReceipt, state.Decision
	job.LeaseOwner, job.LeaseGeneration, job.LeaseUntil = state.LeaseOwner, state.LeaseGeneration, state.LeaseUntil
	job.NextAttemptAt, job.ExpiresAt, job.CreatedAt, job.UpdatedAt = state.NextAttemptAt, state.ExpiresAt, state.CreatedAt, state.UpdatedAt
	return &job, nil
}

func (r *store) GetJob(ctx context.Context, id uuid.UUID) (*transfer.Job, error) {
	var job *transfer.Job
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; job, err = jobTx(tx, id, false); return err })
	return job, storageError(err)
}

func saveJobTx(tx *gorm.DB, job transfer.Job, acting ...transfer.Actor) error {
	previous, err := jobTx(tx, job.ID, false)
	if err != nil {
		return err
	}
	body, err := marshal(job)
	if err != nil {
		return err
	}
	updated := tx.Exec(`UPDATE team_transfer_jobs SET phase=?,body=?::jsonb,prepared_receipt=?,decision=?,expires_at=?,updated_at=clock_timestamp() WHERE id=?
        AND (NULLIF(current_setting('app.transfer_worker_generation',true),'') IS NULL OR
            (worker_id=current_setting('app.transfer_worker_id',true) AND generation=NULLIF(current_setting('app.transfer_worker_generation',true),'')::bigint AND lease_until>clock_timestamp()))`, job.Phase, string(body), job.PreparedReceipt, job.Decision, job.ExpiresAt, job.ID)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return transfer.ErrLeaseLost
	}
	event := ""
	switch {
	case job.LastReason == "source_reopened" && previous.LastReason != "source_reopened":
		event = "transfer_source_reopened"
	case job.Activated && !previous.Activated:
		event = "transfer_activated"
	case job.RebuildApproved != previous.RebuildApproved && job.RebuildApproved != "":
		event = "transfer_rebuild_approved"
	case !job.ExpiresAt.Equal(previous.ExpiresAt):
		event = "transfer_authority_renewed"
	case job.Review.ID != previous.Review.ID:
		event = "transfer_review_reapproved"
	case job.Phase != previous.Phase:
		event = "transfer_phase_changed"
	}
	if event == "" {
		return nil
	}
	scope := jobAuditScope(job)
	scope.PreviousPhase = previous.Phase
	if len(acting) > 0 {
		scope.Actor = acting[0]
	}
	return auditTransferTx(tx.Statement.Context, tx, event, scope)
}

func insertJobTx(tx *gorm.DB, job transfer.Job) error {
	body, err := marshal(job)
	if err != nil {
		return err
	}
	if err := tx.Exec("INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at) VALUES(?,?,?,?,?,?::jsonb,?)", job.ID, job.PairingID, job.Review.Inventory.TeamID, job.Direction, job.Phase, string(body), job.ExpiresAt).Error; err != nil {
		return err
	}
	event := "transfer_import_confirmed"
	if job.Direction == "source" {
		event = "transfer_confirmation_received"
	}
	return auditTransferTx(tx.Statement.Context, tx, event, jobAuditScope(job))
}

func (r *store) ListJobs(ctx context.Context, limit, offset int) ([]transfer.Job, error) {
	result := []transfer.Job{}
	if limit < 1 || limit > 100 || offset < 0 || offset > 500000 {
		return nil, transfer.ErrInvalid
	}
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		var ids []uuid.UUID
		if err := tx.Raw("SELECT id FROM team_transfer_jobs ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?", limit, offset).Scan(&ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			job, err := jobTx(tx, id, false)
			if err != nil {
				return err
			}
			result = append(result, *job)
		}
		return nil
	})
	return result, storageError(err)
}

func confirmationReceiptTx(tx *gorm.DB, actor transfer.Actor, confirmation transfer.Confirmation) (*transfer.Job, error) {
	body, err := marshal(confirmation)
	if err != nil {
		return nil, err
	}
	var id uuid.UUID
	var requestHash string
	err = tx.Raw("SELECT job_id,request_hash FROM team_transfer_start_receipts WHERE actor_reference=? AND operation_id=?", actor.Reference, confirmation.OperationID).Row().Scan(&id, &requestHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if requestHash != transfer.Digest(body) {
		return nil, transfer.ErrConflict
	}
	job, err := jobTx(tx, id, false)
	if err == nil && !transfer.SameActor(actor, job.Actor) {
		return nil, transfer.ErrDenied
	}
	return job, err
}

func (r *store) ConfirmationReceipt(ctx context.Context, actor transfer.Actor, confirmation transfer.Confirmation) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		result, err = confirmationReceiptTx(tx, actor, confirmation)
		return err
	})
	return result, storageError(err)
}

func (r *store) Confirm(ctx context.Context, actor transfer.Actor, review transfer.Review, confirmation transfer.Confirmation) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		pairing, err := pairingTx(tx, review.PairingID, true)
		if err != nil {
			return err
		}
		existing, err := confirmationReceiptTx(tx, actor, confirmation)
		if err != nil {
			return err
		}
		if existing != nil {
			result = existing
			return nil
		}
		current, err := reviewTx(tx, review.ID, true)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Row().Scan(&now); err != nil {
			return err
		}
		if current.Version != review.Version {
			return transfer.ErrStale
		}
		if err := transfer.ValidateConfirmation(actor, *current, confirmation, now); err != nil {
			return err
		}
		if err := lockTransferReservationsTx(tx); err != nil {
			return err
		}
		if err := compareReservedTx(tx, review.PairingID, pairing.Request.Challenge, review.Inventory.Fingerprint); err != nil {
			return err
		}
		if err := r.recheckIdentityMappingsTx(tx, review.PairingID, pairing.Request.Challenge, review.Inventory.Fingerprint); err != nil {
			return err
		}
		fingerprint, _, findings, err := r.inspectDestinationTx(tx, review.Inventory, review.DestinationName, pairing.Request.Challenge)
		if err != nil {
			return err
		}
		if fingerprint != review.DestinationFingerprint || transfer.ReviewStatus(findings) == "blocked" {
			return transfer.ErrStale
		}
		if err := lockStagingCapacityTx(tx); err != nil {
			return err
		}
		reservation, err := transfer.EstimatedStagingBytes(review.Inventory, review.DestinationSearch.Contract, review.DestinationSearch.RequiresRebuild)
		if err != nil {
			return err
		}
		priorJob, err := destinationStagingJobTx(tx, review.PairingID, review.Inventory.TeamID)
		if err != nil {
			return err
		}
		reserved, err := reservedStagingTx(tx, priorJob)
		if err != nil {
			return err
		}
		if reservation > transfer.MaxStagingBytes || reserved > transfer.MaxStagingBytes-reservation {
			return transfer.ErrBlocked
		}
		job := transfer.Job{ID: uuid.New(), PairingID: review.PairingID, Direction: "destination", Review: review, Actor: actor, StagingReservation: reservation, Phase: transfer.AwaitingSource, ExpiresAt: now.Add(transfer.GrantTTL), CreatedAt: now, UpdatedAt: now}
		var waiting uuid.UUID
		err = tx.Raw("SELECT id FROM team_transfer_jobs WHERE pairing_id=? AND team_id=? AND direction='destination' AND phase='review_required' FOR UPDATE", review.PairingID, review.Inventory.TeamID).Row().Scan(&waiting)
		if err == nil {
			prior, err := jobTx(tx, waiting, true)
			if err != nil {
				return err
			}
			if prior.Review.Choice != review.Choice || prior.Review.Inventory.TeamID != review.Inventory.TeamID || !transfer.SameActor(prior.Actor, actor) {
				return transfer.ErrConflict
			}
			if prior.Manifest != nil && prior.Review.Inventory.Fingerprint != review.Inventory.Fingerprint {
				return transfer.ErrConflict
			}
			job = *prior
			job.Review = review
			job.StagingReservation = reservation
			job.Phase = transfer.AwaitingSource
			job.PeerStepCompleted = false
			job.ExpiresAt = now.Add(transfer.GrantTTL)
			job.Attempts = 0
			job.LastReason = ""
			if job.Manifest != nil {
				job.Manifest.ReviewVersion = review.Version
			}
			if job.RebuildReview != nil {
				job.RebuildReview.Version, err = transfer.RebuildReviewVersion(job, *job.RebuildReview)
				if err != nil {
					return err
				}
				job.RebuildApproved = ""
			}
			if err := saveJobTx(tx, job); err != nil {
				return err
			}
			if err := tx.Exec("UPDATE team_transfer_fences SET invalidated=false,invalidation_reason='',updated_at=clock_timestamp() WHERE job_id=? AND state='staging'", job.ID).Error; err != nil {
				return err
			}
		} else {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := insertJobTx(tx, job); err != nil {
				return err
			}
			fence := tx.Exec(`INSERT INTO team_transfer_fences(team_id,job_id,direction,state) VALUES(?,?,'destination','staging')
				ON CONFLICT(team_id) DO UPDATE SET job_id=EXCLUDED.job_id,direction='destination',state='staging',invalidated=false,invalidation_reason='',updated_at=clock_timestamp()
				WHERE team_transfer_fences.state='aborted' AND EXISTS(SELECT 1 FROM team_transfer_jobs prior WHERE prior.id=team_transfer_fences.job_id AND prior.phase='aborted')
				AND NOT EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=team_transfer_fences.job_id AND copy.state<>'disposed')
				AND NOT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent WHERE intent.job_id=team_transfer_fences.job_id AND intent.phase<>'completed')`, review.Inventory.TeamID, job.ID)
			if fence.Error != nil {
				return fence.Error
			}
			if fence.RowsAffected != 1 {
				return transfer.ErrConflict
			}
		}
		if err := freezeMappingsTx(tx, job); err != nil {
			return err
		}
		body, err := marshal(confirmation)
		if err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO team_transfer_start_receipts(actor_reference,operation_id,review_id,request_hash,job_id) VALUES(?,?,?,?,?)", actor.Reference, confirmation.OperationID, review.ID, transfer.Digest(body), job.ID).Error; err != nil {
			return err
		}
		consumed := tx.Exec("UPDATE team_transfer_reviews SET consumed_by=? WHERE id=? AND consumed_by IS NULL", job.ID, review.ID)
		if consumed.Error != nil {
			return consumed.Error
		}
		if consumed.RowsAffected != 1 {
			return transfer.ErrStale
		}
		result = &job
		scope := jobAuditScope(job)
		scope.OperationID = confirmation.OperationID
		return auditTransferTx(ctx, tx, "transfer_confirmation_recorded", scope)
	})
	return result, storageError(err)
}
