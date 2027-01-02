package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
	"github.com/lib/pq"
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

const maxValidationRecords = group.MaxDependencyRecords

func decodeRecord(body []byte) (group.Record, error) {
	return newStoredRecordDecoder().decode(body)
}

type storedRecordDecoder struct {
	reader  *bytes.Reader
	decoder *json.Decoder
}

func newStoredRecordDecoder() *storedRecordDecoder {
	reader := bytes.NewReader(nil)
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	return &storedRecordDecoder{reader: reader, decoder: decoder}
}

func (d *storedRecordDecoder) decode(body []byte) (group.Record, error) {
	var record group.Record
	if len(body) > 65536 {
		return record, fmt.Errorf("equivalence: stored record exceeds byte bound")
	}
	// JSONB has already normalized duplicate keys in stored record bodies.
	d.reader.Reset(body)
	if err := d.decoder.Decode(&record); err != nil {
		return record, fmt.Errorf("equivalence: decode stored record: %w", err)
	}
	trailing, err := io.ReadAll(d.decoder.Buffered())
	if err != nil {
		return record, fmt.Errorf("equivalence: decode stored record: %w", err)
	}
	if len(bytes.Trim(trailing, " \t\r\n")) != 0 || len(bytes.Trim(body[len(body)-d.reader.Len():], " \t\r\n")) != 0 {
		return record, fmt.Errorf("equivalence: stored body must contain one JSON record")
	}
	return record, group.ValidateRecord(record)
}

func catalogRevision(tx *gorm.DB, fence scope) (int64, error) {
	var revision int64
	err := tx.Raw(`SELECT COALESCE(max(revision),0) FROM equivalence_publications WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`,
		fence.TeamID, fence.SpaceID, fence.Generation).Row().Scan(&revision)
	if err == nil {
		notePublicationRevision(tx, revision)
	}
	return revision, err
}

func loadHeads(tx *gorm.DB, fence scope, ids []string) (map[string]group.Record, error) {
	result := map[string]group.Record{}
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := tx.Raw(`WITH matched AS MATERIALIZED (
		SELECT team_id,shared_space_id,space_generation,record_id,version,kind
		FROM equivalence_record_heads
		WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? AND record_id=ANY(?::uuid[])
		ORDER BY record_id LIMIT ?)
		SELECT revision.body FROM matched JOIN LATERAL (
			SELECT record.body FROM equivalence_revision_records AS record
			WHERE (record.team_id,record.shared_space_id,record.space_generation,record.record_id,record.version)=
				(matched.team_id,matched.shared_space_id,matched.space_generation,matched.record_id,matched.version)
			AND record.kind=matched.kind LIMIT 1
		) AS revision ON true ORDER BY matched.record_id`, fence.TeamID, fence.SpaceID, fence.Generation, pq.Array(ids), maxValidationRecords+1).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	decoder := newStoredRecordDecoder()
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		record, err := decoder.decode(body)
		if err != nil {
			return nil, err
		}
		result[record.ID] = record
	}
	if len(result) > maxValidationRecords {
		return nil, fmt.Errorf("%w: affected validation context exceeds its bound", group.ErrContextBound)
	}
	return result, rows.Err()
}

func validationCatalog(tx *gorm.DB, fence scope, records []group.Record) (map[string]group.Record, error) {
	ids := make([]string, len(records))
	for i, record := range records {
		ids[i] = record.ID
	}
	return loadHeads(tx, fence, ids)
}

func (s *Store) GetRecord(ctx context.Context, teamID, recordID string, version int64) (group.RecordView, error) {
	if _, err := uuid.Parse(recordID); err != nil || version < 0 {
		return group.RecordView{}, group.ErrInvalid
	}
	var result group.RecordView
	err := s.withScope(ctx, teamID, true, func(tx *gorm.DB, fence scope) error {
		var body []byte
		err := tx.Raw(`SELECT revision.body FROM equivalence_revision_records AS revision
			JOIN equivalence_record_heads AS head USING (team_id,shared_space_id,space_generation,record_id)
			WHERE revision.team_id=?::uuid AND revision.shared_space_id=?::uuid AND revision.space_generation=?
			  AND revision.record_id=?::uuid AND revision.version=CASE WHEN ?=0 THEN head.version ELSE ? END`, fence.TeamID, fence.SpaceID, fence.Generation, recordID, version, version).Row().Scan(&body)
		if errors.Is(err, sql.ErrNoRows) {
			return group.ErrNotFound
		}
		if err != nil {
			return err
		}
		record, err := decodeRecord(body)
		if err != nil {
			return err
		}
		result, err = s.currentView(tx, fence, record)
		return err
	})
	return result, err
}

func (s *Store) currentView(tx *gorm.DB, fence scope, record group.Record) (group.RecordView, error) {
	views, err := s.currentViews(tx, fence, []group.Record{record})
	if err != nil {
		return group.RecordView{Record: record}, err
	}
	return views[0], nil
}

