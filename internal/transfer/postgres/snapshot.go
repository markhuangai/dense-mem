package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type snapshotCursor struct {
	SnapshotID uuid.UUID
	Section    int
	Key        json.RawMessage
	RecordKey  json.RawMessage
	Offset     int64
	Ordinal    int
	Rows       int64
	Bytes      int64
	Complete   bool
}

type protectedFragment struct {
	Span transfer.PartSpan `json:"span"`
	Data []byte            `json:"data"`
}

func transferTx(tx *gorm.DB, job uuid.UUID) error {
	return tx.Exec("SELECT set_config('app.transfer_job_id',?,true),set_config('app.current_team_id',COALESCE((SELECT team_id::text FROM team_transfer_jobs WHERE id=?),''),true),set_config('lock_timeout','5s',true)", job.String(), job).Error
}

func checkLeaseTx(tx *gorm.DB, claim transfer.Job) (*transfer.Job, error) {
	if err := lockJobStateTx(tx, claim.ID); err != nil {
		return nil, err
	}
	job, err := jobTx(tx, claim.ID, false)
	if err != nil {
		return nil, err
	}
	var live, authorized bool
	if err := tx.Raw("SELECT worker_id=? AND generation=? AND lease_until>clock_timestamp(),expires_at>clock_timestamp() FROM team_transfer_jobs WHERE id=? FOR KEY SHARE", claim.LeaseOwner, claim.LeaseGeneration, claim.ID).Row().Scan(&live, &authorized); err != nil {
		return nil, err
	}
	if !live || job.Phase != claim.Phase {
		return nil, transfer.ErrLeaseLost
	}
	if !authorized && !transfer.DecisionRecovery(*job) {
		return nil, transfer.ErrDenied
	}
	if err := transferTx(tx, claim.ID); err != nil {
		return nil, err
	}
	if err := tx.Exec("SELECT set_config('app.transfer_worker_generation',?,true),set_config('app.transfer_worker_id',?,true)", fmt.Sprint(claim.LeaseGeneration), claim.LeaseOwner).Error; err != nil {
		return nil, err
	}
	return job, nil
}

func lockJobStateTx(tx *gorm.DB, job uuid.UUID) error {
	if err := tx.Exec("SELECT set_config('lock_timeout','5s',true)").Error; err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,28130004))", job.String()).Error
}

func checkFenceTx(tx *gorm.DB, job transfer.Job, state string) error {
	var valid bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=? AND job_id=? AND state=? AND NOT invalidated)", job.Review.Inventory.TeamID, job.ID, state).Row().Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return transfer.ErrStale
	}
	return nil
}

func readSnapshotCursor(tx *gorm.DB, job uuid.UUID) (*snapshotCursor, error) {
	var cursor snapshotCursor
	var recordKey []byte
	err := tx.Raw("SELECT snapshot_id,section,cursor,record_key,record_offset,ordinal,rows,bytes,complete FROM team_transfer_snapshot_cursors WHERE job_id=? FOR UPDATE", job).Row().Scan(&cursor.SnapshotID, &cursor.Section, &cursor.Key, &recordKey, &cursor.Offset, &cursor.Ordinal, &cursor.Rows, &cursor.Bytes, &cursor.Complete)
	cursor.RecordKey = recordKey
	return &cursor, err
}

func rowCopyIDSQL(alias, name string, columns []string) string {
	fields := make([]string, len(columns))
	for index, column := range columns {
		fields[index] = alias + "." + pq.QuoteIdentifier(column)
	}
	return "dense_mem_transfer_copy_key('" + name + "',jsonb_build_array(" + strings.Join(fields, ",") + "))"
}

func rowScopeSQL(alias, name string) string {
	if name == "memory_spaces" {
		return alias + ".id"
	}
	if name == "recall_outcomes" || name == "recall_rerank_outcomes" {
		return "(SELECT event.space_id FROM recall_feedback_events event WHERE event.recall_id=" + alias + ".recall_id)"
	}
	return "NULLIF(COALESCE(to_jsonb(" + alias + ")->>'space_id',to_jsonb(" + alias + ")->>'shared_space_id',to_jsonb(" + alias + ")->>'memory_space_id'),'')::uuid"
}

func rowGenerationSQL(alias, name, scope string) string {
	if name == "recall_outcomes" || name == "recall_rerank_outcomes" {
		return "COALESCE((SELECT event.space_generation FROM recall_feedback_events event WHERE event.recall_id=" + alias + ".recall_id),0)"
	}
	return "COALESCE((to_jsonb(" + alias + ")->>'space_generation')::bigint,(SELECT generation FROM memory_spaces WHERE id=" + scope + "),0)"
}

