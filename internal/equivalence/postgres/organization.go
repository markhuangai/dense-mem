package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"gorm.io/gorm"
)

func (s *Store) ReadEquivalence(ctx context.Context, teamID string, handles []group.SourceHandle) (group.OrganizationContext, error) {
	if err := requireAutomatic(ctx); err != nil {
		return group.OrganizationContext{}, err
	}
	input, err := group.PrepareOrganizationInput(group.OrganizationInput{OperationKey: "read-context", Sources: handles})
	if err != nil {
		return group.OrganizationContext{}, err
	}
	var result group.OrganizationContext
	err = s.withScope(ctx, teamID, true, func(tx *gorm.DB, fence scope) error {
		var err error
		result, err = s.assessmentContext(tx, fence, input.Sources)
		return err
	})
	return result, err
}

func (s *Store) assessmentContext(tx *gorm.DB, fence scope, handles []group.SourceHandle) (group.OrganizationContext, error) {
	var result group.OrganizationContext
	var err error
	result.Sources, err = organizationSources(tx, fence, handles)
	if err != nil {
		return result, err
	}
	records, err := organizationSourceRecords(tx, fence, handles)
	if err != nil {
		return result, err
	}
	result.Records, err = s.organizationViews(tx, fence, records)
	if err != nil {
		return result, err
	}
	result.Revision, err = catalogRevision(tx, fence)
	return result, err
}

func organizationSourceRecords(tx *gorm.DB, fence scope, handles []group.SourceHandle) ([]group.Record, error) {
	kinds := make([]string, 0, len(handles))
	ids := make([]string, 0, len(handles))
	for _, handle := range handles {
		kinds = append(kinds, string(handle.Kind))
		ids = append(ids, handle.ID)
	}
	rows, err := tx.Raw(`WITH matched AS MATERIALIZED (
		SELECT DISTINCT head.team_id,head.shared_space_id,head.space_generation,head.record_id,head.version,head.kind
		FROM unnest(?::text[],?::text[]) AS source(kind,id)
		JOIN equivalence_source_dependencies AS dependency ON dependency.source_kind=source.kind AND dependency.source_id=source.id
		JOIN equivalence_record_heads AS head ON (head.team_id,head.shared_space_id,head.space_generation,head.record_id,head.version)=
			(dependency.team_id,dependency.shared_space_id,dependency.space_generation,dependency.record_id,dependency.record_version)
		WHERE dependency.team_id=?::uuid AND dependency.shared_space_id=?::uuid AND dependency.space_generation=?
		  AND head.kind='evidence_group'
		ORDER BY head.record_id LIMIT ?
	)
	SELECT revision.body FROM matched
	JOIN LATERAL (
		SELECT body FROM equivalence_revision_records AS record
		WHERE (record.team_id,record.shared_space_id,record.space_generation,record.record_id,record.version,record.kind)=
			(matched.team_id,matched.shared_space_id,matched.space_generation,matched.record_id,matched.version,matched.kind)
		LIMIT 1
	) AS revision ON true
	ORDER BY matched.record_id`, pq.Array(kinds), pq.Array(ids), fence.TeamID, fence.SpaceID, fence.Generation, group.MaxDependencyRecords+1).Rows()
	if err != nil {
		return nil, err
	}
	var records []group.Record
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			rows.Close()
			return nil, err
		}
		record, err := decodeRecord(body)
		if err != nil {
			rows.Close()
			return nil, err
		}
		records = append(records, record)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(records) > group.MaxDependencyRecords {
		return nil, group.ErrContextBound
	}
	return records, nil
}

func organizationSources(tx *gorm.DB, fence scope, handles []group.SourceHandle) ([]group.SourceSnapshot, error) {
	snapshots, err := readSources(tx, fence, handles)
	if err != nil {
		return nil, err
	}
	result := make([]group.SourceSnapshot, 0, len(handles))
	for _, handle := range handles {
		snapshot := snapshots[handle]
		if !snapshot.Eligible || snapshot.SourceHandle != handle {
			snapshot = group.SourceSnapshot{SourceHandle: handle, TeamID: fence.TeamID, SpaceID: fence.SpaceID, Generation: fence.Generation, State: map[string]string{}}
		}
		result = append(result, snapshot)
	}
	return result, nil
}

func decodeOrganization(body []byte) (group.OrganizationReceipt, error) {
	var receipt group.OrganizationReceipt
	if err := jsonstrict.Decode(strings.NewReader(string(body)), &receipt, group.MaxPublicationBytes); err != nil {
		return receipt, err
	}
	return receipt, group.ValidateOrganizationReceipt(receipt)
}

