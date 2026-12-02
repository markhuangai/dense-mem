package contract

import (
	"reflect"
	"strings"
	"testing"
)

func disjointUnicodeExcerpts() (*Submission, []ExtractionResponse, []Excerpt) {
	const content = " 🧭 Café カナ "
	const gap = " — "
	stride := len([]rune(content + gap))
	length := len([]rune(content))
	text := strings.Repeat(content+gap, MaxExcerpts)
	runes := []rune(text)
	submission, responses := evidenceOnlyExcerptFixture(text)
	submission.Intake.Windows[0].Core = nil
	responses[0].Coverage = nil
	for start := 0; start < len(runes); start += SegmentRunes {
		end := min(start+SegmentRunes, len(runes))
		ref := string(rune('A' + start/SegmentRunes))
		submission.Intake.Windows[0].Core = append(submission.Intake.Windows[0].Core,
			Segment{Ref: ref, EventIndex: 0, Start: start, End: end, Text: string(runes[start:end])})
		responses[0].Coverage = append(responses[0].Coverage, ref)
	}
	expected := make([]Excerpt, 0, MaxExcerpts)
	for index := range MaxExcerpts {
		start := index * stride
		expected = append(expected, Excerpt{EventIndex: 0, Start: start, End: start + length, Content: content})
	}
	responses[0].Excerpts = append(responses[0].Excerpts, expected...)
	return submission, responses, expected
}

func checkDisjointUnicodeExcerpts(testingContext testing.TB, submission *Submission, responses []ExtractionResponse, expected []Excerpt) {
	testingContext.Helper()
	selected, err := SelectedExcerpts(submission, responses)
	if err != nil || !reflect.DeepEqual(expected, selected) {
		testingContext.Fatalf("selection returned %d excerpts with error %v, want %d exact excerpts", len(selected), err, len(expected))
	}
}

func TestSelectedExcerptsPreserve100DisjointUnicodeSpans(t *testing.T) {
	submission, responses, expected := disjointUnicodeExcerpts()
	checkDisjointUnicodeExcerpts(t, submission, responses, expected)
}

func BenchmarkSelectedExcerpts100DisjointUnicode(benchmark *testing.B) {
	submission, responses, expected := disjointUnicodeExcerpts()
	checkDisjointUnicodeExcerpts(benchmark, submission, responses, expected)
	for benchmark.Loop() {
		if _, err := SelectedExcerpts(submission, responses); err != nil {
			benchmark.Fatal(err)
		}
	}
}
