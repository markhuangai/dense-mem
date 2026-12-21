package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// An occurrence is a source location. A canonical body can have multiple
// locations, in which case deriving its subject from any one is ambiguous.
func loadHeadingParts(ctx context.Context, tx *gorm.DB, item *knowledge.HeadingItem) error {
	c := item.Contract
	rows, err := tx.WithContext(ctx).Raw(`
 SELECT p.partition_index,p.span_start,p.span_end,o.content,o.occurrence_id::text,
        o.canonical_fragment_id::text, COALESCE(d.document_hash,''),COALESCE(d.document_version,0),
        o.canonical_fragment_id<>o.occurrence_id OR EXISTS(
          SELECT FROM evidence_occurrences x WHERE x.team_id=o.team_id
          AND x.canonical_fragment_id=o.canonical_fragment_id AND x.occurrence_id<>o.occurrence_id),
        COALESCE(v.input_hash,''),
        d.search_state='current' AND d.embedding IS NOT NULL AND EXISTS (SELECT 1 `+storage.CanonicalSearchEvidenceQuery+`
          AND fragment.team_id=o.team_id AND fragment.fragment_id=o.canonical_fragment_id
          AND fragment.space_id=o.space_id AND fragment.space_generation=o.space_generation)
 FROM remember_item_partitions p
 JOIN evidence_occurrences o ON o.team_id=p.team_id AND o.occurrence_id=p.occurrence_id
      AND o.owner_profile_id=p.owner_profile_id AND o.space_id=p.space_id AND o.space_generation=p.space_generation
 LEFT JOIN search_documents d ON d.team_id=o.team_id AND d.source_kind='evidence' AND d.source_id=o.canonical_fragment_id
      AND d.embedding_contract_id=?::uuid AND d.embedding_dimensions=?
 LEFT JOIN recall_heading_vectors v ON v.team_id=p.team_id AND v.source_item_id=p.source_item_id
      AND v.partition_index=p.partition_index AND v.occurrence_id=p.occurrence_id AND v.fragment_id=o.canonical_fragment_id
      AND v.document_version=d.document_version AND v.document_hash=d.document_hash
      AND v.embedding_contract_id=d.embedding_contract_id AND v.search_index_generation_id=?::uuid
 WHERE p.team_id=?::uuid AND p.source_item_id=?::uuid AND p.owner_profile_id=?::uuid
   AND p.space_id=?::uuid AND p.space_generation=? ORDER BY p.partition_index`,
		c.EmbeddingContractID, c.EmbeddingDimensions, c.SearchIndexGenerationID, item.TeamID, item.ID, item.OwnerID, item.SpaceID, item.Generation).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p knowledge.HeadingPart
		var valid *bool
		if err := rows.Scan(&p.Index, &p.Start, &p.End, &p.Body, &p.OccurrenceID, &p.FragmentID, &p.DocumentHash, &p.Version, &p.Reused, &p.CurrentInputHash, &valid); err != nil {
			return err
		}
		if valid == nil || !*valid {
			return errHeadingIneligible
		}
		item.Parts = append(item.Parts, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return item.Validate()
}

var errHeadingIneligible = fmt.Errorf("heading source is not current")

func saveHeading(ctx context.Context, tx *gorm.DB, item knowledge.HeadingItem, vectors map[string]string, repair bool) error {
	decision := item.Decision
	if decision.Kind == "" {
		return fmt.Errorf("missing heading decision")
	}
	status, reason := "ready", ""
	if decision.Kind == knowledge.HeadingSkip {
		status, reason = "skipped", "no_single_subject_or_ineligible"
	}
	count := 0
	for _, part := range item.Parts {
		if _, ok := decision.Render(part.Index, part.Body); ok && !part.Reused {
			count++
		}
	}
	if !repair {
		if err := tx.WithContext(ctx).Exec(`INSERT INTO remember_headings
  (team_id,source_item_id,owner_profile_id,space_id,space_generation,decision_id,original_hash,policy_version,model,kind,heading,status,vector_count,reason,local_heading_intake)
  VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,true)`, item.TeamID, item.ID, item.OwnerID, item.SpaceID, item.Generation, item.DecisionID, item.Hash, knowledge.HeadingPolicy, decision.Model, decision.Kind, decision.Text, status, count, reason).Error; err != nil {
			return err
		}
	} else {
		updated := tx.WithContext(ctx).Exec(`UPDATE remember_headings SET status=?,vector_count=?,reason=?,retry_at=NULL,attempts=0,checked_at=clock_timestamp()
    WHERE team_id=? AND source_item_id=? AND decision_id=? AND original_hash=?`, status, count, reason, item.TeamID, item.ID, item.DecisionID, item.Hash)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return errHeadingIneligible
		}
	}
	c := item.Contract
	for _, part := range item.Parts {
		text, ok := decision.Render(part.Index, part.Body)
		if !ok || part.Reused {
			if repair && part.Index > 0 {
				if err := removeHeadingVector(tx, item, part.Index); err != nil {
					return err
				}
			}
			continue
		}
		hash := knowledge.HeadingInputHash(text)
		if repair && hash == part.CurrentInputHash {
			continue
		}
		vector, ok := vectors[hash]
		if !ok {
			return fmt.Errorf("%w: missing required heading embedding", ErrInlineEmbeddingPlanMismatch)
		}
		if repair {
			if err := removeHeadingVector(tx, item, part.Index); err != nil {
				return err
			}
		}
		if err := tx.WithContext(ctx).Exec(`INSERT INTO recall_heading_vectors
    (team_id,source_item_id,owner_profile_id,space_id,space_generation,decision_id,partition_index,occurrence_id,fragment_id,
     document_version,document_hash,input_hash,embedding_contract_id,embedding_dimensions,search_index_generation_id,embedding)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?::vector)`,
			item.TeamID, item.ID, item.OwnerID, item.SpaceID, item.Generation, item.DecisionID, part.Index, part.OccurrenceID, part.FragmentID,
			part.Version, part.DocumentHash, hash, c.EmbeddingContractID, c.EmbeddingDimensions, c.SearchIndexGenerationID, vector).Error; err != nil {
			return err
		}
	}
	return nil
}

