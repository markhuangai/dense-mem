package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type stagedRecord struct {
	Section int             `json:"section"`
	Row     json.RawMessage `json:"row"`
}

func sectionFor(name string) int {
	for index, item := range inventory {
		if item.Name == name {
			return index
		}
	}
	return -1
}

func readStagedRecordTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job uuid.UUID, copyID string) (*stagedRecord, transfer.PartSpan, error) {
	rows, err := tx.Raw("SELECT ordinal,part_offset,bytes,section,copy_id,COALESCE(space_id,'00000000-0000-0000-0000-000000000000'::uuid),space_generation,COALESCE(owner_membership_id,'00000000-0000-0000-0000-000000000000'::uuid),row_offset,row_bytes,ciphertext FROM team_transfer_fragments WHERE job_id=? AND copy_id=? ORDER BY row_offset", job, copyID).Rows()
	if err != nil {
		return nil, transfer.PartSpan{}, err
	}
	defer rows.Close()
	data := []byte{}
	var first transfer.PartSpan
	for rows.Next() {
		var span transfer.PartSpan
		var ordinal int
		var ciphertext string
		if err := rows.Scan(&ordinal, &span.Offset, &span.Bytes, &span.Section, &span.CopyID, &span.SpaceID, &span.Generation, &span.OwnerMembershipID, &span.RowOffset, &span.RowBytes, &ciphertext); err != nil {
			return nil, first, err
		}
		if len(data) == 0 {
			first = span
		}
		if span.CopyID != copyID || span.Section != first.Section || span.RowBytes != first.RowBytes || span.SpaceID != first.SpaceID || span.Generation != first.Generation || span.OwnerMembershipID != first.OwnerMembershipID || span.RowOffset != int64(len(data)) || span.RowBytes > transfer.MaxTeamBytes {
			return nil, first, transfer.ErrIntegrity
		}
		raw, err := transfer.Decrypt(identity, ciphertext)
		if err != nil {
			return nil, first, err
		}
		var fragment protectedFragment
		if err := json.Unmarshal(raw, &fragment); err != nil || fragment.Span != span || len(fragment.Data) != span.Bytes {
			return nil, first, transfer.ErrIntegrity
		}
		data = append(data, fragment.Data...)
	}
	if err := rows.Err(); err != nil {
		return nil, first, err
	}
	if int64(len(data)) != first.RowBytes || len(data) == 0 {
		return nil, first, transfer.ErrIntegrity
	}
	var record stagedRecord
	if err := jsonstrict.Decode(bytes.NewReader(data), &record, transfer.MaxTeamBytes); err != nil || record.Section != first.Section || record.Section < 0 || record.Section >= len(inventory) {
		return nil, first, transfer.ErrIntegrity
	}
	return &record, first, nil
}

func validateStagedRecordTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job, record stagedRecord, span transfer.PartSpan) error {
	item := inventory[record.Section]
	if item.Name == "private_memory_legal_holds" {
		return transfer.ErrIntegrity
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(record.Row, &fields); err != nil || fields == nil {
		return transfer.ErrIntegrity
	}
	if item.Name == "credentials" {
		var kind, verifier string
		if json.Unmarshal(fields["kind"], &kind) != nil || kind != "api_key" || json.Unmarshal(fields["key_hash"], &verifier) != nil || !crypto.ValidateKeyHash(verifier) {
			return transfer.ErrIntegrity
		}
	}
	var columns []string
	if err := tx.Raw("SELECT attname FROM pg_attribute WHERE attrelid=?::regclass AND attnum>0 AND NOT attisdropped ORDER BY attnum", "public."+item.Name).Scan(&columns).Error; err != nil {
		return err
	}
	allowed := map[string]bool{}
	for _, column := range columns {
		allowed[column] = true
	}
	for name := range fields {
		if !allowed[name] {
			return transfer.ErrIntegrity
		}
	}
	primary, err := primaryColumns(tx, item.Name)
	if err != nil {
		return err
	}
	key, err := rowKey(record.Row, primary)
	if err != nil {
		return err
	}
	scope := rowScopeSQL("t", item.Name)
	generation := "COALESCE((to_jsonb(t)->>'space_generation')::bigint,(to_jsonb(t)->>'generation')::bigint,0)"
	var actualCopy string
	var actualSpace uuid.UUID
	var actualGeneration int64
	query := "SELECT " + rowCopyIDSQL("t", item.Name, primary) + ",COALESCE(" + scope + ",'00000000-0000-0000-0000-000000000000'::uuid)," + generation + " FROM jsonb_populate_record(NULL::" + pq.QuoteIdentifier(item.Name) + ",?::jsonb) t"
	if err := tx.Raw(query, string(record.Row)).Row().Scan(&actualCopy, &actualSpace, &actualGeneration); err != nil {
		return err
	}
	if item.Name == "recall_outcomes" || item.Name == "recall_rerank_outcomes" {
		var recallID string
		if json.Unmarshal(fields["recall_id"], &recallID) != nil || recallID == "" {
			return transfer.ErrIntegrity
		}
		var parentCopy string
		if err := tx.Raw("SELECT dense_mem_transfer_copy_key('recall_feedback_events',jsonb_build_array(?::text))", recallID).Row().Scan(&parentCopy); err != nil {
			return err
		}
		parent, _, err := readStagedRecordTx(tx, identity, job.ID, parentCopy)
		if err != nil {
			return err
		}
		var scope struct {
			TeamID     uuid.UUID `json:"team_id"`
			SpaceID    uuid.UUID `json:"space_id"`
			Generation int64     `json:"space_generation"`
		}
		if json.Unmarshal(parent.Row, &scope) != nil || scope.TeamID != job.Review.Inventory.TeamID {
			return transfer.ErrIntegrity
		}
		actualSpace, actualGeneration = scope.SpaceID, scope.Generation
	}
	if actualCopy != span.CopyID || actualSpace != span.SpaceID {
		return transfer.ErrIntegrity
	}
	if actualSpace != uuid.Nil {
		var spaceCopy string
		if err := tx.Raw("SELECT dense_mem_transfer_copy_key('memory_spaces',jsonb_build_array(?::uuid))", actualSpace).Row().Scan(&spaceCopy); err != nil {
			return err
		}
		space, _, err := readStagedRecordTx(tx, identity, job.ID, spaceCopy)
		if err != nil {
			return err
		}
		var metadata struct {
			Generation        int64     `json:"generation"`
			TeamID            uuid.UUID `json:"team_id"`
			OwnerMembershipID uuid.UUID `json:"owner_membership_id"`
		}
		if json.Unmarshal(space.Row, &metadata) != nil || metadata.TeamID != job.Review.Inventory.TeamID || metadata.OwnerMembershipID != span.OwnerMembershipID || metadata.Generation < span.Generation {
			return transfer.ErrIntegrity
		}
		if actualGeneration == 0 {
			actualGeneration = metadata.Generation
		}
	}
	if actualGeneration > 0 && actualGeneration != span.Generation {
		return transfer.ErrIntegrity
	}
	if raw, ok := fields["team_id"]; ok {
		globalHuman := false
		if item.Name == "actor_identities" && string(raw) == "null" {
			var kind string
			if json.Unmarshal(fields["kind"], &kind) == nil && kind == "human" {
				globalHuman = true
			}
		}
		if !globalHuman {
			var team uuid.UUID
			if json.Unmarshal(raw, &team) != nil || team != job.Review.Inventory.TeamID {
				return transfer.ErrIntegrity
			}
		}
	}
	if item.Name == "teams" {
		var team uuid.UUID
		if json.Unmarshal(fields["id"], &team) != nil || team != job.Review.Inventory.TeamID {
			return transfer.ErrIntegrity
		}
	}
	return tx.Exec("INSERT INTO team_transfer_validated_rows(job_id,copy_id,section,row_key,digest,bytes) VALUES(?,?,?,?::jsonb,?,?)", job.ID, span.CopyID, record.Section, string(key), transfer.Digest(record.Row), span.RowBytes).Error
}

func (r *store) ValidateStaging(ctx context.Context, claim transfer.Job) error {
	identity, err := r.Identity(ctx)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Phase != transfer.Validating || job.Manifest == nil || job.VerifiedParts != len(job.Manifest.Parts) || job.VerifiedBytes != job.Manifest.Bytes {
			return transfer.ErrConflict
		}
		var copies []string
		if err := tx.Raw(`SELECT fragment.copy_id FROM team_transfer_fragments fragment
            WHERE fragment.job_id=? AND NOT EXISTS(SELECT 1 FROM team_transfer_validated_rows validated WHERE validated.job_id=fragment.job_id AND validated.copy_id=fragment.copy_id)
            GROUP BY fragment.copy_id ORDER BY min(fragment.ordinal),min(fragment.part_offset),fragment.copy_id LIMIT 128`, job.ID).Scan(&copies).Error; err != nil {
			return err
		}
		for _, copyID := range copies {
			record, span, err := readStagedRecordTx(tx, identity, job.ID, copyID)
			if err != nil {
				return err
			}
			if err := validateStagedRecordTx(tx, identity, *job, *record, span); err != nil {
				return err
			}
		}
		if len(copies) > 0 {
			job.ProgressVersion++
		}
		if len(copies) == 128 {
			return saveJobTx(tx, *job)
		}
		if err := validateInventoryReceiptsTx(tx, *job); err != nil {
			return err
		}
		job.Phase = transfer.Preparing
		return saveJobTx(tx, *job)
	}))
}

