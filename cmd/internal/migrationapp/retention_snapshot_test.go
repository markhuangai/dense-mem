//go:build integration || staging_rehearsal

package migrationapp

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// Only these static labels and numeric aggregates cross the rehearsal boundary.
// A nil entry denotes an absent relation. A present, empty relation has zero rows.
type RetentionInventory struct {
	Tables         map[string]*relationSize
	Mappings       []mappingGroup
	Writers, Shown int64
	Truncated      bool
	ActiveHolds    int64
}

type relationSize struct {
	Rows, TableBytes, IndexBytes int64
}

type mappingGroup struct {
	Imported, Sealed, Purged, Supporting bool
	Rows, EstimatedRowBytes              int64
}

func RetentionSnapshot(t *testing.T, ctx context.Context, db *gorm.DB) RetentionInventory {
	t.Helper()
	out := RetentionInventory{Tables: make(map[string]*relationSize)}
	err := storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		for _, name := range []string{
			"goose_db_version", "v2_compatibility_markers", "data_migration_runs", "data_migration_checkpoints",
			"private_memory_migration_state", "private_memory_migration_constraints", "private_memory_migration_records",
			"private_memory_legal_holds", "v2_migration_runs", "v2_migration_checkpoints", "v2_migration_corpus_items",
			"v2_migration_source_maps", "v2_migration_operator_actions", "v2_migration_gate_results",
			"v2_migration_errors", "v2_migration_exclusions",
		} {
			var present bool
			if err := tx.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+name).Row().Scan(&present); err != nil {
				return err
			}
			if !present {
				out.Tables[name] = nil
				continue
			}
			var size relationSize
			var total int64
			if err := tx.Raw(`SELECT count(*),pg_table_size(?::regclass),pg_indexes_size(?::regclass),
				pg_total_relation_size(?::regclass) FROM public.`+name, "public."+name, "public."+name, "public."+name).
				Row().Scan(&size.Rows, &size.TableBytes, &size.IndexBytes, &total); err != nil {
				return err
			}
			if size.TableBytes+size.IndexBytes != total {
				return errors.New("inconsistent relation size")
			}
			out.Tables[name] = &size
		}
		// The installer has admitted either an empty database, the v2
		// checkpoint or a v3 prefix before invoking this observation.
		if out.Tables["private_memory_migration_state"] == nil {
			return nil
		}
		var fresh, local bool
		if err := tx.Raw("SELECT EXISTS(SELECT FROM v2_compatibility_markers WHERE marker_kind='v3_fresh'), to_regclass('public.historical_team_origins') IS NOT NULL").Row().Scan(&fresh, &local); err != nil {
			return err
		}
		origin := domain.V3Upgrade
		if fresh {
			origin = domain.V3Fresh
		}
		// Verify the historical origin and local receipts in
		// the very snapshot used to distinguish imports from local moves.
		if err := storage.VerifyV3Lineage(ctx, tx.Statement.ConnPool, origin); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT coalesce((report->>'ownership_mapping_count')::bigint,0),
			coalesce(jsonb_array_length(report->'ownership_mappings'),0),
			coalesce((report->>'ownership_mappings_truncated')::boolean,false),
			(SELECT count(*) FROM private_memory_legal_holds h WHERE released_at IS NULL AND NOT (to_jsonb(h) ->> 'retired_at' IS NOT NULL))
			FROM private_memory_migration_state WHERE singleton`).Row().Scan(&out.Writers, &out.Shown, &out.Truncated, &out.ActiveHolds); err != nil {
			return err
		}
		origins := `(SELECT team_id FROM team_transfer_fences WHERE direction='destination' AND state='active')`
		if local {
			origins = "historical_team_origins"
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM ` + origins + ` f WHERE f.team_id=m.team_id) AS imported,
				m.sealed, m.purged_at IS NOT NULL AS purged, m.supporting_copy AS supporting,
				count(*) AS rows, sum(pg_column_size(m))::bigint AS estimated_row_bytes
			FROM private_memory_migration_records m GROUP BY 1,2,3,4 ORDER BY 1,2,3,4`).Scan(&out.Mappings).Error; err != nil {
			return err
		}
		var count int64
		for _, group := range out.Mappings {
			count += group.Rows
		}
		if count != out.Tables["private_memory_migration_records"].Rows || out.Shown > out.Writers || out.Truncated != (out.Shown < out.Writers) {
			return errors.New("inconsistent inventory counts")
		}
		return nil
	})
	if err != nil {
		t.Fatal("retention inventory failed validation")
	}
	return out
}

type stageHook struct {
	infoLogger
	hook func(string)
}

func (l stageHook) Info(message string, args ...any) {
	l.infoLogger.Info(message, args...)
	if message != "postgres_v3_migration" {
		return
	}
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == "stage" {
			l.hook(args[i+1].(string))
			return
		}
	}
}

// StopAtV3Entry leaves exactly the committed prefix shipped by RC.6–8.
func StopAtV3Entry(t *testing.T, db *gorm.DB) {
	t.Helper()
	stopAfterNextCommit(t, db, storage.V3EntryVersion)
}

// AdvanceToV3Integrity starts at the entry-only prefix and stops before retirement.
func AdvanceToV3Integrity(t *testing.T, db *gorm.DB) {
	t.Helper()
	stopAfterNextCommit(t, db, storage.V3IntegrityVersion)
}

// AdvanceToV3OAuthRetirement stops before the separate feedback disposal.
func AdvanceToV3OAuthRetirement(t *testing.T, db *gorm.DB) {
	t.Helper()
	stopAfterNextCommit(t, db, storage.V3OAuthRetirementVersion)
}

// AdvanceToV3Deletion reaches the last prefix before the local history step.
func AdvanceToV3Deletion(t *testing.T, db *gorm.DB) {
	t.Helper()
	stopAfterNextCommit(t, db, storage.V3RecallRetirementVersion)
	stopAfterNextCommit(t, db, storage.V3AuditRetentionVersion)
	stopAfterNextCommit(t, db, storage.V3DeletionVersion)
}

func stopAfterNextCommit(t *testing.T, db *gorm.DB, want int64) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := RunUp(ctx, db, time.Minute, stageHook{slog.New(slog.DiscardHandler), func(stage string) {
		if stage == "committed" {
			cancel()
		}
	}})
	var version int64
	if err == nil || db.Raw("SELECT max(version_id) FROM goose_db_version").Row().Scan(&version) != nil || version != want {
		t.Fatalf("installer did not stop at committed version %d, got %d", want, version)
	}
}
