package contract

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestHeadingUnitEmbedding(t *testing.T) {
	h, err := ResolveHeading(HeadingGenerated, "Atlas migration", "Atlas migration completed.\nVersion 2.8 shipped.", 27, true)
	require.NoError(t, err)
	got, ok := h.Render(1, "  Version 2.8 shipped.\n")
	require.True(t, ok)
	require.Equal(t, "Atlas migration\nVersion 2.8 shipped.", got)
	require.Equal(t, strings.TrimPrefix(EvidenceContentHash(got), "sha256:"), HeadingInputHash(got))
	for _, body := range []string{"", "  ", "Atlas migration details", strings.Repeat("界", MaxRememberItemRunes)} {
		_, ok = h.Render(1, body)
		require.False(t, ok)
	}
	_, ok = h.Render(0, "Opening")
	require.False(t, ok)
	title, err := ResolveHeading(HeadingTitle, "", "東京\r\n説明", 4, true)
	require.NoError(t, err)
	require.Equal(t, "東京", title.Text)
	_, err = ResolveHeading(HeadingTitle, "", "東京\n説明", 1, true)
	require.Error(t, err)
	_, err = ResolveHeading(HeadingGenerated, "東京", "東京", 2, false)
	require.Error(t, err)
}

func TestHeadingUnitDecisionCompoundIdentifiers(t *testing.T) {
	for _, pair := range [][2]string{{"Atlas uses 5 mg.", "Atlas .5 mg"}, {"Atlas uses .5 mg.", "Atlas 5 mg"}, {"Atlas uses .NET.", "Atlas NET"}, {"Atlas uses NET.", "Atlas .NET"}, {"Atlas uses 5 mg.", "Atlas - 5 mg"}, {"Atlas uses 5 mg.", "Atlas 5 %"}} {
		_, err := ResolveHeading(HeadingGenerated, pair[1], pair[0]+"\nAtlas monitoring continues.", len(pair[0])+1, true)
		require.Error(t, err, pair[1])
	}
	for _, text := range []string{"Atlas .NET", "Atlas .5 mg"} {
		_, err := ResolveHeading(HeadingGenerated, text, "Atlas uses .NET.\nAtlas uses .5 mg.", 17, true)
		require.NoError(t, err)
	}
	const original = "Atlas 2.8 uses DB-17.\nRelease 3.1 uses API-44."
	for _, text := range []string{"Atlas 3.8", "DB-44", "API-17", "Atlas 8", "Atlas +2.8"} {
		_, err := ResolveHeading(HeadingGenerated, text, original, 23, true)
		require.Error(t, err, text)
	}
	_, err := ResolveHeading(HeadingGenerated, "Atlas 2.8 DB-17", original, 23, true)
	require.NoError(t, err)
}

func TestHeadingUnitDecisionReconstruction(t *testing.T) {
	const original = "東京\n移転"
	item := HeadingItem{
		Original: original, Hash: EvidenceContentHash(original),
		Parts:    []HeadingPart{{End: 3, Body: "東京\n"}, {Index: 1, Start: 3, End: 5, Body: "移転"}},
		Decision: Heading{Kind: HeadingTitle, Text: "東京", Model: "fixture"},
	}
	require.NoError(t, item.Validate())
	for name, corrupt := range map[string]func(*HeadingItem){
		"changed original":     func(i *HeadingItem) { i.Original += "!" },
		"missing tail":         func(i *HeadingItem) { i.Parts = i.Parts[:1] },
		"overlap":              func(i *HeadingItem) { i.Parts[1].Start-- },
		"wrong passage":        func(i *HeadingItem) { i.Parts[1].Body = "別件" },
		"unrelated title":      func(i *HeadingItem) { i.Decision.Text = "大阪" },
		"unknown model":        func(i *HeadingItem) { i.Decision.Model = "" },
		"unsupported decision": func(i *HeadingItem) { i.Decision.Kind = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			broken := item
			broken.Parts = append([]HeadingPart(nil), item.Parts...)
			corrupt(&broken)
			require.Error(t, broken.Validate())
		})
	}
}
