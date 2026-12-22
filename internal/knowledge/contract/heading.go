package contract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	HeadingPolicy    = "remember.heading.v1"
	HeadingMaxRunes  = 128
	HeadingTitle     = "title"
	HeadingGenerated = "generated"
	HeadingSkip      = "skip"
)

// Heading is derived search metadata. Its text must never enter an Evidence slice.
type Heading struct {
	Kind  string
	Text  string
	Model string
}

func ResolveHeading(kind, proposal, original string, firstEnd int, multiple bool) (Heading, error) {
	invalid := fmt.Errorf("heading must be a supported subject of this item")
	if kind == HeadingSkip && proposal == "" {
		return Heading{Kind: HeadingSkip}, nil
	}
	if !multiple {
		return Heading{}, invalid
	}
	text := proposal
	switch kind {
	case HeadingTitle:
		line, _, found := strings.Cut(original, "\n")
		if !found || proposal != "" || utf8.RuneCountInString(line) > firstEnd {
			return Heading{}, invalid
		}
		text = strings.TrimSuffix(line, "\r")
	case HeadingGenerated:
		if strings.TrimSpace(text) != text || !supportedHeading(original, text) {
			return Heading{}, invalid
		}
	default:
		return Heading{}, invalid
	}
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > HeadingMaxRunes || strings.TrimSpace(text) == "" || strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) }) >= 0 {
		return Heading{}, invalid
	}
	return Heading{Kind: kind, Text: text}, nil
}

// Limit generated vocabulary to this item. A sibling in the same model request
// cannot supply names, numbers or other subject words.
func supportedHeading(original, text string) bool {
	// Allow the model to omit source sentence endings. Never normalize away
	// punctuation in the proposal: .5, 5, .NET and NET are distinct terms.
	available := make(map[string]bool)
	for _, field := range strings.Fields(strings.ToLower(original)) {
		available[field] = true
		available[strings.TrimRight(field, ".,;:!?。！？、，；：")] = true
	}
	for _, field := range strings.Fields(strings.ToLower(text)) {
		if !available[field] || strings.IndexFunc(field, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
			return false
		}
	}
	return strings.TrimSpace(text) != "" && !strings.ContainsAny(text, "⟦⟧")
}

func (h Heading) Render(index int, body string) (string, bool) {
	body = strings.TrimSpace(body)
	if index <= 0 || h.Text == "" || body == "" || strings.HasPrefix(body, strings.TrimSpace(h.Text)) {
		return "", false
	}
	rendered := h.Text + "\n" + body
	if utf8.RuneCountInString(rendered) > MaxRememberItemRunes {
		return "", false
	}
	return rendered, true
}

// HeadingItem is a bounded snapshot. The original and ordinal spans are
// immutable. A worker must still verify authorization and versions at publish.
type HeadingItem struct {
	TeamID, ID, OwnerID, SpaceID string
	Generation                   int64
	Original, Hash               string
	DecisionID                   string
	RunID                        string
	Attempts                     int
	CreatedAt                    time.Time
	Decision                     Heading
	Parts                        []HeadingPart
	Contract                     ActiveSearchContract
}

type HeadingPart struct {
	Index, Start, End                            int
	Body, OccurrenceID, FragmentID, DocumentHash string
	Version                                      int64
	Reused                                       bool
	CurrentInputHash                             string
}

func (s HeadingItem) Validate() error {
	if EvidenceContentHash(s.Original) != s.Hash || len(s.Parts) == 0 || len(s.Parts) > MaxRememberPartitions {
		return fmt.Errorf("heading item identity is invalid")
	}
	original := []rune(s.Original)
	offset := 0
	for i, p := range s.Parts {
		if p.Index != i || p.Start != offset || p.End <= offset || p.End > len(original) || string(original[offset:p.End]) != p.Body {
			return fmt.Errorf("heading source reconstruction failed")
		}
		offset = p.End
	}
	if offset != len(original) {
		return fmt.Errorf("incomplete heading source")
	}
	if s.Decision.Kind != "" {
		proposal := s.Decision.Text
		if s.Decision.Kind == HeadingTitle {
			proposal = ""
		}
		expected, err := ResolveHeading(s.Decision.Kind, proposal, s.Original, s.Parts[0].End, len(s.Parts) > 1)
		if err != nil || expected.Text != s.Decision.Text || s.Decision.Model == "" {
			return fmt.Errorf("invalid heading decision")
		}
	}
	return nil
}

// HeadingWork is valid only inside WithHeadingPass. The adapter pins the
// database session that owns the pass, never a transaction across AI calls.
type HeadingWork interface {
	Record(context.Context, HeadingUsage) error
	Check(context.Context, HeadingItem) error
	Checkpoint(context.Context, HeadingItem, Heading) error
	Publish(context.Context, HeadingItem, map[string][]float32) error
}
type HeadingRepository interface {
	WithHeadingPass(context.Context, string, func(context.Context, HeadingWork, HeadingItem) error) (int, bool, error)
}

func HeadingInputHash(text string) string {
	return strings.TrimPrefix(EvidenceContentHash(text), "sha256:")
}

type HeadingUsage struct{ Assessments, Embeddings, Retries, Input, Output, Unknown int }

var ErrHeadingLeaseLost = errors.New("heading lease lost")
var ErrHeadingAccess = errors.New("heading access unavailable")
var ErrHeadingSourceChanged = errors.New("heading source is not current")
var ErrHeadingAssessment = errors.New("heading assessment failed")
var ErrHeadingCreditsExhausted = errors.New("heading provider credits exhausted")
var ErrHeadingEmbedding = errors.New("heading embedding failed")

func HeadingFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrHeadingCreditsExhausted):
		return "credit_balance_exhausted"
	case errors.Is(err, context.Canceled):
		return "worker_interrupted"
	case errors.Is(err, ErrHeadingLeaseLost):
		return "lease_lost"
	case errors.Is(err, ErrHeadingAccess):
		return "access_unavailable"
	case errors.Is(err, ErrHeadingSourceChanged):
		return "source_changed"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout_usage_unknown"
	case errors.Is(err, ErrHeadingAssessment):
		return "assessment_failed"
	case errors.Is(err, ErrHeadingEmbedding):
		return "embedding_failed"
	default:
		return "storage_or_validation_failed"
	}
}

type HeadingStatus struct {
	LastRun    *time.Time `json:"last_run,omitempty"`
	Discovered bool       `json:"discovered"`

	Remaining   int64      `json:"remaining"`
	Completed   int64      `json:"completed"`
	Vectors     int64      `json:"vectors"`
	Skipped     int64      `json:"skipped"`
	Retrying    int64      `json:"retrying"`
	Failed      int64      `json:"failed"`
	LastChecked *time.Time `json:"last_checked,omitempty"`
}