func validateInventoryReceiptsTx(tx *gorm.DB, job transfer.Job) error {
	if job.Manifest == nil {
		return transfer.ErrIntegrity
	}
	whole := sha256.New()
	var count, total int64
	for section, item := range inventory {
		columns, err := primaryColumns(tx, item.Name)
		if err != nil {
			return err
		}
		order := make([]string, len(columns))
		for index, column := range columns {
			order[index] = "typed." + pq.QuoteIdentifier(column)
		}
		rows, err := tx.Raw("SELECT receipt.digest,receipt.bytes FROM team_transfer_validated_rows receipt CROSS JOIN LATERAL jsonb_populate_record(NULL::"+pq.QuoteIdentifier(item.Name)+",receipt.row_key) typed WHERE receipt.job_id=? AND receipt.section=? ORDER BY "+strings.Join(order, ","), job.ID, section).Rows()
		if err != nil {
			return err
		}
		hash := sha256.New()
		var categoryRows int64
		for rows.Next() {
			var digest string
			var size int64
			if err := rows.Scan(&digest, &size); err != nil {
				rows.Close()
				return err
			}
			fmt.Fprintln(hash, digest)
			categoryRows++
			count++
			total += size
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		fingerprint := hex.EncodeToString(hash.Sum(nil))
		if section >= len(job.Review.Inventory.Categories) {
			return transfer.ErrIntegrity
		}
		expected := job.Review.Inventory.Categories[section]
		if expected.Name != item.Name || expected.Rows != categoryRows || expected.Fingerprint != fingerprint {
			return transfer.ErrIntegrity
		}
		fmt.Fprintf(whole, "%s/%d/%s\n", item.Name, categoryRows, fingerprint)
	}
	if count != job.Manifest.Rows || total != job.Manifest.Bytes || hex.EncodeToString(whole.Sum(nil)) != job.Review.Inventory.RecordFingerprint {
		return transfer.ErrIntegrity
	}
	return nil
}

func transferInsertOrderTx(tx *gorm.DB) ([]string, error) {
	names := []string{}
	known := map[string]bool{}
	for _, item := range inventory {
		if item.Name != "audit_log" {
			names = append(names, item.Name)
			known[item.Name] = true
		}
	}
	type dependency struct{ Child, Parent string }
	dependencies := []dependency{}
	// RLS and generation triggers need spaces even when a foreign key can be deferred.
	if err := tx.Raw(`SELECT child.relname AS child,parent.relname AS parent FROM pg_constraint constraint_row
        JOIN pg_class child ON child.oid=constraint_row.conrelid JOIN pg_class parent ON parent.oid=constraint_row.confrelid
        WHERE constraint_row.contype='f' AND NOT constraint_row.condeferrable AND child.relnamespace='public'::regnamespace
        UNION
        SELECT relation.relname AS child,'memory_spaces' AS parent FROM pg_class relation
        JOIN pg_attribute attribute ON attribute.attrelid=relation.oid
        WHERE relation.relnamespace='public'::regnamespace AND relation.relkind IN ('r','p')
        AND attribute.attnum>0 AND NOT attribute.attisdropped
        AND attribute.attname IN ('space_id','shared_space_id','memory_space_id')`).Scan(&dependencies).Error; err != nil {
		return nil, err
	}
	dependencies = append(dependencies,
		// Recorded-owner triggers check these identities immediately even
		// when the surrounding import defers its foreign keys.
		dependency{Child: "private_memory_migration_records", Parent: "memory_spaces"},
		dependency{Child: "private_memory_migration_records", Parent: "team_memberships"},
		dependency{Child: "private_memory_erased_operations", Parent: "teams"},
		dependency{Child: "semantic_assessments", Parent: "knowledge_ingests"},
		dependency{Child: "topic_record_heads", Parent: "topic_membership_revision_payloads"},
		dependency{Child: "topic_assignment_outcomes", Parent: "topic_record_heads"},
		dependency{Child: "community_placement_outcomes", Parent: "topic_record_heads"})
	result := []string{}
	for len(result) < len(names) {
		advanced := false
		for _, name := range names {
			if !known[name] {
				continue
			}
			ready := true
			for _, dependency := range dependencies {
				if dependency.Child == name && dependency.Parent != name && known[dependency.Parent] {
					ready = false
					break
				}
			}
			if ready {
				result = append(result, name)
				known[name] = false
				advanced = true
			}
		}
		if !advanced {
			return nil, transfer.ErrBlocked
		}
	}
	return result, nil
}

func orderTransferCopiesTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job uuid.UUID, name string, copies []string) ([]string, error) {
	var idField, parentField string
	switch name {
	case "evidence_source_revisions":
		idField, parentField = "source_revision_id", "supersedes_revision_id"
	case "remember_attempts":
		idField, parentField = "attempt_id", "canonical_attempt_id"
	case "topic_publications":
		idField, parentField = "publication_id", "rollback_of"
	default:
		return copies, nil
	}
	indices := make(map[uuid.UUID]int, len(copies))
	parents := make([]uuid.UUID, len(copies))
	for index, copyID := range copies {
		record, _, err := readStagedRecordTx(tx, identity, job, copyID)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(record.Row, &fields); err != nil {
			return nil, err
		}
		var id uuid.UUID
		if json.Unmarshal(fields[idField], &id) != nil || id == uuid.Nil || json.Unmarshal(fields[parentField], &parents[index]) != nil {
			return nil, transfer.ErrIntegrity
		}
		if _, exists := indices[id]; exists {
			return nil, transfer.ErrIntegrity
		}
		indices[id] = index
	}
	children := make([][]int, len(copies))
	ready := make([]int, 0, len(copies))
	for index, parent := range parents {
		if parent == uuid.Nil {
			ready = append(ready, index)
			continue
		}
		parentIndex, exists := indices[parent]
		if !exists {
			return nil, transfer.ErrIntegrity
		}
		children[parentIndex] = append(children[parentIndex], index)
	}
	result := make([]string, 0, len(copies))
	for cursor := 0; cursor < len(ready); cursor++ {
		index := ready[cursor]
		result = append(result, copies[index])
		ready = append(ready, children[index]...)
	}
	if len(result) != len(copies) {
		return nil, transfer.ErrIntegrity
	}
	return result, nil
}