const organizationCatalogLockClass = 25021

func lockOrganizationCatalog(tx *gorm.DB, fence scope) error {
	return timeMaintenanceLock(tx, group.LockWait{Lock: "catalog", TeamID: fence.TeamID}, func() error {
		return tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?::text,?))`, fence.SpaceID, organizationCatalogLockClass).Error
	})
}

func organizationByKey(tx *gorm.DB, fence scope, key string) (group.OrganizationReceipt, bool, error) {
	var body []byte
	err := tx.Raw(`SELECT body FROM evidence_equivalence_outcomes WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND operation_key=?`, fence.TeamID, fence.SpaceID, fence.Generation, key).Row().Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return group.OrganizationReceipt{}, false, nil
	}
	if err != nil {
		return group.OrganizationReceipt{}, false, err
	}
	receipt, err := decodeOrganization(body)
	return receipt, true, err
}

func (s *Store) FindOrganization(ctx context.Context, teamID string, input group.OrganizationInput, identity string) (group.OrganizationResult, bool, error) {
	if err := requireAutomatic(ctx); err != nil {
		return group.OrganizationResult{}, false, err
	}
	input, err := group.PrepareOrganizationInput(input)
	if err != nil {
		return group.OrganizationResult{}, false, err
	}
	hash, err := group.OrganizationInputHash(input, identity)
	if err != nil {
		return group.OrganizationResult{}, false, err
	}
	var result group.OrganizationResult
	found := false
	err = s.withScope(ctx, teamID, false, func(tx *gorm.DB, fence scope) error {
		if err := maintenancePublicationFence(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockOrganizationCatalog(tx, fence); err != nil {
			return err
		}
		receipt, exists, err := organizationByKey(tx, fence, input.OperationKey)
		if err != nil {
			return err
		}
		if exists {
			if receipt.InputHash != hash {
				return group.ErrConflict
			}
			current, err := s.organizationCurrent(tx, fence, receipt)
			if err != nil {
				return err
			}
			result = receipt.Result
			result.Existing = true
			result.Current = current
			found = true
			return nil
		}
		contextData, err := s.assessmentContext(tx, fence, input.Sources)
		if errors.Is(err, group.ErrContextBound) {
			return nil
		}
		if err != nil {
			return err
		}
		contextHash, err := group.OrganizationContextHash(contextData)
		if err != nil {
			return err
		}
		sources := make([]group.SourceDependency, 0, len(contextData.Sources))
		for _, source := range contextData.Sources {
			fingerprint, err := group.SourceFingerprint(source)
			if err != nil {
				return err
			}
			sources = append(sources, group.SourceDependency{SourceHandle: source.SourceHandle, Fingerprint: fingerprint})
		}
		batchHash, err := group.OrganizationBatchHash(sources, identity)
		if err != nil {
			return err
		}
		var before *time.Time
		var previousKey string
		for {
			var body []byte
			var createdAt time.Time
			err = tx.Raw(`SELECT body,created_at,operation_key FROM evidence_equivalence_outcomes
            WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND input_hash=?
              AND batch_hash=? AND body->>'context_hash'=? AND COALESCE(body->'result'->>'failure_code','')=''
              AND (?::timestamptz IS NULL OR created_at<?::timestamptz OR (created_at=?::timestamptz AND operation_key>?))
            ORDER BY created_at DESC,operation_key LIMIT 1`, fence.TeamID, fence.SpaceID, fence.Generation, hash,
				batchHash, contextHash, before, before, before, previousKey).Row().Scan(&body, &createdAt, &previousKey)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			before = &createdAt
			receipt, err = decodeOrganization(body)
			if err != nil {
				return err
			}
			current, err := s.organizationCurrent(tx, fence, receipt)
			if err != nil {
				return err
			}
			if !current {
				continue
			}
			receipt.OperationKey = input.OperationKey
			if err := insertOrganization(tx, fence, receipt); err != nil {
				return err
			}
			result = receipt.Result
			result.Existing = true
			result.Current = true
			found = true
			return nil
		}
	})
	return result, found, err
}

func (s *Store) organizationCurrent(tx *gorm.DB, fence scope, receipt group.OrganizationReceipt) (bool, error) {
	if receipt.Result.FailureCode != "" {
		return false, nil
	}
	return s.organizationInputsCurrent(tx, fence, receipt)
}

func insertOrganization(tx *gorm.DB, fence scope, receipt group.OrganizationReceipt) error {
	if err := group.ValidateOrganizationReceipt(receipt); err != nil {
		return err
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if len(encoded) > group.MaxPublicationBytes {
		return group.ErrInvalid
	}
	return tx.Exec(`INSERT INTO evidence_equivalence_outcomes(team_id,shared_space_id,space_generation,operation_key,assessment_id,input_hash,batch_hash,body)
        VALUES (?::uuid,?::uuid,?, ?,?::uuid,?,?,?::jsonb)`, fence.TeamID, fence.SpaceID, fence.Generation, receipt.OperationKey, receipt.ID, receipt.InputHash, receipt.BatchHash, string(encoded)).Error
}

func (s *Store) CommitOrganization(ctx context.Context, teamID string, receipt group.OrganizationReceipt, input group.Publication) (result group.OrganizationResult, err error) {
	if err := requireAutomatic(ctx); err != nil {
		return group.OrganizationResult{}, err
	}
	ctx, diagnostic, finish := group.ObservePublication(ctx, s.publicationObserver, teamID, "automatic", input)
	defer func() {
		if diagnostic != nil {
			diagnostic.Result = result.Publication
			diagnostic.AssessmentID = receipt.ID
			diagnostic.ProviderIdentity = receipt.ProviderIdentity
		}
		finish(err)
	}()
	if err := group.ValidateOrganizationReceipt(receipt); err != nil {
		return group.OrganizationResult{}, err
	}
	err = s.withScope(ctx, teamID, false, func(tx *gorm.DB, fence scope) error {
		if receipt.Result.FailureCode == "" {
			if err := maintenancePublicationFence(ctx, tx, fence); err != nil {
				return err
			}
		}
		if err := lockOrganizationCatalog(tx, fence); err != nil {
			return err
		}
		existing, found, err := organizationByKey(tx, fence, receipt.OperationKey)
		if err != nil {
			return err
		}
		if found {
			if existing.InputHash != receipt.InputHash {
				return group.ErrConflict
			}
			result = existing.Result
			result.Existing = true
			return nil
		}
		if receipt.Result.FailureCode == "" {
			rejection, err := s.organizationInputRejection(tx, fence, receipt)
			if err != nil {
				return err
			}
			if rejection != nil {
				return &group.FreshnessError{Rejection: *rejection}
			}
			if len(input.Changes) > 0 {
				if input.OperationKey != receipt.OperationKey {
					return group.ErrInvalid
				}
				if err := group.ValidatePublication(input); err != nil {
					return err
				}
				input.ExpectedRevision, err = catalogRevision(tx, fence)
				if err != nil {
					return err
				}
				publication, err := s.writePublication(tx, fence, input, receipt.InputHash, receipt.ID, false)
				if err != nil {
					return err
				}
				receipt.Result.Publication = &publication
			}
		}
		if receipt.Result.FailureCode == "" {
			handles := []group.SourceHandle{}
			for _, source := range receipt.Sources {
				handles = append(handles, source.SourceHandle)
			}
			contextData, err := s.assessmentContext(tx, fence, handles)
			if err != nil {
				return err
			}
			receipt.Dependencies, err = group.OrganizationDependencies(contextData)
			if err != nil {
				return err
			}
			receipt.ContextHash, err = group.OrganizationContextHash(contextData)
			if err != nil {
				return err
			}
		}
		receipt.Result.Current = receipt.Result.FailureCode == ""
		if err := insertOrganization(tx, fence, receipt); err != nil {
			return err
		}
		// Publish the seed checkpoint with its receipt, before releasing the batch
		// fence. A crash while processing siblings must not reopen this seed.
		if claim, ok := group.MaintenanceClaimFromContext(ctx); ok && claim.Kind == "equivalence" && receipt.Result.Current {
			for _, seed := range claim.Sources {
				if receipt.OperationKey != "equivalence:"+claim.ID+":"+seed.ID {
					continue
				}
				if err := tx.Exec(`UPDATE equivalence_maintenance_sources SET equivalence_status='completed',equivalence_reason=NULL,equivalence_batch_id=?::uuid,equivalence_last_run_id=?::uuid,updated_at=clock_timestamp()
 WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND source_kind='evidence' AND source_id=? AND eligible AND equivalence_status IN ('pending','failed') AND fingerprint=? AND equivalence_fingerprint=fingerprint`, claim.ID, claim.RunID, fence.TeamID, fence.SpaceID, fence.Generation, seed.ID, claim.Fingerprints[group.SourceKey(seed)]).Error; err != nil {
					return err
				}
			}
		}
		result = receipt.Result
		return nil
	})
	return result, err
}

var _ group.OrganizationRepository = (*Store)(nil)
