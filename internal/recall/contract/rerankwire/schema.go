// Package rerankwire defines the private hosted rerank evaluation protocol.
// These are not MCP response types or public evaluation artifacts.
package rerankwire

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

const (
	Trial                  = "rerank"
	StrategyDecisionHop    = "decision_hop"
	StrategyOrdinary       = "ordinary"
	MatrixVersion          = 3
	RuntimeManifestVersion = 4
	ScoreIdentityVersion   = 4
	ReceiptVersion         = 1

	DecisionProvider       = "openai"
	DecisionEndpoint       = "https://api.openai.com/v1"
	DecisionModel          = "gpt-6-luna"
	DecisionInputTokens    = 32000
	DecisionQuestionTokens = 32000
	DecisionTimeoutSeconds = 10
	DecisionConcurrency    = 4

	PhaseRerank     = "rerank"
	PhaseAssessment = "assessment"

	OrderScored   = "scored"
	OrderDegraded = "degraded"
	OrderSkipped  = "skipped"
	OrderFailed   = "failed"

	RouteEvent            = "recall_decision_route"
	OrderEvent            = "recall_decision_order"
	LookupEvent           = "recall_decision_lookup"
	DecisionExchangeEvent = "decision.exchange.completed"
	DecisionPayloadEvent  = "decision.exchange.payload"
	SummaryEvent          = "eval_rerank_summary"
)

var revision = regexp.MustCompile(`^[0-9a-f]{40}$`)

// JobBinding identifies the native job and the original status records. The
// surrounding SplitBinding pins the matrix, preview, source and seeded data.
type JobBinding struct {
	Version               int    `json:"version"`
	WorkflowRunID         string `json:"workflow_run_id"`
	RunAttempt            int    `json:"run_attempt"`
	JobID                 string `json:"job_id"`
	WorkflowSHA           string `json:"workflow_sha"`
	HeadRef               string `json:"head_ref"`
	PreviewStatusID       string `json:"preview_status_id"`
	ProductionE2EStatusID string `json:"production_e2e_status_id"`
	RepositoryCIStatusID  string `json:"repository_ci_status_id"`
}

// ValidFor checks shape and linkage, not the remote permissions or job proof.
func (b JobBinding) ValidFor(workflowRunID, sourceSHA string) bool {
	branch, branchRef := strings.CutPrefix(b.HeadRef, "refs/heads/")
	return b.Version == MatrixVersion && b.RunAttempt == 1 &&
		branchRef && branch != "" && branch != "main" && !strings.ContainsAny(branch, " \t\r\n\x00") &&
		b.WorkflowRunID == workflowRunID && validID(b.WorkflowRunID) &&
		b.WorkflowSHA == sourceSHA && revision.MatchString(b.WorkflowSHA) &&
		validID(b.JobID) && validID(b.PreviewStatusID) &&
		validID(b.ProductionE2EStatusID) && validID(b.RepositoryCIStatusID) &&
		b.PreviewStatusID != b.ProductionE2EStatusID && b.PreviewStatusID != b.RepositoryCIStatusID &&
		b.ProductionE2EStatusID != b.RepositoryCIStatusID
}

// UnmarshalJSON rejects explicitly empty or null bindings instead of letting
// them masquerade as the absent, zero-valued field on a legacy receipt.
func (b *JobBinding) UnmarshalJSON(data []byte) error {
	type wire JobBinding
	var decoded wire
	if err := jsonstrict.Decode(bytes.NewReader(data), &decoded, 4096); err != nil {
		return err
	}
	value := JobBinding(decoded)
	if !value.ValidFor(value.WorkflowRunID, value.WorkflowSHA) {
		return errors.New("invalid rerank job binding")
	}
	*b = value
	return nil
}

func validID(value string) bool {
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == value
}

// CallScope comes from the verified runtime binding and server authorization.
// Replay joins CorrelationID to its own authenticated question and call record.
type CallScope struct {
	WorkflowRunID string `json:"workflow_run_id"`
	RunAttempt    int    `json:"run_attempt"`
	JobID         string `json:"job_id"`
	Dataset       string `json:"dataset"`
	Strategy      string `json:"strategy"`
	CorrelationID string `json:"correlation_id"`
	OperationID   string `json:"operation_id"`
	RecallID      string `json:"recall_id"`
	TeamID        string `json:"team_id"`
	ProfileID     string `json:"profile_id"`
	CredentialID  string `json:"credential_id"`
}

type LookupScope struct {
	CallScope
	Round  int `json:"round"`
	Lookup int `json:"lookup"`
}

type RouteReceipt struct {
	CallScope
	Version                int    `json:"version"`
	SettingsRevision       string `json:"settings_revision"`
	PolicyRevision         string `json:"policy_revision"`
	Provider               string `json:"provider"`
	RequestedModel         string `json:"requested_model"`
	RecallRerankingEnabled bool   `json:"recall_reranking_enabled"`
	RecallHopEnabled       bool   `json:"recall_hop_enabled"`
	AssessmentRoute        string `json:"assessment_route"`
	MaxInputTokens         int    `json:"max_input_tokens"`
	MaxQuestionInputTokens int    `json:"max_question_input_tokens"`
	Reason                 string `json:"reason"`
}