func insertRecordTx(tx *gorm.DB, name string, row json.RawMessage) error {
	var columns []string
	if err := tx.Raw("SELECT attname FROM pg_attribute WHERE attrelid=?::regclass AND attnum>0 AND NOT attisdropped AND attgenerated='' ORDER BY attnum", "public."+name).Scan(&columns).Error; err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(row, &fields); err != nil {
		return err
	}
	// A source can never grant the destination permission to generate headings.
	if name == "remember_headings" {
		delete(fields, "local_heading_intake")
		delete(fields, "checked_at")
	}
	selected := []string{}
	for _, column := range columns {
		if _, ok := fields[column]; ok {
			selected = append(selected, pq.QuoteIdentifier(column))
		}
	}
	if len(selected) == 0 {
		return transfer.ErrIntegrity
	}
	list := strings.Join(selected, ",")
	return tx.Exec("INSERT INTO "+pq.QuoteIdentifier(name)+"("+list+") SELECT "+list+" FROM jsonb_populate_record(NULL::"+pq.QuoteIdentifier(name)+",?::jsonb)", string(row)).Error
}

func preparedFingerprint(job transfer.Job) (string, error) {
	if job.Manifest == nil {
		return "", transfer.ErrIntegrity
	}
	raw, err := json.Marshal(struct {
		Manifest    transfer.Manifest
		Mappings    []transfer.ProviderMapping
		Destination string
		Rebuild     string
		Search      string
	}{*job.Manifest, job.Review.Mappings, job.Review.DestinationFingerprint, job.RebuildApproved, job.SearchFingerprint})
	if err != nil {
		return "", err
	}
	return transfer.Digest(raw), nil
}

