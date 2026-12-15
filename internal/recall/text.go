package recall

import (
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func splitTerms(query string) []string {
	return strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

const numericPart = `[+＋−－.,．，٫-]\p{N}+`

var strictNumber = regexp.MustCompile(numericPart)
var numericTerms = regexp.MustCompile(`\p{N}*(?:` + numericPart + `)+|[\p{L}\p{N}]+`)

func planText(query string) recallcontract.TextPlan {
	if strictNumber.MatchString(query) {
		return recallcontract.TextPlan{}
	}
	var plan recallcontract.TextPlan
	words := splitTerms(query)
	stops := topic.VocabularyStopWords()
	var names, others []string
	previous := ""
	for _, raw := range words {
		w := strings.ToLower(raw)
		// A relaxed match must never strip polarity or a numeric restriction.
		if w == "no" || w == "nor" || w == "not" || w == "never" || w == "without" || w == "except" || w == "t" {
			return recallcontract.TextPlan{}
		}
		numeric := strings.IndexFunc(w, unicode.IsNumber) >= 0
		if numeric && !slices.Contains(plan.Required, w) {
			plan.Required = append(plan.Required, w)
		}
		if len(plan.Required) > 2 || len(w) > 128 {
			return recallcontract.TextPlan{}
		}
		if slices.Contains(stops, w) || (!numeric && utf8.RuneCountInString(w) < 2) {
			previous = ""
			continue
		}
		r, _ := utf8.DecodeRuneInString(raw)
		name := unicode.IsUpper(r) || numeric || strings.Contains(query, "\""+raw+" ") || strings.Contains(query, " "+raw+"\"")
		if name {
			if previous != "" && previous != w && len(plan.Phrases) < 2 {
				plan.Phrases = append(plan.Phrases, previous+" "+w)
			}
			previous = w
			names = append(names, w)
		} else {
			previous = ""
			others = append(others, w)
		}
	}
	for _, w := range append(names, others...) {
		if !slices.Contains(plan.Terms, w) {
			plan.Terms = append(plan.Terms, w)
		}
		if len(plan.Terms) == 6 {
			break
		}
	}
	plan.Phrases = slices.DeleteFunc(plan.Phrases, func(p string) bool {
		words := strings.Fields(p)
		return !slices.Contains(plan.Terms, words[0]) || !slices.Contains(plan.Terms, words[1])
	})
	if len(plan.Terms) < 2 {
		return recallcontract.TextPlan{}
	}
	for _, pair := range []string{plan.Terms[0] + " " + plan.Terms[1], strings.Join(plan.Terms[len(plan.Terms)-2:], " ")} {
		if !slices.Contains(plan.Pairs, pair) {
			plan.Pairs = append(plan.Pairs, pair)
		}
	}
	return plan
}

func localOrder(candidates []recallCandidate, batch *recallcontract.RecallCandidateBatch, hydrated *recallcontract.EvidenceHydration, input recallcontract.RecallEvidenceInput) ([]recallCandidate, int) {
	plan := input.TextPlan
	if input.SkipRefinement || len(plan.Terms) < 2 || len(candidates) < 2 ||
		(len(batch.TextHits) > 0 && len(batch.VectorHits) > 0 && batch.TextHits[0].SourceID == batch.VectorHits[0].SourceID) {
		return candidates, 0
	}
	groups, suppressed, _ := eligibleEvidenceGroups(hydrated.Groups, hydrated.Hits, input.KnownEvidenceIDs)
	strict := map[string]bool{}
	for _, h := range batch.TextHits[:min(len(batch.TextHits), batch.StrictTextCount)] {
		strict[h.SourceID] = true
	}
	var slots []int
	seen := map[string]bool{}
	type match struct {
		phrase bool
		mask   uint
	}
	var matches []match
	var covered uint
	for i, c := range candidates {
		hit, ok := hydrated.Hits[c.ID]
		if !ok || suppressed[c.ID] {
			continue
		}
		if group := groups[c.ID].ID; group != "" {
			if seen[group] {
				continue
			}
			seen[group] = true
		}
		context := strings.ToLower(hit.Context)
		var terms []string
		if len(plan.Required) > 0 {
			terms = numericTerms.FindAllString(context, -1)
		} else {
			terms = splitTerms(context)
		}
		text := " " + strings.Join(terms, " ") + " "
		m := match{}
		for j, t := range plan.Terms {
			if strings.Contains(text, " "+t+" ") {
				m.mask |= 1 << j
			}
		}
		qualified := true
		for _, required := range plan.Required {
			qualified = qualified && strings.Contains(text, " "+required+" ")
		}
		if !qualified {
			m.mask = 0
		}
		for _, p := range plan.Phrases {
			m.phrase = m.phrase || (qualified && strings.Contains(text, " "+p+" "))
		}
		slots = append(slots, i)
		matches = append(matches, m)
		if len(slots) == 20 {
			break
		}
	}
	promoted := 0
	for i := 0; i < min(10, len(slots)); i++ {
		pinned := func(j int) bool {
			id := candidates[slots[j]].ID
			return groups[id].ID != "" || strict[id] || hydrated.Hits[id].Bridge != nil
		}
		if i > 0 && !pinned(i) && promoted < 2 {
			strength := func(m match) int {
				n := bits.OnesCount(m.mask &^ covered)
				if m.phrase {
					n += 2
				}
				return n
			}
			best := i
			for j := i + 1; j < len(slots); j++ {
				if !pinned(j) && strength(matches[j]) > strength(matches[best]) && (matches[j].phrase || bits.OnesCount(matches[j].mask) >= 2) {
					best = j
				}
			}
			if best != i {
				// Rotate only the free representative slots so ties and reserved seats stay stable.
				selected, match := candidates[slots[best]], matches[best]
				dest := best
				for j := best - 1; j >= i; j-- {
					if pinned(j) {
						continue
					}
					candidates[slots[dest]], matches[dest] = candidates[slots[j]], matches[j]
					dest = j
				}
				candidates[slots[i]], matches[i] = selected, match
				promoted++
			}
		}
		covered |= matches[i].mask
	}
	return candidates, promoted
}
