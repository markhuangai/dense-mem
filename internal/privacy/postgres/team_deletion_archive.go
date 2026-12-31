package postgres

import (
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
)

func deletionJoin(fk privateMigrationForeignKey) string {
	parts := make([]string, len(fk.Columns))
	for i, col := range fk.Columns {
		parts[i] = "c." + pq.QuoteIdentifier(col) + "=p." + pq.QuoteIdentifier(fk.ParentColumns[i])
	}
	return strings.Join(parts, " AND ")
}

func deletedTeamTx(tx *gorm.DB, team uuid.UUID) (bool, error) {
	// Recovery can run against the preceding schema before deletion is installed.
	var installed, deleted bool
	if err := tx.Raw("SELECT to_regclass('public.team_deletions') IS NOT NULL").Row().Scan(&installed); err != nil || !installed {
		return false, err
	}
	err := tx.Raw("SELECT EXISTS(SELECT FROM team_deletions WHERE team_id=?)", team).Row().Scan(&deleted)
	return deleted, err
}

// Support is local structural data. It must never enlarge the set of
// canonical records approved for an independent erasure.
func purgeLocalSupportTx(tx *gorm.DB, team, owner uuid.UUID, ordered []string, tables map[string]*privateMigrationTable) error {
	deleted, err := deletedTeamTx(tx, team)
	if err != nil || !deleted {
		return err
	}
	type support struct {
		Table string
		Space uuid.UUID
	}
	var targets []support
	if err := tx.Raw(`SELECT DISTINCT m.source_table AS "table",m.destination_space_id AS space
 FROM retained_team_records r JOIN private_memory_migration_records m USING(team_id,record_id)
 WHERE r.team_id=? AND r.disposition='support' AND ?=ANY(r.human_memberships)
 AND m.completed AND m.purged_at IS NULL AND m.sealed AND m.supporting_copy`, team, owner).Scan(&targets).Error; err != nil {
		return err
	}
	for _, name := range ordered {
		for _, target := range targets {
			if target.Table != name {
				continue
			}
			if err := tx.Exec("SELECT set_config('app.private_erasure_space_id',?,true)", target.Space.String()).Error; err != nil {
				return err
			}
			q := `WITH removed AS (DELETE FROM ` + pq.QuoteIdentifier(name) + ` p
 USING private_memory_migration_records m JOIN retained_team_records r USING(team_id,record_id)
 WHERE m.team_id=? AND m.source_table=? AND m.destination_space_id=? AND m.purged_at IS NULL
 AND m.destination_key=` + migrationKeySQL("p", tables[name].Key) + ` AND p.team_id=m.team_id AND p.space_id=m.destination_space_id
 AND r.disposition='support' AND ?=ANY(r.human_memberships)`
			for _, child := range ordered {
				for _, fk := range tables[child].ForeignKeys {
					if fk.Parent == name {
						q += " AND NOT EXISTS(SELECT FROM " + pq.QuoteIdentifier(child) + " c WHERE " + deletionJoin(fk) + ")"
					}
				}
			}
			q += ` RETURNING m.record_id)
 UPDATE private_memory_migration_records SET purged_at=now() WHERE team_id=? AND record_id IN (SELECT record_id FROM removed)`
			if err := tx.Exec(q, team, name, target.Space, owner, team).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