func (r *store) PrepareDestination(ctx context.Context, claim transfer.Job) (string, error) {
	identity, err := r.Identity(ctx)
	if err != nil {
		return "", err
	}
	if r.rebuildConfiguration == nil {
		return "", transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return "", err
	}
	var fingerprint string
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Phase != transfer.Preparing {
			return transfer.ErrConflict
		}
		if err := r.checkPublicationPolicyTx(tx, *job); err != nil {
			return err
		}
		if job.SearchPlanned && job.SearchContractFingerprint != config.Contract.Fingerprint {
			return transfer.ErrStale
		}
		if err := checkFenceTx(tx, *job, "staging"); err != nil {
			return err
		}
		if err := validateInventoryReceiptsTx(tx, *job); err != nil {
			return err
		}
		if job.SearchPlanned && job.RebuildReview != nil {
			var pending bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_rebuild_documents WHERE job_id=? AND state<>'complete')", job.ID).Row().Scan(&pending); err != nil {
				return err
			}
			if pending {
				job.Phase = transfer.AwaitingRebuild
				return saveJobTx(tx, *job)
			}
		}
		if err := tx.Exec("SAVEPOINT transfer_constraint_check").Error; err != nil {
			return err
		}
		if err := r.publishRowsTx(tx, identity, *job); err != nil {
			return err
		}
		if err := r.applyTeamSettingsTx(ctx, tx, *job); err != nil {
			return err
		}
		if err := r.publishHistoryTx(tx, identity, *job); err != nil {
			return err
		}
		documents := []protectedRebuildDocument{}
		if !job.SearchPlanned {
			documents, err = r.planTransferSearchTx(ctx, tx, config, *job)
			if err != nil {
				return err
			}
		} else {
			if err := r.publishTransferSearchTx(ctx, tx, identity, *job, config); err != nil {
				return err
			}
		}
		if err := tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error; err != nil {
			return err
		}
		if err := tx.Exec("ROLLBACK TO SAVEPOINT transfer_constraint_check").Error; err != nil {
			return err
		}
		if !job.SearchPlanned {
			if err := r.saveTransferSearchPlanTx(tx, identity, job, config, documents); err != nil {
				return err
			}
			if job.Phase == transfer.AwaitingRebuild {
				return nil
			}
		}
		fingerprint, err = preparedFingerprint(*job)
		return err
	})
	return fingerprint, storageError(err)
}

func (r *store) publishRowsTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job) error {
	if err := transferTx(tx, job.ID); err != nil {
		return err
	}
	if err := lockPublicationMappingsTx(tx, job); err != nil {
		return err
	}
	var fence uuid.UUID
	if err := tx.Raw("SELECT job_id FROM team_transfer_fences WHERE job_id=? AND state='staging' AND NOT invalidated FOR UPDATE", job.ID).Row().Scan(&fence); err != nil {
		return err
	}
	pairing, err := pairingTx(tx, job.PairingID, false)
	if err != nil {
		return err
	}
	if err := r.recheckJobMappingsTx(tx, job, pairing.Request.Challenge); err != nil {
		return err
	}
	if err := tx.Exec("SET CONSTRAINTS ALL DEFERRED").Error; err != nil {
		return err
	}
	order, err := transferInsertOrderTx(tx)
	if err != nil {
		return err
	}
	for _, name := range order {
		if name == "memory_spaces" {
			if err := tx.Exec("DELETE FROM memory_spaces WHERE team_id=? AND private_content_at IS NULL", job.Review.Inventory.TeamID).Error; err != nil {
				return err
			}
		}
		var copies []string
		if err := tx.Raw("SELECT copy_id FROM team_transfer_validated_rows WHERE job_id=? AND section=? ORDER BY copy_id", job.ID, sectionFor(name)).Scan(&copies).Error; err != nil {
			return err
		}
		copies, err = orderTransferCopiesTx(tx, identity, job.ID, name, copies)
		if err != nil {
			return err
		}
		for _, copyID := range copies {
			record, _, err := readStagedRecordTx(tx, identity, job.ID, copyID)
			if err != nil {
				return err
			}
			row, skip, err := mapRecordTx(tx, identity, job, name, record.Row)
			if err != nil {
				return err
			}
			if !skip {
				if err := insertRecordTx(tx, name, row); err != nil {
					return err
				}
			}
		}
	}
	if err := topics.RestoreTransferredSeeds(tx, job.Review.Inventory.TeamID.String()); err != nil {
		return err
	}
	return restorePlacementQueue(tx, job.Review.Inventory.TeamID)
}

