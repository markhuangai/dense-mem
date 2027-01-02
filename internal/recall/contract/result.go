package contract

import (
	"context"
	"errors"
	"time"

	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
)

var ErrInvalidInput = errors.New("recall: invalid input")

const MaxRecallCandidateCount = 200

type Service interface {
	Recall(context.Context, Request) (*RecallResult, error)
}
type Repository interface {
	ReadEvidenceCandidates(context.Context, RecallEvidenceInput, *searchcontract.ActiveSearchContract, int) (*RecallCandidateBatch, error)
	HydrateEvidence(context.Context, RecallEvidenceInput, *searchcontract.ActiveSearchContract, []string) (map[string]RecallEvidenceHit, error)
	LoadRecallConflicts(context.Context, RecallEvidenceInput, []RecallEvidenceHit) (*RecallConflicts, error)
}
type SearchRepository interface {
	GetActiveSearchContract(context.Context) (*searchcontract.ActiveSearchContract, error)
	Repository
}
type EvidenceSnapshotRepository interface {
	WithEvidenceSnapshot(context.Context, string, func(SearchRepository) error) error
}
type OrganizedSearchRepository interface {
	HydrateOrganizedEvidence(context.Context, RecallEvidenceInput, *searchcontract.ActiveSearchContract, []string) (*EvidenceHydration, error)
}
type EvidenceBridgeRepository interface {
	ReadEvidenceBridges(context.Context, RecallEvidenceInput, *searchcontract.ActiveSearchContract, []string) ([]EvidenceBridge, error)
}
type EvidenceBridge struct {
	SeedExcerpt string `json:"seed_excerpt,omitempty"`
	SeedID      string
	EvidenceID  string
	Term        string
	Fanout      int
}
type RecallConflicts struct{ Evidence []EvidenceConflictCaseRecord }
type LexicalRepository interface {
	ReadLexicalCandidates(context.Context, RecallEvidenceInput, *searchcontract.ActiveSearchContract, int) (*LexicalCandidates, error)
}

type LexicalCandidates struct {
	Hits      []searchcontract.SearchHit
	Strict    int
	ReadLimit int `json:"-"`
}

// RecallChannelReads describes the logical caps used by the data actually
// selected, not SQL scans or ANN exploration. A zero cap means no such read.
type RecallChannelReads struct {
	LexicalLimit int
	VectorLimit  int
	PreparedUsed bool
}

type RecallCandidateBatch struct {
	// A nil receipt means the repository cannot attest the channel reads.
	ReadLimits      *RecallChannelReads `json:"-"`
	StrictTextCount int
	TextHits        []searchcontract.SearchHit
	VectorHits      []searchcontract.SearchHit
	ExpansionHits   []searchcontract.SearchHit
	SearchState     string
}

type EvidenceHydration struct {
	Hits                    map[string]RecallEvidenceHit
	Groups                  []equivalence.RecallEvidenceGroup
	OrganizationDegradation string
}

type BridgeProbe struct {
	SeedID, Term, Reason string
	Fanout               int
}
type RecallEvidenceInput struct {
	Probes              *[]BridgeProbe `json:"-"`
	TextPlan            TextPlan
	PreparedText        *LexicalCandidates                   `json:"-"`
	PreparedContract    *searchcontract.ActiveSearchContract `json:"-"`
	LengthFirst         bool
	SkipRefinement      bool
	FullRelaxedVote     bool
	MetadataFilter      map[string]string
	ExpansionEnabled    bool
	OrganizationEnabled bool
	TeamID              string
	Query               string
	QueryEmbedding      []float32
	Limit               int
	KnownAt             *time.Time
	// Final opted-in Recall requires present eligibility of every historical conflict position.
	RequireCurrentConflictPositions bool `json:"-"`
	KnownEvidenceIDs                []string
	SpaceID                         string
	SpaceKind                       string
}

type RecallEvidenceResult struct {
	DecisionStages    []modelprovider.DecisionStage
	Degradations      []RecallDegradationResult
	TeamID            string
	SearchState       string
	Results           []RecallEvidenceHit
	EvidenceConflicts []EvidenceConflictCaseRecord
}

type RecallEvidenceHit struct {
	Bridge                *EvidenceBridge `json:"-"`
	ContextTruncated      bool
	EquivalentEvidenceIDs []string
	EquivalentsTruncated  bool
	TeamID                string
	EvidenceID            string
	Context               string
	Source                string
	SourceType            string
	CreatedAt             time.Time
	Rank                  int
	Score                 float64
	SearchState           string
	SpaceKind             string
}

type RecallResult struct {
	RankingMethod  string                        `json:"-"`
	DecisionStages []modelprovider.DecisionStage `json:"-"`
	RecallID       string                        `json:"recall_id"`
	Results        []RecallResultItem            `json:"results"`
	Conflicts      []RecallConflictSummary       `json:"conflicts"`

	SearchStates RecallSearchStates        `json:"search_states"`
	Degradations []RecallDegradationResult `json:"degradations"`

	Degradation *RecallDegradationResult `json:"-"`
	SearchState string                   `json:"-"`
}

type RecallResultItem struct {
	ContextTruncated      bool       `json:"context_truncated,omitempty"`
	EquivalentEvidenceIDs []string   `json:"equivalent_evidence_ids"`
	EquivalentsTruncated  bool       `json:"equivalents_truncated"`
	EvidenceID            string     `json:"evidence_id"`
	Rank                  int        `json:"rank"`
	Context               string     `json:"context,omitempty"`
	Source                string     `json:"source,omitempty"`
	SourceType            string     `json:"source_type,omitempty"`
	CreatedAt             *time.Time `json:"created_at,omitempty"`
	SpaceKind             string     `json:"space_kind,omitempty"`
}

type RecallConflictPosition struct {
	PositionID   string `json:"position_id"`
	Disposition  string `json:"disposition"`
	EvidenceID   string `json:"evidence_id,omitempty"`
	OccurrenceID string `json:"occurrence_id,omitempty"`
	Quote        string `json:"quote,omitempty"`
	SpanStart    int    `json:"span_start"`
	SpanEnd      int    `json:"span_end"`
	Authority    string `json:"authority,omitempty"`
	Submitted    bool   `json:"submitted,omitempty"`
}

type RecallConflictSummary struct {
	OmittedEvidenceIDs  []string                 `json:"-"`
	ConflictID          string                   `json:"conflict_id"`
	Version             int                      `json:"version"`
	Kind                string                   `json:"kind"`
	Status              string                   `json:"status"`
	PreferredPositionID string                   `json:"preferred_position_id,omitempty"`
	Positions           []RecallConflictPosition `json:"positions"`
	PositionsTruncated  bool                     `json:"positions_truncated"`
}

type RecallDegradationResult struct {
	Frontier        string `json:"frontier,omitempty"`
	RequiredFailure bool   `json:"required_failure,omitempty"`
	Optional        bool   `json:"optional,omitempty"`
	Code            string `json:"code"`
	Message         string `json:"message"`
}

type RecallSearchStates struct {
	Evidence string `json:"evidence"`
}
