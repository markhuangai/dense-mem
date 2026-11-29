package postgres

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

type assignmentSearchContract struct {
	ID, GenerationID, Strategy           string
	Dimensions, CandidateLimit, EFSearch int
}

type assignmentCandidateStats struct {
	VectorCount, FullTextCount, UnembeddedTopicCount int
	EmbeddingContractID                              string
	VectorUnavailable                                bool
}

func (s *Store) assignmentCandidates(tx *gorm.DB, fence scope, input assignment.Slice, forced []string) ([]topic.RecordView, assignmentCandidateStats, error) {
	return s.assignmentCandidatesWithVector(tx, fence, input, forced, "", "")
}

func (s *Store) assignmentCandidatesWithVector(tx *gorm.DB, fence scope, input assignment.Slice, forced []string, vectorContract, suppliedVector string) ([]topic.RecordView, assignmentCandidateStats, error) {
	var stats assignmentCandidateStats
	var active assignmentSearchContract
	err := tx.Raw(`SELECT contract.embedding_contract_id::text,generation.search_index_generation_id::text,
		contract.dimensions,generation.ann_strategy,generation.candidate_limit,generation.query_ef_search
		FROM search_index_generations AS generation JOIN embedding_contracts AS contract
		ON contract.embedding_contract_id=generation.embedding_contract_id AND contract.dimensions=generation.embedding_dimensions
		WHERE generation.activation_state='active' AND contract.lifecycle_state='active' AND contract.distance_metric='cosine'
		ORDER BY contract.version DESC,generation.generation DESC,generation.created_at DESC LIMIT 1`).Row().Scan(
		&active.ID, &active.GenerationID, &active.Dimensions, &active.Strategy, &active.CandidateLimit, &active.EFSearch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, stats, err
	}
	stats.EmbeddingContractID = active.ID
	vector := ""
	if vectorContract != "" {
		if vectorContract == active.ID {
			vector = suppliedVector
		}
	} else {
		vector, err = assignmentEvidenceVector(tx, fence, input, active)
		if err != nil {
			return nil, stats, err
		}
	}
	stats.VectorUnavailable = vector == ""
	_, words := topic.VocabularyQuery([]topic.SourceSnapshot{{State: map[string]string{"content": input.Text}}})
	query := topic.LooseVocabularyQuery(words)
	viewsByID := make(map[string]topic.RecordView)
	lexical, missing, err := s.assignmentLexicalCandidates(tx, fence, active.ID, query, viewsByID)
	if err != nil {
		return nil, stats, err
	}
	stats.UnembeddedTopicCount = missing
	stats.FullTextCount = len(lexical)
	var semantic []string
	if vector != "" {
		semantic, err = s.assignmentVectorCandidatesWithViews(tx, fence, active, vector, viewsByID)
		if err != nil {
			return nil, stats, err
		}
	}
	stats.VectorCount = len(semantic)
	type ranked struct {
		id     string
		forced bool
		score  float64
	}
	candidates := map[string]*ranked{}
	get := func(id string) *ranked {
		candidate := candidates[id]
		if candidate == nil {
			candidate = &ranked{id: id}
			candidates[id] = candidate
		}
		return candidate
	}
	for _, id := range forced {
		get(id).forced = true
	}
	for index, id := range lexical {
		get(id).score += 1 / float64(61+index)
	}
	for index, id := range semantic {
		get(id).score += 1 / float64(61+index)
	}
	ordered := make([]ranked, 0, len(candidates))
	ids := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		ordered = append(ordered, *candidate)
		ids = append(ids, candidate.id)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].forced != ordered[j].forced {
			return ordered[i].forced
		}
		if ordered[i].score != ordered[j].score {
			return ordered[i].score > ordered[j].score
		}
		return ordered[i].id < ordered[j].id
	})
	if len(ordered) == 0 {
		return nil, stats, nil
	}
	if err := s.hydrateAssignmentViews(tx, fence, ids, viewsByID); err != nil {
		return nil, stats, err
	}
	result := make([]topic.RecordView, 0, assignment.MaxTopics)
	for _, candidate := range ordered {
		if view := viewsByID[candidate.id]; view.Current {
			result = append(result, view)
			if len(result) == assignment.MaxTopics {
				break
			}
		}
	}
	return result, stats, nil
}