// Head insertion schedules discovery before outcomes arrive. Reconcile only
// mapped, current endpoints. Local attempts and retry authority never travel.
func restorePlacementQueue(tx *gorm.DB, team uuid.UUID) error {
	return tx.Exec(`WITH latest AS MATERIALIZED (
      SELECT t.team_id,t.shared_space_id,t.space_generation,t.topic_id,t.material_definition_version,
        t.parent_topic_id,t.placement,p.definition_version parent_version,p.material_definition_version parent_material,
        p.retired parent_retired,o.status,o.parent_topic_id accepted_parent,o.parent_topic_version accepted_version,o.created_at
      FROM topics t
      JOIN LATERAL (SELECT status,parent_topic_id,parent_topic_version,created_at FROM community_placement_outcomes o
        WHERE (o.team_id,o.shared_space_id,o.space_generation,o.topic_id)=(t.team_id,t.shared_space_id,t.space_generation,t.topic_id)
        AND o.topic_version BETWEEN t.material_definition_version AND t.definition_version
        ORDER BY o.created_at DESC,o.outcome_id LIMIT 1) o ON true
      LEFT JOIN topics p ON (p.team_id,p.shared_space_id,p.space_generation,p.topic_id)=
        (t.team_id,t.shared_space_id,t.space_generation,t.parent_topic_id)
      WHERE t.team_id=? AND NOT t.retired
    ), restored AS (
      UPDATE topic_maintenance_community_work w SET parent_topic_id=l.parent_topic_id,parent_topic_version=l.parent_version,
        ready_at=CASE WHEN l.status=l.placement AND l.parent_topic_id IS NOT DISTINCT FROM l.accepted_parent
          AND (l.status='standalone' OR (l.status='placed' AND NOT l.parent_retired
            AND l.accepted_version BETWEEN l.parent_material AND l.parent_version)) THEN NULL ELSE w.ready_at END
      FROM latest l WHERE (w.team_id,w.shared_space_id,w.space_generation,w.topic_id)=
        (l.team_id,l.shared_space_id,l.space_generation,l.topic_id)
      RETURNING l.*
    )
    INSERT INTO topic_maintenance_work(team_id,shared_space_id,space_generation,stage,topic_id,topic_version,state,historical,parent_identity,updated_at)
    SELECT team_id,shared_space_id,space_generation,'community',topic_id,material_definition_version,'failed',true,
      CASE WHEN parent_topic_id IS NOT NULL THEN concat_ws(':',parent_topic_id,parent_material,parent_retired) END,created_at
    FROM restored r WHERE status IN ('failed','ambiguous')
    -- Failures carry no parent fields and the queue is host-local. A later
    -- material parent revision invalidates the failure, unlike an alias edit.
    AND (r.parent_topic_id IS NULL OR EXISTS (
      SELECT FROM topic_record_revisions rev
      WHERE (rev.team_id,rev.shared_space_id,rev.space_generation,rev.record_id,rev.version)=
        (r.team_id,r.shared_space_id,r.space_generation,r.parent_topic_id,r.parent_material)
      AND rev.created_at<=r.created_at))`, team).Error
}

func (r *store) publishHistoryTx(tx *gorm.DB, identity *transfer.PrivateIdentity, job transfer.Job) error {
	cursor := ""
	for {
		var copies []string
		if err := tx.Raw("SELECT copy_id FROM team_transfer_validated_rows WHERE job_id=? AND section=? AND copy_id>? ORDER BY copy_id LIMIT 128", job.ID, sectionFor("audit_log"), cursor).Scan(&copies).Error; err != nil {
			return err
		}
		for _, copyID := range copies {
			record, _, err := readStagedRecordTx(tx, identity, job.ID, copyID)
			if err != nil {
				return err
			}
			if err := importHistoryTx(tx, job, record.Row); err != nil {
				return err
			}
			cursor = copyID
		}
		if len(copies) < 128 {
			// The pre-deletion installer prefix is also used by recovery fixtures.
			var installed bool
			if err := tx.Raw("SELECT to_regclass('public.migration_record_omissions') IS NOT NULL").Row().Scan(&installed); err != nil || !installed {
				return err
			}
			return tx.Exec(`INSERT INTO migration_record_omissions(record_id,team_id,source_table,destination_key,destination_space_id,transfer_job_id)
 SELECT m.record_id,m.team_id,m.source_table,m.destination_key,m.destination_space_id,$1
 FROM private_memory_migration_records m WHERE m.team_id=$2 AND m.completed AND (
 (m.source_table='audit_log' AND NOT EXISTS(SELECT FROM team_transfer_history h
 WHERE h.job_id=$1 AND h.source_event_id=(m.destination_key->>0)::uuid)
 AND NOT EXISTS(SELECT FROM audit_log a WHERE a.id=(m.destination_key->>0)::uuid))
 OR (m.source_table='search_documents' AND m.purged_at IS NULL AND NOT EXISTS(SELECT FROM search_documents d
 WHERE d.team_id=m.team_id AND d.search_document_id=(m.destination_key->>1)::uuid)))`, job.ID, job.Review.Inventory.TeamID).Error
		}
	}
}

