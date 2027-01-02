package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func (s *Store) PublishAutomatic(ctx context.Context, teamID string, input group.Publication) (result group.PublicationResult, err error) {
	if err := requireAutomatic(ctx); err != nil {
		return group.PublicationResult{}, err
	}
	const origin, actor = "automatic", ""
	ctx, diagnostic, finish := group.ObservePublication(ctx, s.publicationObserver, teamID, origin, input)
	defer func() {
		if diagnostic != nil && result.ID != "" {
			diagnostic.Result = &result
		}
		finish(err)
	}()
	if err := group.ValidatePublication(input); err != nil {
		return group.PublicationResult{}, err
	}
	hash, err := group.RequestHash(input, origin, actor)
	if err != nil {
		return group.PublicationResult{}, err
	}
	err = s.withScope(ctx, teamID, false, func(tx *gorm.DB, fence scope) error {
		if err := maintenancePublicationFence(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockOrganizationCatalog(tx, fence); err != nil {
			return err
		}
		var err error
		result, err = s.writePublication(tx, fence, input, hash, "", true)
		return err
	})
	if err != nil {
		return group.PublicationResult{}, fmt.Errorf("equivalence: publish: %w", err)
	}
	return result, nil
}

func (s *Store) writePublication(tx *gorm.DB, fence scope, input group.Publication, hash, assessmentID string, checkRevision bool) (group.PublicationResult, error) {
	if diagnostic := group.PublicationDiagnosticFromContext(tx.Statement.Context); diagnostic != nil {
		diagnostic.Publication = &input
		diagnostic.AssessmentID = assessmentID
	}
	existing, found, err := replayPublication(tx, fence, input.OperationKey, hash)
	if err != nil {
		return group.PublicationResult{}, err
	}
	if found {
		return existing, nil
	}
	if checkRevision {
		revision, err := catalogRevision(tx, fence)
		if err != nil {
			return group.PublicationResult{}, err
		}
		if revision != input.ExpectedRevision {
			return group.PublicationResult{}, group.PublicationVersionRejection("catalog_revision", "", input.ExpectedRevision, revision)
		}
	}
	records := make([]group.Record, 0, len(input.Changes))
	for _, change := range input.Changes {
		if change.Record.Group != nil && change.Record.Group.AssessmentID != "" && !change.Record.Retired {
			if change.Record.Group.AssessmentID != assessmentID {
				return group.PublicationResult{}, fmt.Errorf("%w: assessed groups require organization publication", group.ErrInvalid)
			}
		}
		records = append(records, change.Record)
	}
	catalog, err := validationCatalog(tx, fence, records)
	if err != nil {
		return group.PublicationResult{}, err
	}
	snapshots, err := sourceSnapshots(tx, fence, records)
	if err != nil {
		return group.PublicationResult{}, err
	}
	var prepared []group.Record
	if len(input.Changes) > 0 {
		prepared, err = group.PreparePublication(catalog, snapshots, input)
		if err != nil {
			return group.PublicationResult{}, err
		}
	} else {
		return group.PublicationResult{}, group.ErrInvalid
	}
	result := group.PublicationResult{ID: uuid.NewString(), Records: []group.RevisionRef{}}
	for _, record := range prepared {
		result.Records = append(result.Records, group.RevisionRef{ID: record.ID, Version: record.Version})
	}
	if err := insertPublication(tx, fence, input, hash, &result); err != nil {
		return group.PublicationResult{}, err
	}
	for _, record := range prepared {
		body, err := marshalRecord(record)
		if err != nil {
			return group.PublicationResult{}, err
		}
		if err := tx.Exec(`SELECT dense_mem_insert_equivalence_revision(?::uuid,?::uuid,?,?::uuid,?::jsonb)`,
			fence.TeamID, fence.SpaceID, fence.Generation, result.ID, string(body)).Error; err != nil {
			return group.PublicationResult{}, err
		}
	}
	for _, record := range prepared {
		if err := insertDependencies(tx, fence, record); err != nil {
			return group.PublicationResult{}, err
		}
	}
	for _, record := range prepared {
		if err := writeRelationalRecord(tx, fence, record); err != nil {
			return group.PublicationResult{}, err
		}
		updated := tx.Exec(`INSERT INTO equivalence_record_heads(team_id,shared_space_id,space_generation,record_id,version,kind,retired)
			VALUES (?::uuid,?::uuid,?,?::uuid,?,?,?)
			ON CONFLICT (team_id,shared_space_id,space_generation,record_id) DO UPDATE
			SET version=EXCLUDED.version,retired=EXCLUDED.retired
			WHERE equivalence_record_heads.version=?`, fence.TeamID, fence.SpaceID, fence.Generation, record.ID, record.Version,
			string(record.Kind), record.Retired, record.Version-1)
		if updated.Error != nil {
			return group.PublicationResult{}, updated.Error
		}
		if updated.RowsAffected != 1 {
			return group.PublicationResult{}, group.ErrConflict
		}
	}
	return result, nil
}

// Historical revisions can exceed the host sequence. Concurrent
// publications can race on the same maximum. Retry
// only a revision collision, keeping the operation key and publication ID fixed.
func insertPublication(tx *gorm.DB, fence scope, input group.Publication, hash string, result *group.PublicationResult) error {
	const maxRevisionAttempts = 8
	for range maxRevisionAttempts {
		if err := tx.Raw(`SELECT greatest(nextval('equivalence_publication_revision'), COALESCE(max(revision),0)+1)
 FROM equivalence_publications WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`,
			fence.TeamID, fence.SpaceID, fence.Generation).Row().Scan(&result.Revision); err != nil {
			return err
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return err
		}
		inserted := tx.Exec(`INSERT INTO equivalence_publications(team_id,shared_space_id,space_generation,
		publication_id,revision,operation_key,request_hash,origin,actor_id,reason,rollback_of,result)
		VALUES (?::uuid,?::uuid,?,?::uuid,?,?,?,?,NULLIF(?,'')::uuid,?,NULLIF(?,'')::uuid,?::jsonb)
 ON CONFLICT (team_id,shared_space_id,space_generation,revision) DO NOTHING`,
			fence.TeamID, fence.SpaceID, fence.Generation, result.ID, result.Revision, input.OperationKey, hash, "automatic", "", input.Reason, input.RollbackOf, string(encoded))
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 1 {
			return nil
		}
	}
	return fmt.Errorf("equivalence: publication revision contention: %w", group.ErrConflict)
}

func replayPublication(tx *gorm.DB, fence scope, key, hash string) (group.PublicationResult, bool, error) {
	var storedHash string
	var encoded []byte
	err := tx.Raw(`SELECT request_hash,result FROM equivalence_publications WHERE team_id=?::uuid
		AND shared_space_id=?::uuid AND space_generation=? AND operation_key=?`, fence.TeamID, fence.SpaceID, fence.Generation, key).Row().Scan(&storedHash, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return group.PublicationResult{}, false, nil
	}
	if err != nil {
		return group.PublicationResult{}, false, err
	}
	if hash != storedHash {
		return group.PublicationResult{}, true, group.ErrConflict
	}
	var result group.PublicationResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		return result, true, err
	}
	result.Existing = true
	return result, true, nil
}

func insertDependencies(tx *gorm.DB, fence scope, record group.Record) error {
	for _, source := range record.Sources {
		if err := tx.Exec(`INSERT INTO equivalence_source_dependencies(team_id,shared_space_id,space_generation,
			record_id,record_version,source_kind,source_id,source_version,fingerprint)
			VALUES (?::uuid,?::uuid,?,?::uuid,?,?,?,?,?)`, fence.TeamID, fence.SpaceID, fence.Generation, record.ID,
			record.Version, string(source.Kind), source.ID, source.Version, source.Fingerprint).Error; err != nil {
			return err
		}
	}
	return nil
}
