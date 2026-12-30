package postgres

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/contract"
)

// The converter used a space-wide writer list for diagnostics, feedback,
// conflicts and audits. It is an allowlist, never proof of a contribution.
// Only keep a mixed record when its own source references and exact text
// establish authorship. All content-bearing work tables are transaction-local.
func inventoryArchiveTx(tx *gorm.DB, team uuid.UUID, ordered []string, tables map[string]*privateMigrationTable) error {
	if err := tx.Exec(`CREATE TEMP TABLE deletion_writers ON COMMIT DROP AS
 SELECT m.id AS member,a.legacy_owner_id AS owner,i.kind='human' AS human
 FROM team_memberships m JOIN actor_identities i ON i.id=m.actor_identity_id
 LEFT JOIN ownership_aliases a ON a.team_id=m.team_id AND a.canonical_identity_id=m.actor_identity_id
 WHERE m.team_id=?`, team).Error; err != nil {
		return err
	}
	if err := tx.Exec(`CREATE TEMP TABLE archive_rows(
 record_id uuid PRIMARY KEY, relation_name text NOT NULL, row_key jsonb NOT NULL, destination uuid NOT NULL,
 owners uuid[] NOT NULL, supporting boolean NOT NULL, author uuid, unit uuid NOT NULL,
 disposition text, humans uuid[], UNIQUE(relation_name,row_key)) ON COMMIT DROP`).Error; err != nil {
		return err
	}
	var present bool
	if err := tx.Raw("SELECT EXISTS(SELECT FROM memory_spaces WHERE team_id=? AND migration_archive)", team).Row().Scan(&present); err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := tx.Exec(`CREATE TEMP TABLE archive_authors(unit uuid,member uuid,human boolean,PRIMARY KEY(unit,member)) ON COMMIT DROP`).Error; err != nil {
		return err
	}
	for _, name := range append(append([]string{}, ordered...), "audit_log") {
		table := tables[name]
		id := migrationKeySQL("r", table.Key)
		space := "r.space_id"
		if name == "audit_log" {
			space = "r.memory_space_id"
		}
		unit := "m.record_id"
		if strings.HasPrefix(name, "evidence_conflict_") {
			unit = "r.conflict_id"
		}
		q := `INSERT INTO archive_rows(record_id,relation_name,row_key,destination,owners,supporting,author,unit)
   SELECT m.record_id,m.source_table,m.destination_key,m.destination_space_id,m.original_membership_ids,m.supporting_copy,
   coalesce(to_jsonb(r)->>'owner_profile_id',to_jsonb(r)->>'actor_profile_id',to_jsonb(r)->>'profile_id',
      to_jsonb(r)->>'alias_owner_profile_id')::uuid,` + unit + `
   FROM private_memory_migration_records m JOIN ` + pq.QuoteIdentifier(name) + ` r ON m.destination_key=` + id + `
   AND r.team_id=m.team_id AND ` + space + `=m.destination_space_id
   WHERE m.team_id=? AND m.source_table=? AND m.completed AND m.sealed AND m.purged_at IS NULL`
		switch name {
		case "remember_attempt_diagnostics", "remember_invocation_diagnostics", "remember_failure_artifacts", "session_submission_diagnostics":
			q += " AND r.expires_at > statement_timestamp()"
		}
		if err := tx.Exec(q, team, name).Error; err != nil {
			return fmt.Errorf("inventory sealed %s: %w", name, err)
		}
	}
	// Confirm both sides of each position from canonical evidence and occurrence.
	// A sealed position keeps the original fragment ID. An occurrence moved
	// to its writer's space may now point at a verified supporting copy.
	if err := tx.Exec(`INSERT INTO archive_authors
 SELECT DISTINCT p.conflict_id,w.member,w.human
 FROM evidence_conflict_positions p JOIN archive_rows a ON a.relation_name='evidence_conflict_positions'
 AND a.row_key=jsonb_build_array(p.team_id,p.position_id)
 JOIN evidence_fragments f ON f.team_id=p.team_id AND f.fragment_id=p.canonical_evidence_id
 AND f.owner_profile_id=p.canonical_owner_profile_id
 JOIN evidence_occurrences o ON o.team_id=p.team_id AND o.occurrence_id=p.occurrence_id
 AND o.owner_profile_id=p.occurrence_owner_profile_id
 JOIN deletion_writers w ON w.owner=o.owner_profile_id AND w.member=ANY(a.owners)
 WHERE p.team_id=? AND substring(o.content FROM p.span_start+1 FOR p.span_end-p.span_start)=p.quote
 AND o.canonical_owner_profile_id=f.owner_profile_id
 AND (o.canonical_fragment_id=f.fragment_id OR EXISTS(
  SELECT FROM private_memory_migration_records pos
  JOIN private_memory_migration_records cp ON cp.team_id=pos.team_id AND cp.source_space_id=pos.source_space_id
  JOIN deletion_writers author ON author.owner=f.owner_profile_id AND author.member=ANY(a.owners)
  WHERE pos.record_id=a.record_id AND pos.team_id=p.team_id AND cp.source_table='evidence_fragments'
   AND cp.source_key=jsonb_build_array(f.team_id,f.fragment_id) AND cp.original_membership_ids=ARRAY[author.member]
   AND cp.destination_key=jsonb_build_array(o.team_id,o.canonical_fragment_id)
   AND cp.destination_space_id=o.space_id AND cp.destination_membership_id=w.member
   AND cp.supporting_copy AND NOT cp.sealed AND cp.completed AND cp.purged_at IS NULL))
 ON CONFLICT DO NOTHING`, team).Error; err != nil {
		return err
	}
	// Only server-owned citation fields on a bound event can prove that a
	// second writer contributed. Do not search nested user or provider input.
	if err := inventoryBoundAuthors(tx, team, tables); err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE archive_rows a SET humans=proof.members,disposition=CASE
 WHEN a.relation_name IN ('evidence_conflict_positions','evidence_conflict_events') THEN 'child'
 WHEN proof.has_key THEN 'mixed' ELSE 'human' END
 FROM (SELECT unit,array_agg(member ORDER BY member) FILTER(WHERE human) members,bool_or(NOT human) has_key
 FROM archive_authors GROUP BY unit HAVING bool_or(human)) proof
 WHERE proof.unit=a.unit AND NOT a.supporting`).Error; err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE archive_rows a SET disposition='human',humans=ARRAY[w.member]
 FROM deletion_writers w WHERE a.author=w.owner AND w.human AND w.member=ANY(a.owners)
 AND NOT a.supporting AND a.disposition IS NULL AND a.relation_name NOT LIKE 'evidence_conflict_%'
 AND cardinality(a.owners)=1 AND a.relation_name NOT IN ('audit_log','recall_feedback_events',
 'remember_attempt_diagnostics','remember_invocation_diagnostics','remember_failure_artifacts','semantic_assessments',
 'session_extraction_checkpoints','session_submission_diagnostics')`).Error; err != nil {
		return err
	}
	// An exact alias is a link, not an independent submission. If either
	// fragment is being removed, leave the link to the normal FK purge.
	if err := tx.Exec(`UPDATE archive_rows a SET disposition=NULL, humans=NULL
 FROM evidence_exact_aliases e WHERE a.relation_name='evidence_exact_aliases'
 AND a.row_key=jsonb_build_array(e.team_id,e.alias_fragment_id) AND e.team_id=?
 AND EXISTS(SELECT FROM evidence_fragments f JOIN deletion_writers w ON w.owner=f.owner_profile_id
 WHERE f.team_id=e.team_id AND f.fragment_id IN (e.alias_fragment_id,e.canonical_fragment_id) AND NOT w.human)`, team).Error; err != nil {
		return err
	}
	// A sealed session or other mandatory parent in the same archive may
	// support more than one writer. Follow real FK edges until stable.
	for {
		var changed int64
		for _, name := range ordered {
			child := tables[name]
			for _, fk := range child.ForeignKeys {
				parent := tables[fk.Parent]
				if parent == nil || detachableColumn(name, fk.Parent) != "" {
					continue
				}
				result := tx.Exec(`WITH linked AS (
     SELECT pr.record_id,array_agg(DISTINCT human ORDER BY human) humans FROM archive_rows cr
     JOIN `+pq.QuoteIdentifier(name)+` c ON cr.row_key=`+migrationKeySQL("c", child.Key)+`
     JOIN `+pq.QuoteIdentifier(parent.Name)+` p ON `+deletionJoin(fk)+`
     JOIN archive_rows pr ON pr.relation_name=? AND pr.row_key=`+migrationKeySQL("p", parent.Key)+`
      AND pr.destination=cr.destination
     CROSS JOIN LATERAL unnest(cr.humans) human
     WHERE cr.relation_name=? AND cr.disposition IS NOT NULL AND pr.supporting
     GROUP BY pr.record_id)
     UPDATE archive_rows r SET disposition='support',
     humans=ARRAY(SELECT DISTINCT v FROM unnest(coalesce(r.humans,'{}')||linked.humans)v ORDER BY v)
     FROM linked WHERE r.record_id=linked.record_id AND NOT coalesce(r.humans,'{}') @> linked.humans`, parent.Name, name)
				if result.Error != nil {
					return result.Error
				}
				changed += result.RowsAffected
			}
		}
		if changed == 0 {
			break
		}
	}
	return nil
}