func (r *store) Activate(ctx context.Context, claim transfer.Job, proof string) error {
	identity, err := r.Identity(ctx)
	if err != nil {
		return err
	}
	if r.rebuildConfiguration == nil {
		return transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return err
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Phase != transfer.Released || job.Decision != proof || job.PreparedReceipt == "" {
			return transfer.ErrConflict
		}
		if job.Activated {
			return nil
		}
		if err := r.checkPublicationPolicyTx(tx, *job); err != nil {
			return err
		}
		if err := checkFenceTx(tx, *job, "staging"); err != nil {
			return err
		}
		var receipt transfer.ReadyReceipt
		if err := transfer.Verify(job.Review.Source, proof, &receipt); err != nil {
			return err
		}
		if err := transfer.ValidateReceipt(*job, receipt, "release"); err != nil {
			return err
		}
		var prepared transfer.ReadyReceipt
		if err := transfer.Verify(job.Review.Destination, job.PreparedReceipt, &prepared); err != nil {
			return err
		}
		if err := transfer.ValidateReceipt(*job, prepared, "prepared"); err != nil {
			return err
		}
		if prepared.PreparedFingerprint != receipt.PreparedFingerprint {
			return transfer.ErrIntegrity
		}
		if job.SearchContractFingerprint != config.Contract.Fingerprint {
			return transfer.ErrStale
		}
		if err := r.publishRowsTx(tx, identity, *job); err != nil {
			return err
		}
		if err := r.applyTeamSettingsTx(ctx, tx, *job); err != nil {
			return err
		}
		if err := r.publishHistoryTx(tx, identity, *job); err != nil {
			return err
		}
		if job.RebuildReview != nil && job.RebuildReview.Contract.Fingerprint != config.Contract.Fingerprint {
			return transfer.ErrStale
		}
		if err := r.publishTransferSearchTx(ctx, tx, identity, *job, config); err != nil {
			return err
		}
		job.Activated = true
		if err := tx.Exec("UPDATE team_transfer_fences SET state='active',updated_at=clock_timestamp() WHERE job_id=? AND state='staging' AND NOT invalidated", job.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_copies copy SET state='active',owner_membership_id=space.owner_membership_id FROM memory_spaces space WHERE copy.job_id=? AND copy.space_id=space.id AND copy.generation=space.generation", job.ID).Error; err != nil {
			return err
		}
		return saveJobTx(tx, *job)
	}))
}

func (r *store) FinishRebuild(ctx context.Context, claim transfer.Job) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Phase != transfer.Rebuilding || job.RebuildApproved == "" {
			return transfer.ErrConflict
		}
		var pending bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_rebuild_documents WHERE job_id=? AND state<>'complete')", job.ID).Row().Scan(&pending); err != nil {
			return err
		}
		if pending {
			return transfer.ErrConflict
		}
		if err := tx.Raw("SELECT encode(sha256(convert_to(COALESCE(string_agg(id::text||':'||encode(sha256(convert_to(vector_ciphertext,'UTF8')),'hex'),',' ORDER BY id),''),'UTF8')),'hex') FROM team_transfer_rebuild_documents WHERE job_id=?", job.ID).Row().Scan(&job.SearchFingerprint); err != nil {
			return err
		}
		job.Phase = transfer.Preparing
		if job.Decision != "" {
			job.Phase = transfer.Released
		}
		return saveJobTx(tx, *job)
	}))
}
