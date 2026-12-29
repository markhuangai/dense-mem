package contract

import "time"

// RetiredValidAtReason and RetiredValidAtGuidance identify the unsupported
// effective-date filter without echoing any caller-supplied value.
const (
	RetiredValidAtReason   = "valid_at_retired"
	RetiredValidAtGuidance = "Remove valid_at. Use known_at only to limit results by when Evidence was recorded."
)

type Request struct {
	Query            string            `json:"query"`
	Limit            int               `json:"limit,omitempty"`
	TopicIDs         []string          `json:"topic_ids,omitempty"`
	TopicLimit       *int              `json:"topic_limit,omitempty"`
	KnownAt          *time.Time        `json:"known_at,omitempty"`
	MetadataFilter   map[string]string `json:"metadata_filter,omitempty"`
	KnownEvidenceIDs []string          `json:"known_evidence_ids,omitempty"`
}

type RecallRequest = Request