func removeHeadingVector(tx *gorm.DB, item knowledge.HeadingItem, index int) error {
	return tx.Exec("DELETE FROM recall_heading_vectors WHERE team_id=? AND source_item_id=? AND partition_index=?", item.TeamID, item.ID, index).Error
}

// A heading depends on the entire original, including the first passage.
// The deterministic scan records an event even for an accepted submission.
func blockedHeadingItems(input SynchronousRememberCommitInput) map[int]bool {
	blocked := map[int]bool{}
	for _, e := range input.Evidence {
		if e.Partition != nil && e.InitialEvent != nil && e.InitialEvent.Decision != "pass" {
			blocked[e.Partition.SubmittedIndex] = true
		}
	}
	return blocked
}
func commitRememberHeadings(ctx context.Context, tx *gorm.DB, input SynchronousRememberCommitInput, c *ActiveSearchContract, vectors map[string]string) error {
	blocked := blockedHeadingItems(input)
	multiple := map[int]bool{}
	for _, e := range input.Evidence {
		if part := e.Partition; part != nil && part.Index > 0 {
			multiple[part.SubmittedIndex] = true
		}
	}
	for _, s := range input.SubmittedItems {
		if !multiple[s.Index] || s.Heading.Kind == "" || blocked[s.Index] {
			continue
		} // Historical/internal calls with no partition model decision.
		item := knowledge.HeadingItem{TeamID: input.TeamID, ID: s.ID, OwnerID: input.OwnerProfileID, SpaceID: input.SpaceID, Generation: input.SpaceGeneration, Original: s.Content, Hash: s.ContentHash, DecisionID: uuid.NewString(), Decision: s.Heading, Contract: *c}
		if s.Heading.Kind != knowledge.HeadingSkip {
			if err := loadHeadingParts(ctx, tx, &item); err != nil {
				if err == errHeadingIneligible {
					return fmt.Errorf("%w: heading dependency no longer current", ErrInlineEmbeddingPlanMismatch)
				}
				return err
			}
		}
		if err := saveHeading(ctx, tx, item, vectors, false); err != nil {
			return err
		}
	}
	return nil
}