func readSnapshotFragment(tx *gorm.DB, item relation, team uuid.UUID, cursor *snapshotCursor) ([]byte, int64, json.RawMessage, string, uuid.UUID, uuid.UUID, int64, error) {
	columns, err := primaryColumns(tx, item.Name)
	if err != nil {
		return nil, 0, nil, "", uuid.Nil, uuid.Nil, 0, err
	}
	left, right, keyFields := []string{}, []string{}, []string{}
	for _, column := range columns {
		quoted := pq.QuoteIdentifier(column)
		left = append(left, "t."+quoted)
		right = append(right, "previous."+quoted)
		keyFields = append(keyFields, "'"+column+"',t."+quoted)
	}
	key := cursor.Key
	operator := ">"
	if len(cursor.RecordKey) > 0 && string(cursor.RecordKey) != "null" {
		key = cursor.RecordKey
		operator = "="
	}
	scope := rowScopeSQL("t", item.Name)
	query := "SELECT substring(convert_to((" + item.Projection + ")::text,'UTF8') from $2 for 60000),octet_length((" + item.Projection + ")::text),jsonb_build_object(" + strings.Join(keyFields, ",") + ")," + rowCopyIDSQL("t", item.Name, columns) + ",COALESCE(" + scope + ",'00000000-0000-0000-0000-000000000000'::uuid)," + rowGenerationSQL("t", item.Name, scope) + ",COALESCE((SELECT owner_membership_id FROM memory_spaces WHERE id=" + scope + "),'00000000-0000-0000-0000-000000000000'::uuid) FROM " + pq.QuoteIdentifier(item.Name) + " t WHERE " + item.Scope
	args := []any{team, cursor.Offset + 1}
	if len(key) > 0 && string(key) != "[]" && string(key) != "{}" {
		query += " AND (" + strings.Join(left, ",") + ") " + operator + " (SELECT " + strings.Join(right, ",") + " FROM jsonb_populate_record(NULL::" + pq.QuoteIdentifier(item.Name) + ",$3::jsonb) previous)"
		args = append(args, string(key))
	}
	query += " ORDER BY " + strings.Join(left, ",") + " LIMIT 1"
	var fragment []byte
	var total, generation int64
	var recordKey json.RawMessage
	var copyID string
	var space, owner uuid.UUID
	err = tx.Raw(query, args...).Row().Scan(&fragment, &total, &recordKey, &copyID, &space, &generation, &owner)
	return fragment, total, recordKey, copyID, space, owner, generation, err
}

func readStoredPart(tx *gorm.DB, identity *transfer.PrivateIdentity, job, snapshot uuid.UUID, ordinal int) (*transfer.Part, error) {
	part := &transfer.Part{SnapshotID: snapshot, Ordinal: ordinal, Data: []byte{}, Spans: []transfer.PartSpan{}}
	rows, err := tx.Raw("SELECT part_offset,bytes,section,copy_id,COALESCE(space_id,'00000000-0000-0000-0000-000000000000'::uuid),space_generation,COALESCE(owner_membership_id,'00000000-0000-0000-0000-000000000000'::uuid),row_offset,row_bytes,ciphertext FROM team_transfer_fragments WHERE job_id=? AND snapshot_id=? AND ordinal=? ORDER BY part_offset", job, snapshot, ordinal).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var span transfer.PartSpan
		var ciphertext string
		if err := rows.Scan(&span.Offset, &span.Bytes, &span.Section, &span.CopyID, &span.SpaceID, &span.Generation, &span.OwnerMembershipID, &span.RowOffset, &span.RowBytes, &ciphertext); err != nil {
			return nil, err
		}
		raw, err := transfer.Decrypt(identity, ciphertext)
		if err != nil {
			return nil, err
		}
		var decoded protectedFragment
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, transfer.ErrIntegrity
		}
		if decoded.Span != span || span.Offset != len(part.Data) || len(decoded.Data) != span.Bytes {
			return nil, transfer.ErrIntegrity
		}
		part.Data = append(part.Data, decoded.Data...)
		part.Spans = append(part.Spans, span)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	part.Digest = transfer.PartDigest(*part)
	return part, nil
}

func saveFragmentTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job, part *transfer.Part, span transfer.PartSpan, data []byte) error {
	if span.Offset != len(part.Data) || len(data) != span.Bytes || span.Bytes > 65536 {
		return transfer.ErrIntegrity
	}
	var nextOffset int64
	var rowBytes *int64
	if err := tx.Raw("SELECT COALESCE(max(row_offset+bytes),0),min(row_bytes) FROM team_transfer_fragments WHERE job_id=? AND copy_id=?", job.ID, span.CopyID).Row().Scan(&nextOffset, &rowBytes); err != nil {
		return err
	}
	if nextOffset != span.RowOffset || rowBytes != nil && *rowBytes != span.RowBytes {
		return transfer.ErrIntegrity
	}
	raw, err := json.Marshal(protectedFragment{Span: span, Data: data})
	if err != nil {
		return err
	}
	ciphertext, err := transfer.EncryptTo(identity.Public, raw)
	if err != nil {
		return err
	}
	if err := tx.Exec("INSERT INTO team_transfer_record_copies(job_id,copy_id,section,current_key_hash,space_id,space_generation,state) VALUES(?,?,?,?,?,?,'staged') ON CONFLICT DO NOTHING", job.ID, span.CopyID, span.Section, span.CopyID, nullableUUID(span.SpaceID), span.Generation).Error; err != nil {
		return err
	}
	var matches bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_record_copies WHERE job_id=? AND copy_id=? AND section=? AND space_id IS NOT DISTINCT FROM ?::uuid AND space_generation=? AND state<>'disposed')", job.ID, span.CopyID, span.Section, nullableUUID(span.SpaceID), span.Generation).Row().Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return transfer.ErrIntegrity
	}
	if span.SpaceID != uuid.Nil {
		peer := job.Review.Source.ID
		if job.Direction == "source" {
			peer = job.Review.Destination.ID
		}
		root := tx.Exec("INSERT INTO team_transfer_copies(job_id,team_id,space_id,owner_membership_id,generation,peer_id,state) VALUES(?,?,?,?,?,?,'staged') ON CONFLICT(job_id,space_id,generation) DO UPDATE SET owner_membership_id=EXCLUDED.owner_membership_id WHERE team_transfer_copies.owner_membership_id IS NULL OR team_transfer_copies.owner_membership_id IS NOT DISTINCT FROM EXCLUDED.owner_membership_id", job.ID, job.Review.Inventory.TeamID, span.SpaceID, nullableUUID(span.OwnerMembershipID), span.Generation, peer)
		if root.Error != nil {
			return root.Error
		}
		if root.RowsAffected != 1 {
			return transfer.ErrIntegrity
		}
	}
	if err := tx.Exec("INSERT INTO team_transfer_fragments(job_id,snapshot_id,ordinal,part_offset,bytes,section,copy_id,space_id,space_generation,owner_membership_id,row_offset,row_bytes,ciphertext) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", job.ID, part.SnapshotID, part.Ordinal, span.Offset, span.Bytes, span.Section, span.CopyID, nullableUUID(span.SpaceID), span.Generation, nullableUUID(span.OwnerMembershipID), span.RowOffset, span.RowBytes, ciphertext).Error; err != nil {
		return err
	}
	part.Data = append(part.Data, data...)
	part.Spans = append(part.Spans, span)
	return nil
}

func nullableUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}
func nullableJSON(value json.RawMessage) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}