// FetchReceipt separates executed fetches from the later selection cap. An
// unused prepared read still appears; zero means no read of that kind ran.
type FetchReceipt struct {
	RequestedLimit     int    `json:"requested_limit"`
	CandidateLimit     int    `json:"candidate_limit"`
	SelectionLimit     int    `json:"selection_limit"`
	LexicalReadLimit   int    `json:"lexical_read_limit"`
	VectorReadLimit    int    `json:"vector_read_limit"`
	PreparedReadLimit  int    `json:"prepared_read_limit"`
	PreparedUsed       bool   `json:"prepared_used"`
	IndexID            string `json:"index_id"`
	IndexGeneration    int64  `json:"index_generation"`
	RankingPolicy      string `json:"ranking_policy"`
	CandidateCaptureID string `json:"candidate_capture_id"`
}

type GroupRef struct {
	GroupID      string `json:"group_id"`
	QuestionName string `json:"question_name"`
	EvidenceID   string `json:"evidence_id,omitempty"`
}

type Candidate struct {
	GroupRef
	Rank      int    `json:"rank"`
	SHA256    string `json:"sha256"`
	Truncated bool   `json:"truncated"`
}

type GroupScore struct {
	GroupID       string             `json:"group_id"`
	Score         float64            `json:"score"`
	Probabilities map[string]float64 `json:"probabilities"`
	Confidence    float64            `json:"confidence"`
}

// OrderReceipt records one branch before trimming. A degraded optional task
// keeps the entire Before order and does not publish partial Scores.
type OrderReceipt struct {
	LookupScope
	FetchReceipt
	Version          int          `json:"version"`
	SpaceID          string       `json:"space_id"`
	SpaceKind        string       `json:"space_kind"`
	SpaceGeneration  int64        `json:"space_generation"`
	TaskID           string       `json:"task_id,omitempty"`
	SettingsRevision string       `json:"settings_revision"`
	Status           string       `json:"status"`
	Reason           string       `json:"reason"`
	Before           []Candidate  `json:"before"`
	After            []string     `json:"after"`
	Scores           []GroupScore `json:"scores"`
	ExchangeIDs      []string     `json:"exchange_ids"`
}

type EvidenceRank struct {
	SpaceID    string `json:"space_id"`
	EvidenceID string `json:"evidence_id"`
	SHA256     string `json:"sha256"`
	Rank       int    `json:"rank"`
	Truncated  bool   `json:"truncated"`
}

type BranchCapture struct {
	SpaceID   string `json:"space_id"`
	CaptureID string `json:"capture_id"`
}

// LookupReceipt links the two independently merged orders to their branch
// receipts. Subsequent lookups and final returned evidence are separate.
type LookupReceipt struct {
	LookupScope
	Version  int             `json:"version"`
	Limit    int             `json:"limit"`
	Branches []BranchCapture `json:"branches"`
	Before   []EvidenceRank  `json:"before"`
	After    []EvidenceRank  `json:"after"`
}

type Task struct {
	LookupScope
	Version          int    `json:"decision_receipt_version"`
	SpaceID          string `json:"space_id,omitempty"`
	SpaceKind        string `json:"space_kind,omitempty"`
	SpaceGeneration  int64  `json:"space_generation,omitempty"`
	TaskID           string `json:"task_id"`
	Phase            string `json:"phase"`
	SettingsRevision string `json:"settings_revision"`
}

type taskKey struct{}

func WithTask(ctx context.Context, task Task) context.Context {
	return context.WithValue(ctx, taskKey{}, task)
}

func TaskFromContext(ctx context.Context) (Task, bool) {
	task, ok := ctx.Value(taskKey{}).(Task)
	return task, ok
}

type DecisionUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// ExchangeReceipt is evidence of a physical request only when Dispatched is
// true. Request and response chunk groups use ExchangeID with their direction.
type ExchangeReceipt struct {
	Task
	ExchangeID      string         `json:"exchange_id,omitempty"`
	Batch           int            `json:"batch"`
	Attempt         int            `json:"attempt"`
	Groups          []GroupRef     `json:"groups"`
	Admitted        bool           `json:"admitted"`
	Dispatched      bool           `json:"dispatched"`
	Provider        string         `json:"provider"`
	RequestedModel  string         `json:"requested_model"`
	ResolvedModel   string         `json:"resolved_model"`
	Usage           *DecisionUsage `json:"usage"`
	Status          int            `json:"status"`
	Outcome         string         `json:"outcome"`
	Reason          string         `json:"reason_code"`
	CaptureState    string         `json:"capture_state"`
	CaptureReason   string         `json:"capture_reason"`
	RequestSHA256   string         `json:"request_sha256,omitempty"`
	ResponseSHA256  string         `json:"response_sha256,omitempty"`
	RequestPresent  bool           `json:"request_present"`
	ResponsePresent bool           `json:"response_present"`
	ElapsedUS       int64          `json:"elapsed_us"`
}
