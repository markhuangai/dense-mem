package recall

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestRecallHopBridgePlacement(t *testing.T) {
	// Mark the bridge in the original parent, before constructing either passage.
	// These are the Orchardhop and Citrine fixtures from the Decision and Recall tests.
	var orchard, citrine []string
	for i, place := range []string{"Birch", "Cedar", "Grove", "Hazel", "Iris", "Juniper", "Elm", "Maple", "Pine"} {
		orchard = append(orchard, "The Orchardhop pilot office oversees the "+place+" checklist.")
		citrine = append(citrine, fmt.Sprintf("citrine project note %d", i))
	}
	for _, f := range []struct {
		source, question, parent, bridge, namesake string
		clutter                                    []string
	}{
		{"orchard", "Which office oversees the Orchardhop pilot?",
			"The Orchardhop pilot names Zerophine as its owner.", "Zerophine",
			"The Orchardhop pilot office map lists an unrelated gallery named Zerophine.", orchard},
		{"citrine", "citrine project",
			"citrine project citrine project citrine project Arin Tan", "Arin Tan",
			"Arin Tan has an office in another city.", citrine},
	} {
		clutter := strings.Join(f.clutter, " ")
		for _, tc := range []struct {
			name, id, passage string
		}{
			{"positive", f.source, f.parent},
			{"no_grounding", f.source, f.question},
			{"namesake", "unrelated", f.namesake},
			{"early", f.source, f.parent + " " + clutter},
			{"late", f.source, clutter + " " + f.parent},
		} {
			t.Run(f.source+"/"+tc.name, func(t *testing.T) {
				hits := []RecallResultItem{{EvidenceID: tc.id, Context: tc.passage}}
				packet, stop := newHopPacket(1, f.question, hits, map[string]string{tc.id: "shared"}, nil, nil)
				require.Len(t, packet.Items, 1)
				options := packet.Options[2:] // Exclude sufficient and no_clue.
				require.LessOrEqual(t, len(options), 10)
				if tc.name == "no_grounding" {
					require.Empty(t, options)
					require.Equal(t, "no_clue", stop)
					return
				}
				require.Empty(t, stop)
				if tc.name == "early" || tc.name == "late" {
					require.Len(t, options, 10, "clutter must exercise the full option limit")
				}
				require.Equal(t, 1, strings.Count(tc.passage, f.bridge))
				prefix, _, _ := strings.Cut(tc.passage, f.bridge)
				start := utf8.RuneCountInString(prefix)
				end := start + utf8.RuneCountInString(f.bridge)
				hit, offered := false, false
				for _, o := range options {
					if o.Start <= start && end <= o.End {
						require.Equal(t, string([]rune(tc.passage)[o.Start:o.End]), o.Text)
						offered = true
						hit = hit || o.EvidenceID == f.source
					}
				}
				require.True(t, offered, "expected an option covering [%d,%d), including in the namesake control", start, end)
				require.Equal(t, tc.name != "namesake", hit)
				t.Logf("annotation [%d,%d), %d options, grounded hit=%t", start, end, len(options), hit)
			})
		}
	}
}