func (r *store) BuildSnapshotBatch(ctx context.Context, claim transfer.Job) error {
	identity, err := r.Identity(ctx)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "source" || job.Phase != transfer.Snapshotting {
			return transfer.ErrConflict
		}
		if err := lockStagingCapacityTx(tx); err != nil {
			return err
		}
		if err := checkFenceTx(tx, *job, "paused"); err != nil {
			return err
		}
		cursor, err := readSnapshotCursor(tx, job.ID)
		if errors.Is(err, sql.ErrNoRows) {
			cursor = &snapshotCursor{SnapshotID: uuid.New(), Key: json.RawMessage(`[]`)}
			if err := tx.Exec("INSERT INTO team_transfer_snapshot_cursors(job_id,snapshot_id) VALUES(?,?)", job.ID, cursor.SnapshotID).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		part, err := readStoredPart(tx, identity, job.ID, cursor.SnapshotID, cursor.Ordinal)
		if err != nil {
			return err
		}
		flush := func() error {
			if len(part.Data) < 1 || len(part.Data) > transfer.PartBytes {
				return transfer.ErrIntegrity
			}
			part.Digest = transfer.PartDigest(*part)
			if err := tx.Exec("INSERT INTO team_transfer_parts(job_id,snapshot_id,ordinal,bytes,digest) VALUES(?,?,?,?,?)", job.ID, cursor.SnapshotID, cursor.Ordinal, len(part.Data), part.Digest).Error; err != nil {
				return err
			}
			cursor.Ordinal++
			cursor.Bytes += int64(len(part.Data))
			if cursor.Bytes > transfer.MaxTeamBytes || cursor.Ordinal > transfer.MaxManifestParts {
				return transfer.ErrBlocked
			}
			part = &transfer.Part{SnapshotID: cursor.SnapshotID, Ordinal: cursor.Ordinal, Data: []byte{}, Spans: []transfer.PartSpan{}}
			return nil
		}
		for turn := 0; turn < 8 && cursor.Section < len(inventory); turn++ {
			fragment, total, key, copyID, space, owner, generation, err := readSnapshotFragment(tx, inventory[cursor.Section], job.Review.Inventory.TeamID, cursor)
			if errors.Is(err, sql.ErrNoRows) {
				cursor.Section++
				cursor.Key = json.RawMessage(`[]`)
				cursor.RecordKey = nil
				cursor.Offset = 0
				continue
			}
			if err != nil {
				return err
			}
			if total < 1 || total > transfer.MaxTeamBytes || len(fragment) == 0 {
				return transfer.ErrIntegrity
			}
			prefix := []byte(fmt.Sprintf("{\"section\":%d,\"row\":", cursor.Section))
			data := fragment
			rowOffset := cursor.Offset + int64(len(prefix))
			if cursor.Offset == 0 {
				data = append(append([]byte{}, prefix...), fragment...)
				rowOffset = 0
			}
			nextOffset := cursor.Offset + int64(len(fragment))
			if nextOffset == total {
				data = append(data, []byte("}\n")...)
			}
			rowBytes := total + int64(len(prefix)) + 2
			for len(data) > 0 {
				if len(part.Data) == transfer.PartBytes || len(part.Spans) == transfer.MaxPartSpans {
					if err := flush(); err != nil {
						return err
					}
				}
				size := min(len(data), transfer.PartBytes-len(part.Data), 65536)
				span := transfer.PartSpan{Section: cursor.Section, CopyID: copyID, SpaceID: space, OwnerMembershipID: owner, Generation: generation, Offset: len(part.Data), Bytes: size, RowOffset: rowOffset, RowBytes: rowBytes}
				if err := saveFragmentTx(tx, identity, *job, part, span, data[:size]); err != nil {
					return err
				}
				data = data[size:]
				rowOffset += int64(size)
			}
			cursor.RecordKey = key
			cursor.Offset = nextOffset
			if cursor.Offset == total {
				cursor.Key = key
				cursor.RecordKey = nil
				cursor.Offset = 0
				cursor.Rows++
			}
			if cursor.Offset > total || cursor.Rows > transfer.MaxTeamRows {
				return transfer.ErrIntegrity
			}
		}
		if cursor.Section == len(inventory) {
			if len(part.Data) > 0 {
				if err := flush(); err != nil {
					return err
				}
			}
			if cursor.Rows != job.Review.Inventory.Rows {
				return transfer.ErrIntegrity
			}
			current, err := r.inspectSourceTx(tx, job.Review.Inventory.TeamID)
			if err != nil {
				return err
			}
			if current.Fingerprint != job.Review.Inventory.Fingerprint {
				return transfer.ErrStale
			}
			parts := []transfer.PartDescriptor{}
			if err := tx.Raw("SELECT ordinal,bytes,digest FROM team_transfer_parts WHERE job_id=? AND snapshot_id=? ORDER BY ordinal", job.ID, cursor.SnapshotID).Scan(&parts).Error; err != nil {
				return err
			}
			job.Manifest = &transfer.Manifest{SnapshotID: cursor.SnapshotID, TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version, Fingerprint: current.Fingerprint, Schema: current.Schema, Rows: cursor.Rows, Bytes: cursor.Bytes, Parts: parts}
			if err := transfer.ValidateManifest(*job.Manifest, job.Review); err != nil {
				return err
			}
			job.Phase = transfer.Downloading
			cursor.Complete = true
		}
		if err := tx.Exec("UPDATE team_transfer_snapshot_cursors SET section=?,cursor=?::jsonb,record_key=?::jsonb,record_offset=?,ordinal=?,rows=?,bytes=?,complete=? WHERE job_id=?", cursor.Section, string(cursor.Key), nullableJSON(cursor.RecordKey), cursor.Offset, cursor.Ordinal, cursor.Rows, cursor.Bytes, cursor.Complete, job.ID).Error; err != nil {
			return err
		}
		if err := enforceStagingCapacityTx(tx); err != nil {
			return err
		}
		job.ProgressVersion++
		return saveJobTx(tx, *job)
	}))
}

