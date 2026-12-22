package postgres

import (
	"context"
	"fmt"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"strings"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// Both branches use the same eligibility relation and statement snapshot. Keep
// the relation inline so a bounded source lookup can push its keys down and
// ANN can still order by the indexed expression on each physical table.
func headingRelation(input RecallEvidenceInput, contract *ActiveSearchContract) (string, []any, error) {
	literal, err := recallEmbeddingContractLiteral(contract.EmbeddingContractID)
	if err != nil {
		return "", nil, err
	}
	dependency, args := recallEvidenceEligibility(input, "fragment", true)
	query := fmt.Sprintf(`SELECT v.* FROM recall_heading_vectors v
 JOIN remember_headings h USING(team_id,source_item_id,decision_id,owner_profile_id,space_id,space_generation)
 JOIN remember_submitted_items i USING(team_id,source_item_id,owner_profile_id,space_id,space_generation)
 JOIN remember_item_partitions target USING(team_id,source_item_id,owner_profile_id,space_id,space_generation,partition_index,occurrence_id)
 WHERE v.team_id=?::uuid AND h.status='ready' AND h.policy_version=? AND h.original_hash=i.content_hash
 AND v.embedding_contract_id=%s::uuid AND v.embedding_dimensions=%d AND v.embedding IS NOT NULL
 AND v.search_index_generation_id=?::uuid AND v.fragment_id=v.occurrence_id
 AND NOT EXISTS(SELECT FROM evidence_occurrences other WHERE other.team_id=v.team_id
   AND other.canonical_fragment_id=v.fragment_id AND other.occurrence_id<>v.occurrence_id)
 AND NOT EXISTS(
  SELECT FROM remember_item_partitions p
  WHERE p.team_id=i.team_id AND p.source_item_id=i.source_item_id
  AND NOT EXISTS(SELECT 1 FROM evidence_occurrences o
    WHERE o.team_id=p.team_id AND o.occurrence_id=p.occurrence_id
    AND o.space_id=i.space_id AND o.space_generation=i.space_generation AND o.owner_profile_id=i.owner_profile_id
    AND (p.partition_index<>v.partition_index OR (o.canonical_fragment_id=v.fragment_id AND v.input_hash=dense_mem_heading_input_hash(h.heading,o.content)))
    AND EXISTS(SELECT 1 %s
      AND fragment.team_id=o.team_id AND fragment.fragment_id=o.canonical_fragment_id
      AND fragment.space_id=i.space_id AND fragment.space_generation=i.space_generation %s)))
 `, literal, contract.EmbeddingDimensions, storage.CanonicalSearchEvidenceQuery, dependency)
	return query, append([]any{input.TeamID, knowledge.HeadingPolicy, contract.SearchIndexGenerationID}, args...), nil
}

const headingMatch = `hv.team_id=search_documents.team_id AND hv.fragment_id=search_documents.source_id
 AND hv.space_id=search_documents.space_id AND hv.space_generation=search_documents.space_generation
 AND hv.document_hash=search_documents.document_hash AND hv.document_version=search_documents.document_version`

func headingANNQuery(contractLiteral string, dimensions int, filter, distance, relation string) string {
	// The generation check is volatile, so even a NOT MATERIALIZED CTE
	// would evaluate all headings before ANN. Probe eligibility by key
	// inside each branch, keeping the indexed embedding on the outer scan.
	branch := func(heading bool) string {
		column := "search_documents.embedding"
		documents := fmt.Sprintf(` FROM search_documents %s
            WHERE search_documents.team_id=?::uuid AND search_documents.source_kind='evidence'
            AND search_documents.embedding_contract_id=%s::uuid AND search_documents.embedding_dimensions=%d
            AND search_documents.search_state='current' AND search_documents.embedding IS NOT NULL %s `,
			recallEvidenceSourceJoin(true), contractLiteral, dimensions, filter)
		base := `SELECT search_documents.team_id,search_documents.search_document_id,search_documents.embedding AS candidate_vector,''::text AS heading_version` + documents +
			` AND NOT EXISTS (SELECT FROM (` + relation + `) hv WHERE ` + headingMatch + ` OFFSET 0)`
		if heading {
			column = "hv.embedding"
			base = `SELECT hv.team_id,search_documents.search_document_id,hv.embedding AS candidate_vector,` + headingVersion + ` AS heading_version
              FROM recall_heading_vectors hv
              CROSS JOIN LATERAL (SELECT search_documents.search_document_id` + documents +
				` AND ` + headingMatch + ` AND EXISTS (` + relation + `
                AND v.team_id=hv.team_id AND v.occurrence_id=hv.occurrence_id OFFSET 0)
                OFFSET 0) search_documents` +
				fmt.Sprintf(` WHERE hv.embedding_contract_id=%s::uuid AND hv.embedding_dimensions=%d AND hv.embedding IS NOT NULL`, contractLiteral, dimensions)
		}
		// LIMIT 0 prevents execution of the exact arm when this physical
		// shortlist filled. Adding zero keeps the fallback off the ANN index.
		return `(WITH shortlist AS MATERIALIZED (` + base + `
            ORDER BY ` + strings.ReplaceAll(distance, "embedding", column) + ` ASC, search_documents.search_document_id ASC LIMIT ?),
          complete AS MATERIALIZED (SELECT count(*) >= ? AS full_list FROM shortlist)
          SELECT * FROM shortlist WHERE (SELECT full_list FROM complete)
          UNION ALL (` + base + `
            ORDER BY (` + column + ` <=> ?::vector) + 0, search_documents.search_document_id
            LIMIT (SELECT CASE WHEN full_list THEN 0 ELSE ?::bigint END FROM complete)))`
	}
	return branch(false) + " UNION ALL " + branch(true)
}

const headingVersion = `hv.decision_id::text || '/' || hv.fragment_id::text || '/' || hv.document_version::text || '/' || hv.input_hash`

func (r *Store) HeadingsCurrent(ctx context.Context, input RecallEvidenceInput, contract ActiveSearchContract, versions []string) (bool, error) {
	var count int
	err := r.withRecallTx(ctx, input.TeamID, true, func(tx *gorm.DB) error {
		var err error
		input.KnownEvidenceIDs, err = storage.ResolveMemoryHandlesTx(ctx, tx, input.TeamID, "evidence_fragments", input.KnownEvidenceIDs, input.SpaceID)
		if err != nil {
			return err
		}
		if err = r.resolveTopicFilter(ctx, tx, &input); err != nil {
			return err
		}
		relation, args, err := headingRelation(input, &contract)
		if err != nil {
			return err
		}
		// The version includes the fragment UUID as its second field. Use
		// that key to restrict rechecks, then compare the complete version.
		ids := make([]string, 0, len(versions))
		for _, version := range versions {
			fields := strings.SplitN(version, "/", 4)
			if len(fields) != 4 {
				return fmt.Errorf("invalid heading version")
			}
			ids = append(ids, fields[1])
		}
		clause, args := recallSourceFilter("v.fragment_id", ids, args)
		return tx.Raw("SELECT count(*) FROM ("+relation+clause+`) hv
 JOIN search_documents ON `+headingMatch+`
 JOIN search_index_generations g ON g.search_index_generation_id=hv.search_index_generation_id AND g.activation_state='active'
 WHERE search_documents.source_kind='evidence' AND search_documents.search_state='current'
 AND search_documents.embedding_contract_id=hv.embedding_contract_id AND search_documents.embedding IS NOT NULL
 AND (`+headingVersion+`)=ANY(?::text[])`, append(args, pq.Array(versions))...).Row().Scan(&count)
	})
	return count == len(versions), err
}