func inventoryBoundAuthors(tx *gorm.DB, team uuid.UUID, tables map[string]*privateMigrationTable) error {
	// The migration may have rewritten an attempt ID for a supporting copy.
	// Resolve the original through its immutable mapping and require the
	// authenticated writer, not merely a matching ID in another space.
	for _, item := range []struct{ name, payload, anchor string }{
		{"audit_log", "r.metadata", "r.entity_id"},
		{"recall_feedback_events", "r.snapshot_metadata", "r.recall_id::text"},
		{"semantic_assessments", "r.response_history", "r.attempt_id::text"},
		{"remember_attempt_diagnostics", "dense_mem_citation_payload(r.response_bytes)", "r.attempt_id::text"},
		{"remember_invocation_diagnostics", "dense_mem_citation_payload(r.response_bytes)", "r.canonical_attempt_id::text"},
		{"remember_failure_artifacts", "r.metadata", "r.attempt_id::text"},
	} {
		bind := `EXISTS(SELECT FROM private_memory_migration_records m
 JOIN deletion_writers actor ON actor.owner=a.author AND m.original_membership_ids=ARRAY[actor.member]
 WHERE m.team_id=r.team_id AND m.source_space_id=context_row.source_space_id
 AND m.source_table IN ('knowledge_ingests','remember_attempts')
 AND (` + item.anchor + ` IN (m.destination_key->>1,m.source_key->>1)) AND m.completed AND m.purged_at IS NULL)`
		if item.name == "recall_feedback_events" {
			bind = `r.snapshot_metadata->>'recall_id'=r.recall_id::text AND EXISTS(SELECT FROM deletion_writers actor WHERE actor.owner=a.author AND actor.member=ANY(a.owners))`
		}
		q := `INSERT INTO archive_authors
 SELECT DISTINCT a.unit,w.member,w.human FROM archive_rows a
 JOIN ` + pq.QuoteIdentifier(item.name) + ` r ON a.row_key=` + migrationKeySQL("r", tables[item.name].Key) + `
 JOIN private_memory_migration_records context_row ON context_row.record_id=a.record_id AND context_row.team_id=r.team_id
 CROSS JOIN LATERAL jsonb_path_query(` + item.payload + `,'strict $.citations[*]'::jsonpath,'{}',true) AS cited(citation)
 JOIN evidence_fragments f ON f.team_id=r.team_id AND f.fragment_id::text=citation->>'evidence_id' AND f.content=citation->>'content'
 JOIN private_memory_migration_records source ON source.team_id=f.team_id AND source.source_table='evidence_fragments'
 AND source.source_key=jsonb_build_array(f.team_id,f.fragment_id) AND source.destination_key=source.source_key
 AND source.destination_space_id=f.space_id AND source.completed AND source.purged_at IS NULL AND NOT source.supporting_copy
 AND source.source_space_id=context_row.source_space_id
 JOIN deletion_writers w ON w.owner=f.owner_profile_id AND w.member=ANY(a.owners) AND source.original_membership_ids=ARRAY[w.member]
 WHERE r.team_id=$1 AND a.relation_name=$2 AND NOT a.supporting AND ` + bind + ` ON CONFLICT DO NOTHING`
		if err := tx.Exec(q, team, item.name).Error; err != nil {
			return err
		}
	}
	for _, name := range []string{"session_extraction_checkpoints", "session_submission_diagnostics"} {
		// An event index is meaningful only within its original submission.
		// Limit offsets before converting them, including on malformed old rows.
		q := `INSERT INTO archive_authors SELECT DISTINCT a.unit,w.member,w.human
 FROM archive_rows a JOIN ` + pq.QuoteIdentifier(name) + ` r ON a.row_key=` + migrationKeySQL("r", tables[name].Key) + `
 JOIN private_memory_migration_records context_row ON context_row.record_id=a.record_id AND context_row.team_id=r.team_id
 CROSS JOIN LATERAL jsonb_path_query(r.body,'strict $.excerpts[*]'::jsonpath,'{}',true) AS spans(span)
 JOIN session_events e ON e.team_id=r.team_id AND e.submission_id=r.submission_id AND e.event_index::text=span->>'event_index'
 AND e.owner_profile_id=r.owner_profile_id
 JOIN private_memory_migration_records m ON m.team_id=e.team_id AND m.source_space_id=context_row.source_space_id
 AND m.source_table='session_events' AND m.destination_key=jsonb_build_array(e.team_id,e.space_id,e.identity_hash)
 AND m.completed AND NOT m.supporting_copy AND m.purged_at IS NULL
 JOIN deletion_writers w ON w.owner=e.owner_profile_id AND w.member=ANY(a.owners) AND m.original_membership_ids=ARRAY[w.member]
 WHERE r.team_id=$1 AND a.relation_name=$2 AND NOT a.supporting
 AND CASE WHEN span->>'start' ~ '^[0-9]{1,9}$' AND span->>'end' ~ '^[0-9]{1,9}$'
 THEN CASE WHEN (span->>'start')::int < (span->>'end')::int AND (span->>'end')::int<=length(e.body->>'text')
 THEN substring(e.body->>'text' FROM (span->>'start')::int+1 FOR (span->>'end')::int-(span->>'start')::int)=span->>'content'
 ELSE false END ELSE false END ON CONFLICT DO NOTHING`
		if err := tx.Exec(q, team, name).Error; err != nil {
			return err
		}
	}
	return nil
}