func (r *store) ReadPart(ctx context.Context, id, snapshot uuid.UUID, ordinal int) (*transfer.Part, error) {
	identity, err := r.Identity(ctx)
	if err != nil {
		return nil, err
	}
	var part *transfer.Part
	err = r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, false)
		if err != nil {
			return err
		}
		if job.Manifest == nil || job.Manifest.SnapshotID != snapshot || job.Phase != transfer.Downloading || job.Direction != "source" {
			return transfer.ErrDenied
		}
		if err := checkFenceTx(tx, *job, "paused"); err != nil {
			return err
		}
		part, err = readStoredPart(tx, identity, id, snapshot, ordinal)
		if err != nil {
			return err
		}
		return transfer.ValidatePart(*job.Manifest, *part, ordinal)
	})
	return part, storageError(err)
}

func (r *store) SavePart(ctx context.Context, claim transfer.Job, manifest transfer.Manifest, part transfer.Part) error {
	if err := transfer.ValidateManifest(manifest, claim.Review); err != nil {
		return err
	}
	if err := transfer.ValidatePart(manifest, part, part.Ordinal); err != nil {
		return err
	}
	identity, err := r.Identity(ctx)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "destination" {
			return transfer.ErrConflict
		}
		if job.Manifest != nil {
			before, err := json.Marshal(job.Manifest)
			if err != nil {
				return err
			}
			after, err := json.Marshal(manifest)
			if err != nil {
				return err
			}
			if transfer.Digest(before) != transfer.Digest(after) {
				return transfer.ErrIntegrity
			}
		}
		if part.Ordinal < job.VerifiedParts {
			var matches bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_parts WHERE job_id=? AND snapshot_id=? AND ordinal=? AND bytes=? AND digest=?)", job.ID, part.SnapshotID, part.Ordinal, len(part.Data), part.Digest).Row().Scan(&matches); err != nil {
				return err
			}
			if !matches {
				return transfer.ErrIntegrity
			}
			return nil
		}
		if job.Phase != transfer.Downloading || job.VerifiedParts != part.Ordinal {
			return transfer.ErrConflict
		}
		if err := lockStagingCapacityTx(tx); err != nil {
			return err
		}
		stored := &transfer.Part{SnapshotID: part.SnapshotID, Ordinal: part.Ordinal, Data: []byte{}, Spans: []transfer.PartSpan{}}
		for _, span := range part.Spans {
			if span.Section >= len(inventory) {
				return transfer.ErrIntegrity
			}
			if err := saveFragmentTx(tx, identity, *job, stored, span, part.Data[span.Offset:span.Offset+span.Bytes]); err != nil {
				return err
			}
		}
		if err := tx.Exec("INSERT INTO team_transfer_parts(job_id,snapshot_id,ordinal,bytes,digest) VALUES(?,?,?,?,?)", job.ID, manifest.SnapshotID, part.Ordinal, len(part.Data), part.Digest).Error; err != nil {
			return err
		}
		job.Manifest = &manifest
		job.VerifiedParts++
		job.VerifiedBytes += int64(len(part.Data))
		job.Attempts = 0
		if job.VerifiedParts == len(manifest.Parts) {
			job.Phase = transfer.Validating
		}
		if err := enforceStagingCapacityTx(tx); err != nil {
			return err
		}
		return saveJobTx(tx, *job)
	}))
}

func lockStagingCapacityTx(tx *gorm.DB) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(28130003)").Error
}

func enforceStagingCapacityTx(tx *gorm.DB) error {
	var used int64
	if err := tx.Raw(`SELECT (SELECT COALESCE(sum(octet_length(ciphertext)),0) FROM team_transfer_fragments)
        +(SELECT COALESCE(sum(octet_length(ciphertext)+octet_length(vector_ciphertext)),0) FROM team_transfer_rebuild_documents)
        +(SELECT COALESCE(sum(octet_length(document_ciphertext)+octet_length(vector_ciphertext)),0) FROM team_transfer_rebuild_history)`).Row().Scan(&used); err != nil {
		return err
	}
	if used > transfer.MaxStagingBytes {
		return transfer.ErrBlocked
	}
	return nil
}
