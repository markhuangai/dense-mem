package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/lib/pq"
	"gorm.io/gorm"

	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// Five seeds, three terms per seed and eight peers per term bound the round to 120 candidates.
const (
	maxExpansionSeeds = 5
	termsPerSeed      = 3
	peersPerBridge    = 8
)

func (r *Store) ReadEvidenceBridges(ctx context.Context, input RecallEvidenceInput, contract *ActiveSearchContract, seeds []string) ([]recallcontract.EvidenceBridge, error) {
	if len(seeds) == 0 {
		return nil, nil
	}
	if len(seeds) > maxExpansionSeeds {
		return nil, fmt.Errorf("recall: expansion seed limit exceeded")
	}
	var paths []recallcontract.EvidenceBridge
	err := r.withRecallTx(ctx, input.TeamID, true, func(tx *gorm.DB) error {
		var err error
		input.KnownEvidenceIDs, err = storage.ResolveMemoryHandlesTx(ctx, tx, input.TeamID, "evidence_fragments", input.KnownEvidenceIDs, input.SpaceID)
		if err != nil {
			return err
		}
		authorized, err := hydrateRecallEvidence(ctx, tx, input, contract, seeds)
		if err != nil {
			return err
		}
		eligibleSeeds := make([]string, 0, len(seeds))
		for _, id := range seeds {
			if _, ok := authorized[id]; ok {
				eligibleSeeds = append(eligibleSeeds, id)
			}
		}
		if len(eligibleSeeds) == 0 {
			return nil
		}
		paths, err = readTermBridges(ctx, tx, input, contract, eligibleSeeds)
		return err
	})
	return paths, err
}

func readTermBridges(ctx context.Context, tx *gorm.DB, input RecallEvidenceInput, contract *ActiveSearchContract, seeds []string) ([]recallcontract.EvidenceBridge, error) {
	filter, filterArgs := recallEvidenceEligibility(input, "fragment", true)
	probes := 2 * termsPerSeed
	if input.LengthFirst {
		probes = termsPerSeed
	}
	args := []any{input.Query, pq.Array(recallcontract.VocabularyStopWords()), probes, pq.Array(seeds), input.TeamID, input.TeamID, contract.EmbeddingContractID, input.KnownAt, pq.Array(seeds)}
	args = append(args, filterArgs...)
	args = append(args, peersPerBridge+1, peersPerBridge, termsPerSeed)
	rows, err := tx.WithContext(ctx).Raw(`
		WITH terms AS MATERIALIZED (
			SELECT seed.fragment_id AS seed_id, terms.term
			FROM evidence_fragments AS seed
			CROSS JOIN LATERAL (
				SELECT word AS term FROM unnest(tsvector_to_array(to_tsvector('simple',seed.content))) AS word
				WHERE length(word) BETWEEN 3 AND 64
				  AND NOT (word = ANY(tsvector_to_array(to_tsvector('simple',?))))
				  AND NOT (word = ANY(?::text[]))
				ORDER BY length(word) DESC,word
				LIMIT ?
			) AS terms
			WHERE seed.fragment_id=ANY(?::uuid[]) AND seed.team_id=?::uuid
		), peers AS (
			SELECT terms.seed_id, terms.term, peer.id,
			       count(peer.id) OVER (PARTITION BY terms.seed_id, terms.term) AS fanout
			FROM terms
			LEFT JOIN LATERAL (
				SELECT fragment.fragment_id AS id FROM search_documents AS document
				JOIN evidence_fragments AS fragment ON fragment.team_id=document.team_id AND fragment.fragment_id=document.source_id
				WHERE document.team_id=?::uuid AND document.embedding_contract_id=?::uuid AND document.source_kind='evidence'
				  AND (document.search_state IN ('pending','current','failed') OR (?::timestamptz IS NOT NULL AND document.search_state='not_required'))
				  AND document.search_tsv @@ plainto_tsquery('simple',terms.term)
				  AND fragment.fragment_id<>ALL(?::uuid[])`+filter+`
				LIMIT ?
			) AS peer ON TRUE
		), selective AS (
      SELECT *, dense_rank() OVER (PARTITION BY seed_id ORDER BY NULLIF(fanout,0),term) AS choice
      FROM peers
    ), classified AS (
      SELECT *, CASE WHEN fanout=0 THEN 'no_eligible_peer' WHEN fanout>? THEN 'high_fanout'
        WHEN choice>? THEN 'term_limit' ELSE 'selected' END AS reason FROM selective
    )
    SELECT DISTINCT seed_id::text, CASE WHEN reason='selected' THEN id::text ELSE '' END AS peer_id,
      term,fanout,reason FROM classified
    ORDER BY 1,2,3`, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []recallcontract.EvidenceBridge
	for rows.Next() {
		var path recallcontract.EvidenceBridge
		var reason string
		if err := rows.Scan(&path.SeedID, &path.EvidenceID, &path.Term, &path.Fanout, &reason); err != nil {
			return nil, err
		}
		if input.Probes != nil {
			probe := recallcontract.BridgeProbe{SeedID: path.SeedID, Term: path.Term, Reason: reason, Fanout: path.Fanout}
			if !slices.Contains(*input.Probes, probe) {
				*input.Probes = append(*input.Probes, probe)
			}
		}
		if reason == "selected" {
			paths = append(paths, path)
		}
	}
	return paths, rows.Err()
}