func (s *Store) organizationViews(tx *gorm.DB, fence scope, records []group.Record) ([]group.RecordView, error) {
	result := make([]group.RecordView, 0, len(records))
	for len(records) > 0 {
		count := min(group.MaxOrganizationSources, len(records))
		for {
			views, err := s.currentViews(tx, fence, records[:count])
			// Combined closures can exceed the bound while each record remains valid.
			if errors.Is(err, group.ErrContextBound) && count > 1 {
				count /= 2
				continue
			}
			if err != nil {
				return nil, err
			}
			result = append(result, views...)
			records = records[count:]
			break
		}
	}
	return result, nil
}

func (s *Store) currentViews(tx *gorm.DB, fence scope, records []group.Record) ([]group.RecordView, error) {
	if len(records) == 0 {
		return []group.RecordView{}, nil
	}
	var err error
	var catalog map[string]group.Record
	if s.recallCache != nil {
		// Recall has already selected the current revisions inside this transaction.
		catalog = make(map[string]group.Record, len(records))
		for _, record := range records {
			catalog[record.ID] = record
		}
	} else {
		catalog, err = validationCatalog(tx, fence, records)
		if err != nil {
			return nil, err
		}
	}
	handles := []group.SourceHandle{}
	seen := map[group.SourceHandle]bool{}
	for _, record := range catalog {
		for _, dependency := range record.Sources {
			if !seen[dependency.SourceHandle] {
				handles = append(handles, dependency.SourceHandle)
				seen[dependency.SourceHandle] = true
			}
		}
	}
	var snapshots map[group.SourceHandle]group.SourceSnapshot
	if s.recallCache == nil {
		snapshots = make(map[group.SourceHandle]group.SourceSnapshot, len(handles))
		for offset := 0; offset < len(handles); offset += group.MaxDependencyRecords {
			batch, readErr := readSources(tx, fence, handles[offset:min(offset+group.MaxDependencyRecords, len(handles))])
			if readErr != nil {
				return nil, readErr
			}
			for handle, snapshot := range batch {
				snapshots[handle] = snapshot
			}
		}
	} else {
		snapshots, err = s.recallCache.readSources(tx, fence, handles)
	}
	if err != nil {
		return nil, err
	}
	views := make([]group.RecordView, 0, len(records))
	fingerprints := group.NewRecordFingerprints(snapshots)
	for _, record := range records {
		view, err := currentRecordView(record, catalog, fingerprints)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func currentRecordView(record group.Record, catalog map[string]group.Record, fingerprints *group.RecordFingerprints) (group.RecordView, error) {
	view := group.RecordView{Record: record}
	if record.Retired {
		view.StaleReason = "retired"
		return view, nil
	}
	if head, exists := catalog[record.ID]; !exists || head.Version != record.Version {
		view.StaleReason = "historical_revision"
		return view, nil
	}
	if err := fingerprints.CheckSourceDependencies(record); err != nil {
		if errors.Is(err, group.ErrSourceStale) {
			view.StaleReason = "source_changed"
			return view, nil
		}
		return view, err
	}
	fingerprint, err := fingerprints.Fingerprint(record)
	if errors.Is(err, group.ErrSourceStale) {
		view.StaleReason = "source_changed"
		return view, nil
	}
	if err != nil {
		return view, err
	}
	view.Current = fingerprint == record.Fingerprint
	if !view.Current {
		view.StaleReason = "dependency_changed"
	}
	return view, nil
}

func (s *Store) ListRecords(ctx context.Context, teamID string, kind group.Kind, after string, limit int) (group.Page, error) {
	if limit < 1 || limit > group.MaxPageSize {
		return group.Page{}, group.ErrInvalid
	}
	if after != "" {
		if _, err := uuid.Parse(after); err != nil {
			return group.Page{}, group.ErrInvalid
		}
	}
	result := group.Page{Records: []group.RecordView{}}
	err := s.withScope(ctx, teamID, true, func(tx *gorm.DB, fence scope) error {
		rows, err := tx.Raw(`SELECT revision.body FROM equivalence_record_heads AS head
			JOIN equivalence_revision_records AS revision USING (team_id,shared_space_id,space_generation,record_id,version)
			WHERE head.team_id=?::uuid AND head.shared_space_id=?::uuid AND head.space_generation=?
			  AND (?='' OR head.kind=?) AND (?='' OR head.record_id>NULLIF(?,'')::uuid)
			ORDER BY head.record_id LIMIT ?`, fence.TeamID, fence.SpaceID, fence.Generation, string(kind), string(kind), after, after, limit+1).Rows()
		if err != nil {
			return err
		}
		var records []group.Record
		for rows.Next() {
			var body []byte
			if err := rows.Scan(&body); err != nil {
				_ = rows.Close()
				return err
			}
			record, err := decodeRecord(body)
			if err != nil {
				_ = rows.Close()
				return err
			}
			records = append(records, record)
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if len(records) > limit {
			result.NextID = records[limit-1].ID
			records = records[:limit]
		}
		result.Records, err = s.organizationViews(tx, fence, records)
		if err != nil {
			return err
		}
		result.Revision, err = catalogRevision(tx, fence)
		return err
	})
	return result, err
}

func marshalRecord(record group.Record) ([]byte, error) {
	body, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	if len(body) > 65536 {
		return nil, fmt.Errorf("%w: record exceeds storage bound", group.ErrInvalid)
	}
	return body, nil
}
