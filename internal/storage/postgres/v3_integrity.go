package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"gorm.io/gorm"
)

const integrityVersion = "dense-mem.v3.integrity.v1"

// This is a host-local receipt. Only immutable attribution goes into it.
// Placement, transfers, erasure and live access still use the current rows.
type integrityProof struct {
	Origin    string                               `json:"origin"`
	Step      int64                                `json:"step"`
	Writers   []privacy.PrivateMemoryWriterMapping `json:"ownership_mappings"`
	Total     int64                                `json:"ownership_mapping_count"`
	Truncated bool                                 `json:"ownership_mappings_truncated"`
	Retained  json.RawMessage                      `json:"retained"`
	Mappings  inventoryDigest                      `json:"mappings"`
	Holds     inventoryDigest                      `json:"holds"`
}

type inventoryDigest struct {
	Count  int64  `json:"count"`
	Digest string `json:"digest"`
}

// VerifyV3Authority runs inside the caller's repeatable read system snapshot.
// The installer has already checked the full source manifest and catalog.
func VerifyV3Authority(ctx context.Context, tx gorm.ConnPool, origin string) error {
	history, err := readHistory(ctx, tx)
	if err != nil {
		return err
	}
	a, versions, err := classifyHistory(history)
	if err != nil {
		return err
	}
	if a.origin != origin || len(versions) < 4 || versions[0] != V3EntryVersion || versions[1] != V3IntegrityVersion || versions[2] != V3OAuthRetirementVersion || versions[3] != V3RecallRetirementVersion {
		return refused("v3 authority", "missing integrity history or incompatible origin")
	}
	for i := 4; i < len(versions); i++ {
		if versions[i] <= versions[i-1] {
			return refused("v3 authority", "invalid subsequent history")
		}
	}
	var retiredOK bool
	if err := tx.QueryRowContext(ctx, `SELECT bool_and((to_regclass('public.'||name) IS NULL)=$1)
 FROM unnest($2::text[]) name`, a.retired, pq.Array(controlTables)).Scan(&retiredOK); err != nil {
		return err
	}
	if !retiredOK {
		return refused("retirement", "detached tables and receipt disagree")
	}
	return verifyIntegrity(ctx, tx, origin, true)
}

var controlTables = func() []string {
	var names []string
	for name := range checkpointCatalog {
		if strings.HasPrefix(name, "v2_migration_") {
			names = append(names, name)
		}
	}
	return names
}()

func publishIntegrity(ctx context.Context, tx *sql.Tx, origin, ddl string) error {
	proof := integrityProof{Origin: origin, Step: V3IntegrityVersion, Writers: []privacy.PrivateMemoryWriterMapping{}, Retained: json.RawMessage("[]")}
	if origin == domain.V3Upgrade {
		// Keep the original cursor. Newer rows may already have displaced
		// that key from the end of the table since the v2 conversion.
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT report FROM private_memory_migration_state WHERE singleton").Scan(&raw); err != nil {
			return err
		}
		var report privacy.PrivateMemoryMigrationReport
		if err := json.Unmarshal(raw, &report); err != nil {
			return refused("private_memory_migration_state", "unreadable writer inventory")
		}
		if report.Mappings != nil {
			proof.Writers = report.Mappings
		}
		proof.Total, proof.Truncated = report.MappingCount, report.MappingsTruncated
		keys, err := retainedKeys(ctx, tx)
		if err != nil {
			return err
		}
		proof.Retained = keys
	}
	var err error
	proof.Mappings, err = mappingDigest(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, ddl); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE POLICY v3_publish ON public.v2_compatibility_markers FOR INSERT WITH CHECK (
   current_setting('app.tx_mode',true)='system' AND status='compatible' AND
   ((marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1') OR
    (marker_kind='v3_hold_page' AND version ~ '^dense-mem[.]v3[.]holds[.]v1[.][0-9]{19}$')))`); err != nil {
		return err
	}
	if origin == domain.V3Upgrade {
		proof.Holds, err = publishHolds(ctx, tx)
		if err != nil {
			return err
		}
	}
	body, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO public.v2_compatibility_markers(marker_kind,version,status,metadata,gate_report_hash)
 SELECT 'v3_integrity',$1,'compatible',$2::jsonb,encode(sha256(convert_to($2::jsonb::text,'UTF8')),'hex')`, integrityVersion, string(body)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DROP POLICY v3_publish ON public.v2_compatibility_markers")
	return err
}

// Do not bind the destination generation or the time of a purge. Both change
// during legitimate erasure. The placement query checks them against live data.
func mappingDigest(ctx context.Context, tx gorm.ConnPool) (inventoryDigest, error) {
	var result inventoryDigest
	rows, err := tx.QueryContext(ctx, `SELECT sha256(convert_to(jsonb_build_array(m.record_id,m.team_id,m.source_table,m.source_key,
   m.source_space_id,m.source_generation,m.original_membership_ids,m.destination_space_id,m.destination_key,
   m.destination_membership_id,m.supporting_copy,m.sealed,m.projection_rebuilt)::text,'UTF8'))
 FROM private_memory_migration_records m
 WHERE NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=m.team_id AND f.direction='destination' AND f.state='active')
 ORDER BY m.record_id`)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	hash := sha256.New()
	for rows.Next() {
		var fingerprint []byte
		if err := rows.Scan(&fingerprint); err != nil {
			return result, err
		}
		hash.Write(fingerprint)
		result.Count++
	}
	result.Digest = fmt.Sprintf("%x", hash.Sum(nil))
	return result, rows.Err()
}

