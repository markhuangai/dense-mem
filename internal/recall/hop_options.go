package recall

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

const (
	maxHopRounds = 2
	maxHopItems  = 10
	maxHopClues  = 10
	maxHopSpan   = 64
	maxHopQuery  = 512
)

type hopItem struct {
	EvidenceID string `json:"evidence_id"`
	SpaceID    string `json:"space_id"`
	Text       string `json:"text"`
}

type hopOption struct {
	ID         string `json:"id"`
	EvidenceID string `json:"evidence_id,omitempty"`
	SpaceID    string `json:"space_id,omitempty"`
	Text       string `json:"text,omitempty"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
}

type hopPacket struct {
	Round    int         `json:"round"`
	Question string      `json:"question"`
	Items    []hopItem   `json:"items"`
	Options  []hopOption `json:"options"`
}

func normalizedHopQuery(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

type hopSpan struct {
	begin, end, novel int
	text              string
}

func hopClues(text string, original map[string]bool) []hopSpan {
	stops := topic.VocabularyStopWords()
	indices := numericTerms.FindAllStringIndex(text, -1)
	// Regex offsets are bytes; the public binding uses zero-based Unicode code points.
	offsets := make(map[int]int, 2*len(indices))
	for i, n := 0, 0; i < len(text); n++ {
		offsets[i] = n
		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if i == len(text) {
			offsets[i] = n + 1
		}
	}
	var spans []hopSpan
	for i := range indices {
		novel := make(map[string]bool, 3)
		for j := i; j < len(indices) && j < i+3; j++ {
			start, end := indices[i][0], indices[j][1]
			if offsets[end]-offsets[start] > maxHopSpan {
				break
			}
			term := strings.ToLower(text[indices[j][0]:end])
			if !original[term] && !slices.Contains(stops, term) {
				novel[term] = true
			}
			if len(novel) > 0 {
				spans = append(spans, hopSpan{offsets[start], offsets[end], len(novel), text[start:end]})
			}
		}
	}
	sort.SliceStable(spans, func(i, j int) bool {
		a, b := spans[i], spans[j]
		if a.novel != b.novel {
			return a.novel > b.novel
		}
		if a.end-a.begin != b.end-b.begin {
			return a.end-a.begin > b.end-b.begin
		}
		return a.begin < b.begin
	})
	return spans
}

// Bind a choice to the exact refreshed Evidence, not just a positional slot.
// Encoded lengths are unambiguous, and IDs/content are not exposed in the
// option identifier. A stable Evidence ID cannot reuse a stale context's ID.
func hopItemIdentity(question, space string, item RecallResultItem) string {
	value, _ := json.Marshal([4]string{question, space, item.EvidenceID, hashHopText(item.Context)})
	return hashHopText(string(value))
}

func newHopPacket(round int, question string, hits []RecallResultItem, spaces map[string]string, used, seenQueries map[string]bool, exclusions map[string]int) (hopPacket, string) {
	p := hopPacket{Round: round, Question: question, Items: []hopItem{}, Options: []hopOption{{ID: "sufficient"}, {ID: "no_clue"}}}
	original := map[string]bool{}
	for _, s := range numericTerms.FindAllString(strings.ToLower(question), -1) {
		original[s] = true
	}
	seen := map[string]bool{}
	stop := "no_clue"
	questionSize := utf8.RuneCountInString(question) + 1 // including the separating space
	for i, hit := range hits[:min(len(hits), maxHopItems)] {
		if hit.ContextTruncated || strings.TrimSpace(hit.Context) == "" {
			continue
		}
		space, ok := spaces[hit.EvidenceID]
		if !ok || space == "" {
			continue
		}
		p.Items = append(p.Items, hopItem{hit.EvidenceID, space, hit.Context})
		count, identity := 0, ""
		for _, c := range hopClues(hit.Context, original) {
			key := normalizedHopQuery(c.text)
			if seen[key] || used[key] {
				continue
			}
			// An infeasible span cannot claim a spelling or a slot. A
			// later hit may ground the same span in an eligible space.
			switch {
			case questionSize+c.end-c.begin > maxHopQuery:
				stop = "query_limit"
				continue
			case exclusions[space] > 200:
				stop = "exclusion_limit"
				continue
			case seenQueries[normalizedHopQuery(question+" "+c.text)]:
				stop = "repeat_query"
				continue
			}
			seen[key] = true
			if identity == "" {
				identity = hopItemIdentity(question, space, hit)
			}
			p.Options = append(p.Options, hopOption{fmt.Sprintf("r%d_i%d_%d_%d_%s", round, i, c.begin, c.end, identity), hit.EvidenceID, space, c.text, c.begin, c.end})
			count++
			if count == maxHopClues {
				break
			}
		}
	}
	if len(p.Options) > 2 {
		stop = ""
	}
	return p, stop
}

// ReplayHopPolicy reproduces the exact serialized assessment packet or the
// closed server-side stop. The caller must verify the ranked evidence and
// earlier completed lookups first. This performs no retrieval or model work.
func ReplayHopPolicy(round int, question string, hits []RecallResultItem, spaces map[string]string, usedClues []string, exclusions map[string]int) (packet []byte, stop string, err error) {
	used := map[string]bool{}
	queries := map[string]bool{normalizedHopQuery(question): true}
	for _, clue := range usedClues {
		used[normalizedHopQuery(clue)] = true
		queries[normalizedHopQuery(question+" "+clue)] = true
	}
	p, stop := newHopPacket(round, question, hits, spaces, used, queries, exclusions)
	if stop != "" {
		return nil, stop, nil
	}
	packet, err = json.Marshal(p)
	return packet, "", err
}

func (p hopPacket) clue(id string) (hopOption, bool) {
	for _, o := range p.Options {
		if o.ID == id && o.Text != "" {
			return o, true
		}
	}
	return hopOption{}, false
}