func deletionJoin(fk privateMigrationForeignKey) string {
	parts := make([]string, len(fk.Columns))
	for i, col := range fk.Columns {
		parts[i] = "c." + pq.QuoteIdentifier(col) + "=p." + pq.QuoteIdentifier(fk.ParentColumns[i])
	}
	return strings.Join(parts, " AND ")
}

func detachableColumn(child, parent string) string {
	switch child {
	case "semantic_assessments", "remember_failure_artifacts", "remember_attempt_diagnostics":
		if parent == "remember_attempts" {
			return "attempt_id"
		}
	case "evidence_conflict_positions":
		if parent == "evidence_fragments" {
			return "canonical_evidence_id"
		}
		if parent == "evidence_occurrences" {
			return "occurrence_id"
		}
	case "evidence_occurrences":
		if parent == "evidence_fragments" {
			return "canonical_fragment_id"
		}
	case "evidence_security_events":
		if parent == "evidence_fragments" {
			return "fragment_id"
		}
		if parent == "evidence_occurrences" {
			return "occurrence_id"
		}
	}
	return ""
}

// Detach a surviving row before the normal child-before-parent purge.
// Persist the original target first so the trigger can check the exact mutation.
func detachSurvivorsTx(tx *gorm.DB, team uuid.UUID, ordered []string, tables map[string]*privateMigrationTable) error {
	for _, name := range ordered {
		child := tables[name]
		for _, fk := range child.ForeignKeys {
			column := detachableColumn(name, fk.Parent)
			if column == "" {
				continue
			}
			parent := tables[fk.Parent]
			if parent == nil || len(child.Key) != 2 {
				return access.ErrTeamOwnership
			}
			id, link := pq.QuoteIdentifier(child.Key[1]), pq.QuoteIdentifier(column)
			table := pq.QuoteIdentifier(name)
			if err := tx.Exec(`INSERT INTO detached_memory_links(team_id,relation_name,row_id,link_name,target_id)
     SELECT c.team_id,?,c.`+id+`,?,c.`+link+` FROM `+table+` c
     JOIN `+pq.QuoteIdentifier(parent.Name)+` p ON `+deletionJoin(fk)+`
     JOIN private_memory_purge_rows removed ON removed.table_name=? AND removed.row_key=`+migrationKeySQL("p", parent.Key)+`
     WHERE c.team_id=? AND NOT EXISTS(SELECT FROM private_memory_purge_rows x WHERE x.table_name=? AND x.row_key=`+migrationKeySQL("c", child.Key)+`)
     ON CONFLICT DO NOTHING`, name, column, parent.Name, team, name).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE `+table+` c SET `+link+`=NULL FROM detached_memory_links r
    WHERE c.team_id=? AND r.team_id=c.team_id AND r.relation_name=? AND r.link_name=? AND c.`+id+`=r.row_id
    AND c.`+link+`=r.target_id`, team, name, column).Error; err != nil {
				return err
			}
		}
	}
	return nil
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