func (s *Store) assignmentLexicalCandidates(tx *gorm.DB, fence scope, contractID, query string, viewsByID map[string]topic.RecordView) ([]string, int, error) {
	if query == "" {
		return nil, 0, nil
	}
	type candidate struct {
		id      string
		missing bool
	}
	var result []string
	unembedded := 0
	// Check freshness before consuming shortlist slots so stale history cannot hide current Topics.
	for offset := 0; len(result) < assignment.MaxTopics; {
		limit := min(assignment.MaxTopics, topic.MaxDependencyRecords-offset+1)
		rows, err := tx.Raw(`WITH q AS MATERIALIZED (SELECT websearch_to_tsquery('simple',?) AS term),
			ranked AS MATERIALIZED (
				SELECT current.team_id,current.shared_space_id,current.space_generation,current.topic_id,current.definition_version,
					ts_rank_cd(current.search_tsv,q.term) AS rank
				FROM topics AS current CROSS JOIN q
				WHERE current.team_id=?::uuid AND current.shared_space_id=?::uuid AND current.space_generation=?
				AND NOT current.retired AND current.search_tsv @@ q.term
				ORDER BY rank DESC,current.topic_id LIMIT ? OFFSET ?
			)
			SELECT ranked.topic_id::text,NOT EXISTS (
			SELECT 1 FROM topic_embeddings AS embedding WHERE
			(embedding.team_id,embedding.shared_space_id,embedding.space_generation,embedding.topic_id)=
			(ranked.team_id,ranked.shared_space_id,ranked.space_generation,ranked.topic_id)
			AND embedding.embedding_contract_id=NULLIF(?,'')::uuid AND embedding.topic_version=ranked.definition_version)
			FROM ranked ORDER BY ranked.rank DESC,ranked.topic_id`,
			query, fence.TeamID, fence.SpaceID, fence.Generation, limit, offset, contractID).Rows()
		if err != nil {
			return nil, 0, err
		}
		var page []candidate
		var ids []string
		for rows.Next() {
			var item candidate
			if err := rows.Scan(&item.id, &item.missing); err != nil {
				rows.Close()
				return nil, 0, err
			}
			page = append(page, item)
			ids = append(ids, item.id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, 0, err
		}
		if len(page) == 0 {
			break
		}
		if offset+len(page) > topic.MaxDependencyRecords {
			return nil, 0, topic.ErrContextBound
		}
		if err := s.hydrateAssignmentViews(tx, fence, ids, viewsByID); err != nil {
			return nil, 0, err
		}
		for _, item := range page {
			if viewsByID[item.id].Current {
				result = append(result, item.id)
				if item.missing {
					unembedded++
				}
				if len(result) == assignment.MaxTopics {
					break
				}
			}
		}
		offset += len(page)
		if len(page) < limit {
			break
		}
	}
	return result, unembedded, nil
}

func assignmentEvidenceVector(tx *gorm.DB, fence scope, input assignment.Slice, active assignmentSearchContract) (string, error) {
	if active.ID == "" {
		return "", nil
	}
	if len(input.Embedding) > 0 && input.EmbeddingContractID == active.ID && input.SearchIndexGenerationID == active.GenerationID {
		if len(input.Embedding) != active.Dimensions {
			return "", fmt.Errorf("topic assignment embedding has %d dimensions, expected %d", len(input.Embedding), active.Dimensions)
		}
		var vector string
		err := tx.Raw(`SELECT (?::real[])::vector::text`, pq.Array(input.Embedding)).Row().Scan(&vector)
		return vector, err
	}
	id := input.CanonicalEvidenceID
	if id == "" {
		id = input.EvidenceID
	}
	if id == "" {
		return "", nil
	}
	snapshot, err := readSource(tx, fence, topic.SourceHandle{Kind: topic.EvidenceSource, ID: id, Version: 1})
	if err != nil {
		return "", err
	}
	if topic.SourceDisplayText(snapshot) != input.Text {
		return "", assignment.ErrStale
	}
	var vector string
	err = tx.Raw(`SELECT document.embedding::text FROM search_documents AS document
		WHERE document.team_id=?::uuid AND document.space_id=?::uuid AND document.space_generation=?
		AND document.source_kind='evidence' AND document.source_id=?::uuid AND document.source_version=1
		AND document.embedding_contract_id=?::uuid AND document.embedding_dimensions=?
		AND document.search_state='current' AND document.embedding IS NOT NULL AND document.document_text=? LIMIT 1`,
		fence.TeamID, fence.SpaceID, fence.Generation, id, active.ID, active.Dimensions, strings.TrimSpace(input.Text)).Row().Scan(&vector)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return vector, err
}

func (s *Store) assignmentVectorCandidates(tx *gorm.DB, fence scope, active assignmentSearchContract, vector string) ([]string, error) {
	return s.assignmentVectorCandidatesWithViews(tx, fence, active, vector, make(map[string]topic.RecordView))
}

func (s *Store) assignmentVectorCandidatesWithViews(tx *gorm.DB, fence scope, active assignmentSearchContract, vector string, viewsByID map[string]topic.RecordView) ([]string, error) {
	contractID, err := uuid.Parse(active.ID)
	if err != nil {
		return nil, fmt.Errorf("topic assignment embedding contract ID is invalid: %w", err)
	}
	if active.Dimensions < 1 || active.Dimensions > domain.MaxEmbeddingDimensions {
		return nil, errors.New("topic assignment search dimensions are invalid")
	}
	var distance string
	switch active.Strategy {
	case string(domain.VectorIndexVectorHNSW):
		if active.Dimensions > 2000 {
			return nil, errors.New("topic vector index dimensions are invalid")
		}
		distance = fmt.Sprintf("e.embedding::vector(%d) <=> ?::vector(%d)", active.Dimensions, active.Dimensions)
	case string(domain.VectorIndexHalfvecHNSW):
		if active.Dimensions > 4000 {
			return nil, errors.New("topic halfvec index dimensions are invalid")
		}
		distance = fmt.Sprintf("e.embedding::halfvec(%d) <=> ?::halfvec(%d)", active.Dimensions, active.Dimensions)
	case string(domain.VectorIndexBinaryHNSW):
		distance = fmt.Sprintf("binary_quantize(e.embedding)::bit(%d) <~> binary_quantize(?::vector)::bit(%d)", active.Dimensions, active.Dimensions)
	case string(domain.VectorIndexExact):
		distance = "e.embedding <=> ?::vector,e.topic_id"
	default:
		return nil, fmt.Errorf("unsupported topic vector strategy %q", active.Strategy)
	}
	limit := min(max(active.CandidateLimit, assignment.MaxTopics), 200)
	if active.Strategy != string(domain.VectorIndexExact) {
		if err := tx.Exec(`SET LOCAL hnsw.iterative_scan='relaxed_order'`).Error; err != nil {
			return nil, err
		}
		if err := tx.Exec(`SELECT set_config('hnsw.ef_search',?,true)`, strconv.Itoa(max(active.EFSearch, limit))).Error; err != nil {
			return nil, err
		}
	}
	query := fmt.Sprintf(`WITH nearest AS MATERIALIZED (
		SELECT e.topic_id,e.embedding FROM topic_embeddings AS e JOIN topics AS current
		USING(team_id,shared_space_id,space_generation,topic_id)
		WHERE e.team_id=?::uuid AND e.shared_space_id=?::uuid AND e.space_generation=?
		AND e.embedding_contract_id=%s::uuid AND e.embedding_dimensions=%d AND e.embedding IS NOT NULL
		AND e.topic_version=current.definition_version AND NOT current.retired
		ORDER BY %s LIMIT %d
	) SELECT topic_id::text FROM nearest ORDER BY embedding <=> ?::vector,topic_id LIMIT %d`,
		pq.QuoteLiteral(contractID.String()), active.Dimensions, distance, limit, limit)
	rows, err := tx.Raw(query, fence.TeamID, fence.SpaceID, fence.Generation, vector, vector).Rows()
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
		return nil, err
	}
	result := make([]string, 0, assignment.MaxTopics)
	for offset := 0; offset < len(ids); offset += assignment.MaxTopics {
		page := ids[offset:min(offset+assignment.MaxTopics, len(ids))]
		if err := s.hydrateAssignmentViews(tx, fence, page, viewsByID); err != nil {
			return nil, err
		}
		for _, id := range page {
			if viewsByID[id].Current {
				result = append(result, id)
				if len(result) == assignment.MaxTopics {
					return result, nil
				}
			}
		}
	}
	return result, nil
}

func (s *Store) hydrateAssignmentViews(tx *gorm.DB, fence scope, ids []string, viewsByID map[string]topic.RecordView) error {
	var missing []string
	for _, id := range ids {
		if _, evaluated := viewsByID[id]; !evaluated {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	heads, err := loadHeads(tx, fence, missing, nil)
	if err != nil {
		return err
	}
	records := make([]topic.Record, 0, len(heads))
	for _, id := range missing {
		if record, exists := heads[id]; exists && !record.Retired {
			records = append(records, record)
		}
		viewsByID[id] = topic.RecordView{}
	}
	views, err := s.organizationViewsWithHeads(tx, fence, records, heads)
	if err != nil {
		return err
	}
	for _, view := range views {
		if view.Current {
			viewsByID[view.ID] = view
		}
	}
	return nil
}
