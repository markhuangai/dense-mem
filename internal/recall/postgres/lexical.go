package postgres

import (
	"context"
	"strings"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"gorm.io/gorm"
)

func (r *Store) ReadLexicalCandidates(ctx context.Context, input RecallEvidenceInput, contract *ActiveSearchContract, limit int) (channel *recallcontract.LexicalCandidates, err error) {
	ctx, stage := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageFullText)
	err = r.withTeamTx(ctx, input.TeamID, func(tx *gorm.DB) error {
		var readErr error
		channel, readErr = lexicalCandidates(ctx, tx, input, contract, limit)
		return readErr
	})
	n := 0
	if channel != nil {
		n = len(channel.Hits)
	}
	stage.Finish(err, n)
	return channel, err
}

func lexicalCandidates(ctx context.Context, tx *gorm.DB, input RecallEvidenceInput, contract *ActiveSearchContract, limit int) (*recallcontract.LexicalCandidates, error) {
	hits, err := searchRecallFullText(ctx, tx, input, contract, limit)
	if err != nil {
		return nil, err
	}
	channel := &recallcontract.LexicalCandidates{Hits: hits, Strict: len(hits), ReadLimit: limit}
	plan := input.TextPlan
	if len(hits) >= limit || len(plan.Pairs) == 0 {
		return channel, nil
	}
	var phrases, pairs []string
	var params []any
	for _, p := range plan.Phrases {
		phrases = append(phrases, "websearch_to_tsquery('simple', ?)")
		params = append(params, "\""+p+"\"")
	}
	for _, p := range plan.Pairs {
		pairs = append(pairs, "plainto_tsquery('simple', ?)")
		params = append(params, p)
	}
	phrase := "NULL::tsquery"
	if len(phrases) > 0 {
		phrase = strings.Join(phrases, " || ")
	}
	match := "q.pairs"
	if len(phrases) > 0 {
		match = "(q.phrases || q.pairs)"
	}
	if len(plan.Required) > 0 {
		match += " && plainto_tsquery('simple', ?)"
		params = append(params, strings.Join(plan.Required, " "))
	}
	params = append(params, pq.Array(plan.Terms), input.TeamID, contract.EmbeddingContractID, recallEventAt(input.ValidAt, input.KnownAt))
	filter, args := recallEvidenceEligibility(input, "source_fragment", true)
	params = append(params, args...)
	params = append(params, limit)
	rows, err := tx.WithContext(ctx).Raw(`WITH q AS (SELECT `+phrase+` AS phrases, `+strings.Join(pairs, " || ")+` AS pairs),
 probe AS (SELECT q.phrases,`+match+` AS query, ?::text[] AS terms FROM q)
 SELECT search_documents.team_id::text, search_documents.search_document_id::text, search_documents.source_kind, search_documents.source_id::text,
 search_documents.source_version,search_documents.document_version,search_documents.embedding_contract_id::text,search_documents.search_state,0::double precision,
 ts_rank_cd(search_documents.search_tsv,probe.query)::double precision AS text_rank
 FROM search_documents `+recallEvidenceSourceJoin(false)+` CROSS JOIN probe
 WHERE search_documents.team_id=?::uuid AND search_documents.source_kind='evidence'
 AND search_documents.embedding_contract_id=?::uuid
 AND (search_documents.search_state IN ('pending','current','failed') OR (?::timestamptz IS NOT NULL AND search_documents.search_state='not_required'))
 AND search_documents.search_tsv @@ probe.query `+filter+`
 ORDER BY (search_documents.search_tsv @@ probe.phrases) DESC NULLS LAST,
 (SELECT count(*) FROM unnest(probe.terms) AS term WHERE search_documents.search_tsv @@ plainto_tsquery('simple',term)) DESC,
 text_rank DESC,search_documents.source_id LIMIT ?`, params...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	relaxed, err := scanSearchHits(rows)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, h := range hits {
		seen[h.SourceID] = true
	}
	for _, h := range relaxed {
		if !seen[h.SourceID] {
			channel.Hits = append(channel.Hits, h)
			seen[h.SourceID] = true
		}
		if len(channel.Hits) == limit {
			break
		}
	}
	return channel, nil
}

func validateLexical(ctx context.Context, tx *gorm.DB, input RecallEvidenceInput, contract *ActiveSearchContract) (*recallcontract.LexicalCandidates, error) {
	prepared := input.PreparedText
	channel := &recallcontract.LexicalCandidates{ReadLimit: prepared.ReadLimit}
	if len(prepared.Hits) == 0 {
		return channel, nil
	}
	ids := make([]string, len(prepared.Hits))
	for i, h := range prepared.Hits {
		ids[i] = h.SearchDocumentID
	}
	filter, args := recallEvidenceEligibility(input, "source_fragment", true)
	params := []any{input.TeamID, contract.EmbeddingContractID, pq.Array(ids)}
	rows, err := tx.WithContext(ctx).Raw(`SELECT search_documents.search_document_id::text,search_documents.source_id::text,
 search_documents.source_version,search_documents.document_version,search_documents.search_state
 FROM search_documents `+recallEvidenceSourceJoin(true)+`
 WHERE search_documents.team_id=?::uuid AND search_documents.source_kind='evidence' AND search_documents.embedding_contract_id=?::uuid
 AND search_documents.search_state IN ('current','pending','failed') AND search_documents.search_document_id=ANY(?::uuid[])`+filter, append(params, args...)...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	current := make(map[string]SearchHit, len(ids))
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.SearchDocumentID, &h.SourceID, &h.SourceVersion, &h.DocumentVersion, &h.SearchState); err != nil {
			return nil, err
		}
		current[h.SearchDocumentID] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, h := range prepared.Hits {
		v, ok := current[h.SearchDocumentID]
		if !ok || h.SourceID != v.SourceID || h.DocumentVersion != v.DocumentVersion || h.SourceVersion != v.SourceVersion {
			// A partial ranking can omit newly eligible hits, so refresh the entire bounded channel.
			return nil, nil
		}
		h.SearchState = v.SearchState
		channel.Hits = append(channel.Hits, h)
	}
	channel.Strict = prepared.Strict
	return channel, nil
}
