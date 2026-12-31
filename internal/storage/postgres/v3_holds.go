package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"math"

	"github.com/markhuangai/dense-mem/internal/domain"
	"gorm.io/gorm"
)

// Pages contain only the immutable keys, never the reason or release state.
// Ordering by the unique hold ID admits a streaming comparison after growth.
const holdsPerPage = 1000

func publishHolds(ctx context.Context, tx *sql.Tx) (inventoryDigest, error) {
	var count int64
	if err := tx.QueryRowContext(ctx, `WITH local_holds AS (
 SELECT id,team_id,space_id,(row_number() OVER (ORDER BY id)-1)/$1::bigint AS page
 FROM private_memory_legal_holds h WHERE NOT EXISTS (SELECT FROM team_transfer_fences f
 WHERE f.team_id=h.team_id AND f.direction='destination' AND f.state='active')
 ), saved AS (
 INSERT INTO v2_compatibility_markers(marker_kind,version,status,metadata)
 SELECT 'v3_hold_page','dense-mem.v3.holds.v1.'||lpad(page::text,19,'0'),'compatible',
 jsonb_build_object('ids',jsonb_agg(jsonb_build_array(team_id,space_id,id) ORDER BY id))
 FROM local_holds GROUP BY page RETURNING marker_id
 ) SELECT count(*) FROM local_holds`, holdsPerPage).Scan(&count); err != nil {
		return inventoryDigest{}, err
	}
	return readHoldPages(ctx, tx, count, false)
}

func verifyHolds(ctx context.Context, tx gorm.ConnPool, want inventoryDigest, a admission) error {
	got, err := readHoldPages(ctx, tx, want.Count, a.localHistory())
	if err != nil {
		return err
	}
	if got != want || (a.origin == domain.V3Fresh && got.Count != 0) {
		return refused("private_memory_legal_holds", "hold inventory changed")
	}
	return nil
}

func readHoldPages(ctx context.Context, tx gorm.ConnPool, total int64, local bool) (inventoryDigest, error) {
	var out inventoryDigest
	if total < 0 {
		return out, refused("private_memory_legal_holds", "invalid hold count")
	}
	rows, err := tx.QueryContext(ctx, originSQL(`SELECT version, status='compatible',
 CASE WHEN jsonb_typeof(metadata->'ids')='array' THEN jsonb_array_length(metadata->'ids') ELSE 0 END,
 CASE WHEN jsonb_typeof(metadata->'ids') IS DISTINCT FROM 'array' THEN false
 WHEN jsonb_array_length(metadata->'ids') BETWEEN 1 AND $1 THEN
   (SELECT bool_and((k=jsonb_build_array(h.team_id,h.space_id,h.id) AND h.id IS NOT NULL
      AND NOT EXISTS(SELECT FROM historical_team_origins f WHERE f.team_id=h.team_id)) IS TRUE)
    FROM jsonb_array_elements(metadata->'ids') k
    LEFT JOIN private_memory_legal_holds h ON h.id=CASE WHEN pg_input_is_valid(k->>2,'uuid') THEN (k->>2)::uuid END)
 ELSE false END,
 sha256(convert_to(metadata::text,'UTF8'))
 FROM v2_compatibility_markers WHERE marker_kind='v3_hold_page' ORDER BY version COLLATE "C"`, local), holdsPerPage)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	hash := sha256.New()
	for rows.Next() {
		var version string
		var compatible, present bool
		var size int64
		var digest []byte
		if err := rows.Scan(&version, &compatible, &size, &present, &digest); err != nil {
			return out, err
		}
		if !compatible || !present || size <= 0 || size != min(total-out.Count, int64(holdsPerPage)) || size > math.MaxInt64-out.Count ||
			version != fmt.Sprintf("dense-mem.v3.holds.v1.%019d", out.Count/holdsPerPage) {
			return out, refused("private_memory_legal_holds", "invalid hold page or missing original hold")
		}
		hash.Write(digest)
		out.Count += size
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if out.Count != total {
		return out, refused("private_memory_legal_holds", "missing hold page")
	}
	if total > 0 {
		out.Digest = fmt.Sprintf("%x", hash.Sum(nil))
	}
	return out, nil
}
