package recall

// SelectionRef describes the final selection in protected ranking diagnostics.
type SelectionRef struct {
	Type           string `json:"type"`
	EquivalentTo   string `json:"equivalent_to,omitempty"`
	ID             string `json:"id"`
	Rank           int    `json:"rank"`
	Tier           string `json:"tier,omitempty"`
	StatusAtRecall string `json:"status_at_recall,omitempty"`
}

// SelectionRefs retains first-seen order and the best positive rank per reference.
func SelectionRefs(res *RecallResult) []SelectionRef {
	if res == nil {
		return []SelectionRef{}
	}
	refs := make([]SelectionRef, 0, len(res.Results)+len(res.RelatedTopics))
	seen := map[string]int{}
	appendRef := func(ref SelectionRef) {
		key := ref.Type + "\x00" + ref.ID
		if ref.ID == "" || ref.Type == "" {
			return
		}
		if index, ok := seen[key]; ok {
			if ref.EquivalentTo == "" {
				refs[index].EquivalentTo = ""
			}
			if ref.Rank > 0 && (refs[index].Rank <= 0 || ref.Rank < refs[index].Rank) {
				refs[index].Rank = ref.Rank
			}
			return
		}
		seen[key] = len(refs)
		refs = append(refs, ref)
	}
	for resultIndex, item := range res.Results {
		rank := item.Rank
		if rank <= 0 {
			rank = resultIndex + 1
		}
		for _, evidenceID := range append([]string{item.EvidenceID}, item.EquivalentEvidenceIDs...) {
			equivalentTo := ""
			if evidenceID != item.EvidenceID {
				equivalentTo = item.EvidenceID
			}
			appendRef(SelectionRef{
				Type: "evidence", ID: evidenceID, Rank: rank, EquivalentTo: equivalentTo,
				Tier: "evidence", StatusAtRecall: res.SearchState,
			})
		}
	}
	for _, topic := range res.RelatedTopics {
		appendRef(SelectionRef{Type: "topic", ID: topic.TopicID, Rank: topic.Rank, Tier: "topic", StatusAtRecall: "current"})
	}
	return refs
}