func verifyIntegrity(ctx context.Context, tx gorm.ConnPool, origin string, retired bool) error {
	var body []byte
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT
   (SELECT metadata FROM v2_compatibility_markers WHERE marker_kind='v3_integrity' AND version=$3),
   count(*) FILTER(WHERE marker_kind=$1 AND version=$2 AND status='compatible' AND metadata->>'entry'='20261226010001')=1
   AND count(*) FILTER(WHERE marker_kind='v3_integrity' AND version=$3 AND status='compatible'
      AND gate_report_hash=encode(sha256(convert_to(metadata::text,'UTF8')),'hex'))=1
   AND count(*) FILTER(WHERE marker_kind<>'v3_hold_page')=2
 FROM v2_compatibility_markers WHERE marker_kind LIKE 'v3%'`, origin, domain.V3AuthorityVersion, integrityVersion).Scan(&body, &valid)
	if err != nil {
		return err
	}
	var proof integrityProof
	if !valid || json.Unmarshal(body, &proof) != nil || proof.Origin != origin || proof.Step != V3IntegrityVersion {
		return refused("v3 authority", "invalid origin or integrity receipt")
	}
	if err := verifyWriterInventory(ctx, tx, proof, body); err != nil {
		return err
	}
	if err := verifyPrivateMappings(ctx, tx, origin, body, retired); err != nil {
		return err
	}
	mappings, err := mappingDigest(ctx, tx)
	if err != nil {
		return err
	}
	if proof.Mappings != mappings {
		return refused("private_memory_migration_records", "local mapping identity or ownership changed")
	}
	if origin == domain.V3Upgrade {
		if err := verifyRetained(ctx, tx, proof.Retained); err != nil {
			return err
		}
	} else if proof.Total != 0 || string(proof.Retained) != "[]" || proof.Holds != (inventoryDigest{}) || mappings.Count != 0 {
		return refused("v3 authority", "unexpected local history on fresh installation")
	}
	return verifyHolds(ctx, tx, proof.Holds, origin)
}

func verifyWriterInventory(ctx context.Context, tx gorm.ConnPool, p integrityProof, body []byte) error {
	n := int64(len(p.Writers))
	if p.Writers == nil || n > 1000 || n > p.Total || p.Truncated != (p.Total > n) {
		return refused("private_memory_migration_records", "invalid writer inventory")
	}
	if n == 0 {
		return nil
	}
	var ok bool
	if err := tx.QueryRowContext(ctx, `WITH writers AS (
 SELECT * FROM jsonb_to_recordset($1::jsonb->'ownership_mappings')
 AS w(team_id uuid,source_space_id uuid,source_generation bigint,original_owner_id uuid,owner_membership_id uuid))
 SELECT count(*)=$2 AND count(DISTINCT (w.team_id,w.source_space_id,w.owner_membership_id))=$2 FROM writers w
 JOIN ownership_aliases a ON a.team_id=w.team_id AND a.legacy_owner_id=w.original_owner_id
 JOIN team_memberships u ON u.team_id=w.team_id AND u.actor_identity_id=a.canonical_identity_id AND u.id=w.owner_membership_id
 JOIN memory_spaces s ON s.team_id=w.team_id AND s.id=w.source_space_id AND s.kind='private' AND s.generation>=w.source_generation
 WHERE w.source_generation>0 AND NOT EXISTS (SELECT FROM team_transfer_fences f
 WHERE f.team_id=w.team_id AND f.direction='destination' AND f.state='active')`, string(body), n).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return refused("private_memory_migration_records", "unverified writer identity")
	}
	return nil
}

func retainedKeys(ctx context.Context, tx gorm.ConnPool) (json.RawMessage, error) {
	var keys []byte
	err := tx.QueryRowContext(ctx, `SELECT jsonb_agg(jsonb_build_object('work_unit',work_unit,'rows',row_count,'last_key',cursor) ORDER BY work_unit)
      FROM data_migration_checkpoints WHERE phase='verify' AND
       ((migration_version=20261113010001 AND work_unit IN ('private_memory_legal_holds','private_memory_erasure_operations',
        'private_memory_erasure_idempotency_keys','private_memory_erased_operations','private_memory_retention_runs'))
        OR (migration_version=20261124010001 AND work_unit IN ('translated_topic_markers','retired_definition_markers')))`).Scan(&keys)
	return keys, err
}

func verifyRetained(ctx context.Context, tx gorm.ConnPool, keys json.RawMessage) error {
	var ok bool
	if err := tx.QueryRowContext(ctx, referenceText("v3_retained.sql"), string(keys)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return refused("v2.9.9", "incomplete retained records")
	}
	return nil
}
