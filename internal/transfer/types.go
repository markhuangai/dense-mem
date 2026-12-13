package transfer

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
)

const (
	Protocol                 = "dense-mem.instance-transfer.v1"
	Route                    = "/instance-transfer/v1"
	MaxTeamBytes       int64 = 512 << 20
	MaxTeamRows        int64 = 500000
	PartBytes                = 256 << 10
	MaxWireBytes             = 1 << 20
	MaxStagingBytes    int64 = 2 << 30
	PairingTTL               = 5 * time.Minute
	PreviewTTL               = 10 * time.Minute
	GrantTTL                 = 24 * time.Hour
	MaxRetries               = 10
	MaxPartSpans             = 256
	ComparisonPageRows       = 1024
	MaxManifestParts         = int(MaxTeamBytes/PartBytes) + int(MaxTeamRows/MaxPartSpans) + 128
)

var (
	ErrDenied                 = errors.New("transfer authorization denied")
	ErrInvalid                = errors.New("invalid transfer request")
	ErrStale                  = errors.New("transfer review changed or expired")
	ErrBlocked                = errors.New("transfer compatibility checks blocked")
	ErrConflict               = errors.New("transfer operation conflicts with current state")
	ErrIntegrity              = errors.New("transfer integrity verification failed")
	ErrNotFound               = errors.New("transfer not found")
	ErrLeaseLost              = errors.New("transfer worker lease lost")
	ErrPeerUnavailable        = errors.New("transfer peer unavailable")
	ErrStorageUnavailable     = errors.New("transfer storage temporarily unavailable")
	ErrProviderOutcomeUnknown = errors.New("transfer provider outcome is unknown")
)

type Phase string

const (
	AwaitingSource  Phase = "awaiting_source_approval"
	ReviewRequired  Phase = "review_required"
	Snapshotting    Phase = "snapshotting"
	Downloading     Phase = "downloading"
	Validating      Phase = "validating"
	AwaitingRebuild Phase = "awaiting_rebuild_approval"
	Rebuilding      Phase = "rebuilding"
	Preparing       Phase = "preparing"
	AwaitingHandoff Phase = "awaiting_handoff"
	Released        Phase = "released"
	Completed       Phase = "completed"
	Aborted         Phase = "aborted"
	Interrupted     Phase = "interrupted"
	Attention       Phase = "needs_attention"
)

type Actor = domain.ControlAuthorityGrant

type Identity struct {
	ID            uuid.UUID       `json:"id"`
	SigningKey    json.RawMessage `json:"signing_key"`
	EncryptionKey json.RawMessage `json:"encryption_key"`
	Fingerprint   string          `json:"fingerprint"`
}

type PrivateIdentity struct {
	Public        Identity
	SigningKey    ed25519.PrivateKey
	EncryptionKey *ecdsa.PrivateKey
}

type PairingRequest struct {
	Protocol    string    `json:"protocol"`
	ID          uuid.UUID `json:"id"`
	Destination Identity  `json:"destination"`
	SourceBase  string    `json:"source_base"`
	Challenge   string    `json:"challenge"`
	Purpose     string    `json:"purpose"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type Choice struct {
	Reference string `json:"reference"`
	Name      string `json:"name"`
}

type Pairing struct {
	Request   PairingRequest `json:"request"`
	Source    *Identity      `json:"source,omitempty"`
	Actor     Actor          `json:"actor"`
	Direction string         `json:"direction"`
	Choices   []Choice       `json:"choices"`
	Verified  bool           `json:"verified"`
	Revoked   bool           `json:"revoked"`
	ExpiresAt time.Time      `json:"expires_at"`
}

type Finding struct {
	Code    string `json:"code"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Remedy  string `json:"remedy"`
}

type Category struct {
	Name        string `json:"name"`
	Rows        int64  `json:"rows"`
	Bytes       int64  `json:"bytes"`
	Fingerprint string `json:"fingerprint"`
}

type ProviderMapping struct {
	SourceID      uuid.UUID `json:"source_id"`
	DestinationID uuid.UUID `json:"destination_id"`
	Name          string    `json:"name"`
	Kind          string    `json:"kind"`
	Issuer        string    `json:"issuer"`
	Tenant        string    `json:"tenant"`
	ClientID      string    `json:"client_id"`
	IdentityClaim string    `json:"identity_claim"`
	Disabled      bool      `json:"disabled"`
}

type SearchContract struct {
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	Dimensions            int    `json:"dimensions"`
	Metric                string `json:"metric"`
	Normalization         string `json:"normalization"`
	DocumentVersion       string `json:"document_version"`
	QueryVersion          string `json:"query_version"`
	Fingerprint           string `json:"fingerprint"`
	DeploymentFingerprint string `json:"deployment_fingerprint"`
}

type SearchImpact struct {
	Contract            SearchContract `json:"contract"`
	RequiresRebuild     bool           `json:"requires_rebuild"`
	SharedDocuments     int64          `json:"shared_documents"`
	PrivateDocuments    int64          `json:"private_documents"`
	TopicDocuments      int64          `json:"topic_documents"`
	InputBytes          int64          `json:"input_bytes"`
	InputTokens         int64          `json:"input_tokens"`
	TokenEstimateMethod string         `json:"token_estimate_method"`
	EstimatedCost       *float64       `json:"estimated_cost"`
	CostCurrency        string         `json:"cost_currency"`
	Disclosure          string         `json:"disclosure"`
	UnpricedReason      string         `json:"unpriced_reason"`
}

type Inventory struct {
	TeamID                 uuid.UUID             `json:"team_id"`
	TeamName               string                `json:"team_name"`
	Schema                 string                `json:"schema"`
	Fingerprint            string                `json:"fingerprint"`
	Categories             []Category            `json:"categories"`
	RecordFingerprint      string                `json:"record_fingerprint"`
	Rows                   int64                 `json:"rows"`
	Bytes                  int64                 `json:"bytes"`
	Providers              []ProviderMapping     `json:"providers"`
	SourceStagingBytes     int64                 `json:"source_staging_bytes"`
	Search                 SearchImpact          `json:"search"`
	RetentionDays          int                   `json:"retention_days"`
	ActiveContractID       uuid.UUID             `json:"active_contract_id"`
	EmbeddingContracts     []EmbeddingDefinition `json:"embedding_contracts"`
	MaintenanceConcurrency *int                  `json:"maintenance_concurrency"`
	Summary                []Counter             `json:"summary"`
	Findings               []Finding             `json:"findings"`
	Exclusions             []string              `json:"exclusions"`
}

type Counter struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

type EmbeddingDefinition struct {
	ID              uuid.UUID `json:"id"`
	Key             string    `json:"key"`
	Version         int       `json:"version"`
	Provider        string    `json:"provider"`
	Model           string    `json:"model"`
	Dimensions      int       `json:"dimensions"`
	Metric          string    `json:"metric"`
	Normalization   string    `json:"normalization"`
	DocumentVersion int       `json:"document_version"`
	QueryVersion    int       `json:"query_version"`
}

type Review struct {
	ID                      uuid.UUID         `json:"id"`
	PairingID               uuid.UUID         `json:"pairing_id"`
	Choice                  string            `json:"choice"`
	Actor                   Actor             `json:"actor"`
	Source                  Identity          `json:"source"`
	Destination             Identity          `json:"destination"`
	Inventory               Inventory         `json:"inventory"`
	DestinationName         string            `json:"destination_name"`
	DestinationFingerprint  string            `json:"destination_fingerprint"`
	DestinationSearch       SearchImpact      `json:"destination_search"`
	DestinationStagingBytes int64             `json:"destination_staging_bytes"`
	Mappings                []ProviderMapping `json:"mappings"`
	Findings                []Finding         `json:"findings"`
	Status                  string            `json:"status"`
	ScopeFingerprint        string            `json:"scope_fingerprint"`
	Version                 string            `json:"version"`
	ExpiresAt               time.Time         `json:"expires_at"`
}

type Confirmation struct {
	ReviewID              uuid.UUID `json:"review_id"`
	Version               string    `json:"version"`
	OperationID           uuid.UUID `json:"operation_id"`
	CompatibilityAccepted bool      `json:"compatibility_accepted"`
	ScopeAccepted         bool      `json:"scope_accepted"`
	Warnings              []string  `json:"warnings"`
}

type Job struct {
	ID                        uuid.UUID      `json:"id"`
	PairingID                 uuid.UUID      `json:"pairing_id"`
	Direction                 string         `json:"direction"`
	Review                    Review         `json:"review"`
	Actor                     Actor          `json:"actor"`
	Phase                     Phase          `json:"phase"`
	ResumePhase               Phase          `json:"resume_phase,omitempty"`
	Manifest                  *Manifest      `json:"manifest,omitempty"`
	VerifiedParts             int            `json:"verified_parts"`
	VerifiedBytes             int64          `json:"verified_bytes"`
	ProgressVersion           int64          `json:"progress_version"`
	PeerStepCompleted         bool           `json:"peer_step_completed,omitempty"`
	Attempts                  int            `json:"attempts"`
	NextAttemptAt             *time.Time     `json:"next_attempt_at,omitempty"`
	ExpiresAt                 time.Time      `json:"expires_at"`
	LeaseOwner                string         `json:"-"`
	LeaseGeneration           int64          `json:"-"`
	LeaseUntil                *time.Time     `json:"-"`
	LastReason                string         `json:"last_reason,omitempty"`
	RebuildApproved           string         `json:"rebuild_approved,omitempty"`
	RebuildReview             *RebuildReview `json:"rebuild_review,omitempty"`
	SearchPlanned             bool           `json:"search_planned"`
	SearchContractFingerprint string         `json:"search_contract_fingerprint"`
	StagingReservation        int64          `json:"staging_reservation"`
	SearchFingerprint         string         `json:"search_fingerprint"`
	Activated                 bool           `json:"activated"`
	PreparedReceipt           string         `json:"-"`
	Decision                  string         `json:"-"`
	CreatedAt                 time.Time      `json:"created_at"`
	UpdatedAt                 time.Time      `json:"updated_at"`
}

type RebuildReview struct {
	ID                        uuid.UUID      `json:"id"`
	Version                   string         `json:"version"`
	Contract                  SearchContract `json:"contract"`
	ProviderFingerprint       string         `json:"provider_fingerprint"`
	SharedDocuments           int64          `json:"shared_documents"`
	PrivateDocuments          int64          `json:"private_documents"`
	TopicDocuments            int64          `json:"topic_documents"`
	InputBytes                int64          `json:"input_bytes"`
	InputTokens               int64          `json:"input_tokens"`
	TokenEstimateMethod       string         `json:"token_estimate_method"`
	EstimatedCost             *float64       `json:"estimated_cost"`
	CostCurrency              string         `json:"cost_currency"`
	Disclosure                string         `json:"disclosure"`
	UnpricedReason            string         `json:"unpriced_reason"`
	UnknownBatches            int            `json:"unknown_batches"`
	CompletedResultsToRebuild int64          `json:"completed_results_to_rebuild"`
	ContractChanged           bool           `json:"contract_changed"`
}

type Manifest struct {
	SnapshotID    uuid.UUID        `json:"snapshot_id"`
	TeamID        uuid.UUID        `json:"team_id"`
	ReviewVersion string           `json:"review_version"`
	Fingerprint   string           `json:"fingerprint"`
	Schema        string           `json:"schema"`
	Rows          int64            `json:"rows"`
	Bytes         int64            `json:"bytes"`
	Parts         []PartDescriptor `json:"parts"`
}

type PartDescriptor struct {
	Ordinal int    `json:"ordinal"`
	Bytes   int    `json:"bytes"`
	Digest  string `json:"digest"`
}

type Part struct {
	SnapshotID uuid.UUID  `json:"snapshot_id"`
	Ordinal    int        `json:"ordinal"`
	Digest     string     `json:"digest"`
	Data       []byte     `json:"data"`
	Spans      []PartSpan `json:"spans"`
}

type PartSpan struct {
	Section           int       `json:"section"`
	CopyID            string    `json:"copy_id"`
	SpaceID           uuid.UUID `json:"space_id"`
	OwnerMembershipID uuid.UUID `json:"owner_membership_id"`
	Generation        int64     `json:"generation"`
	Offset            int       `json:"offset"`
	Bytes             int       `json:"bytes"`
	RowOffset         int64     `json:"row_offset"`
	RowBytes          int64     `json:"row_bytes"`
}

type Message struct {
	Protocol      string          `json:"protocol"`
	Method        string          `json:"method"`
	Route         string          `json:"route"`
	From          uuid.UUID       `json:"from"`
	To            uuid.UUID       `json:"to"`
	PairingID     uuid.UUID       `json:"pairing_id"`
	JobID         uuid.UUID       `json:"job_id,omitempty"`
	OperationID   uuid.UUID       `json:"operation_id"`
	Nonce         uuid.UUID       `json:"nonce"`
	Purpose       string          `json:"purpose"`
	Phase         Phase           `json:"phase,omitempty"`
	ReviewVersion string          `json:"review_version,omitempty"`
	Schema        string          `json:"schema,omitempty"`
	Selection     string          `json:"selection,omitempty"`
	SnapshotID    uuid.UUID       `json:"snapshot_id,omitempty"`
	PartOrdinal   int             `json:"part_ordinal"`
	Rows          int64           `json:"rows"`
	RequestDigest string          `json:"request_digest,omitempty"`
	PayloadDigest string          `json:"payload_digest"`
	Payload       json.RawMessage `json:"payload"`
	IssuedAt      time.Time       `json:"issued_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
}

type WireRequest struct {
	PairingID uuid.UUID `json:"pairing_id"`
	Envelope  string    `json:"envelope"`
}

type WireReply struct {
	Source   Identity `json:"source"`
	Envelope string   `json:"envelope"`
}

type PeerStatus struct {
	Job             Job    `json:"job"`
	Decision        string `json:"decision,omitempty"`
	PreparedReceipt string `json:"prepared_receipt,omitempty"`
}

type Selection struct {
	Choice          string `json:"choice"`
	DestinationName string `json:"destination_name"`
}

type Comparison struct {
	Section     int                  `json:"section"`
	Cursor      string               `json:"cursor"`
	Fingerprint string               `json:"fingerprint"`
	Tags        []string             `json:"tags"`
	NextCursor  string               `json:"next_cursor"`
	Identities  []IdentityComparison `json:"identities,omitempty"`
	Groups      []GroupComparison    `json:"groups,omitempty"`
	Context     string               `json:"context,omitempty"`
}

type GroupComparison struct {
	ProviderID      uuid.UUID `json:"provider_id"`
	ProviderBinding string    `json:"provider_binding"`
	GroupTag        string    `json:"group_tag"`
}

type ComparisonCheckpoint struct {
	Cursor   string    `json:"cursor"`
	Complete bool      `json:"complete"`
	Findings []Finding `json:"findings"`
	Context  string    `json:"context"`
}

type IdentityComparison struct {
	IdentityTag        string    `json:"identity_tag"`
	SubjectTag         string    `json:"subject_tag"`
	ExternalTag        string    `json:"external_tag"`
	ProviderID         uuid.UUID `json:"provider_id"`
	ProviderBinding    string    `json:"provider_binding"`
	IncomingMembership bool      `json:"incoming_membership"`
}

type HostCheck struct {
	Identity Identity  `json:"identity"`
	Protocol string    `json:"protocol"`
	Schema   string    `json:"schema"`
	Choices  []Choice  `json:"choices"`
	Findings []Finding `json:"findings"`
}

type ReadyReceipt struct {
	Protocol            string    `json:"protocol"`
	JobID               uuid.UUID `json:"job_id"`
	SourceID            uuid.UUID `json:"source_id"`
	DestinationID       uuid.UUID `json:"destination_id"`
	TeamID              uuid.UUID `json:"team_id"`
	ReviewVersion       string    `json:"review_version"`
	SnapshotID          uuid.UUID `json:"snapshot_id"`
	ManifestDigest      string    `json:"manifest_digest"`
	PreparedFingerprint string    `json:"prepared_fingerprint"`
	Decision            string    `json:"decision"`
}

type HistoryEntry struct {
	SourceEventID          uuid.UUID  `json:"source_event_id"`
	TeamID                 uuid.UUID  `json:"team_id"`
	OccurredAt             time.Time  `json:"occurred_at"`
	Operation              string     `json:"operation"`
	EntityType             string     `json:"entity_type"`
	EntityID               string     `json:"entity_id,omitempty"`
	ActorID                *uuid.UUID `json:"actor_id,omitempty"`
	MemorySpaceID          *uuid.UUID `json:"memory_space_id,omitempty"`
	EntityReferenceOmitted bool       `json:"entity_reference_omitted"`
}

type Repository interface {
	Identity(context.Context) (*PrivateIdentity, error)
	CreatePairing(context.Context, Pairing) error
	ApprovePairing(context.Context, Pairing, []uuid.UUID) error
	GetPairing(context.Context, uuid.UUID) (*Pairing, error)
	RevokePairing(context.Context, Actor, uuid.UUID) error
	PinSource(context.Context, uuid.UUID, Actor, Identity) error
	ResolveChoice(context.Context, uuid.UUID, string) (uuid.UUID, error)
	Schema(context.Context) (string, error)
	InspectSource(context.Context, uuid.UUID, string) (*Inventory, error)
	InspectDestination(context.Context, Inventory, string, string) (string, []ProviderMapping, []Finding, error)
	DestinationSearch(context.Context, Inventory) (SearchImpact, error)
	CompareSource(context.Context, uuid.UUID, string, Comparison) (*Comparison, error)
	CompareDestination(context.Context, string, Comparison) ([]Finding, error)
	ComparisonProgress(context.Context, uuid.UUID, string, string, int) (*ComparisonCheckpoint, error)
	ReviewComparisons(context.Context, uuid.UUID, string, string) ([]Finding, error)
	SaveReview(context.Context, Review) error
	GetReview(context.Context, uuid.UUID) (*Review, error)
	Confirm(context.Context, Actor, Review, Confirmation) (*Job, error)
	ConfirmationReceipt(context.Context, Actor, Confirmation) (*Job, error)
	ReceiveConfirmation(context.Context, Pairing, Job) (*Job, error)
	GetJob(context.Context, uuid.UUID) (*Job, error)
	ListJobs(context.Context, int, int) ([]Job, error)
	History(context.Context, uuid.UUID, int, int) ([]HistoryEntry, error)
	AcceptNonce(context.Context, uuid.UUID, uuid.UUID, time.Time) error
	ApprovePause(context.Context, Actor, uuid.UUID, string) (*Job, error)
	BuildSnapshotBatch(context.Context, Job) error
	ReadPart(context.Context, uuid.UUID, uuid.UUID, int) (*Part, error)
	Claim(context.Context, string, time.Duration) (*Job, error)
	RenewLease(context.Context, Job, time.Duration) error
	SavePart(context.Context, Job, Manifest, Part) error
	SavePeerState(context.Context, Job, Job) error
	CheckpointPeerStep(context.Context, Job) error
	CheckDestination(context.Context, Job) error
	ValidateStaging(context.Context, Job) error
	ApproveRebuild(context.Context, Actor, uuid.UUID, string) (*Job, error)
	RefreshRebuildReview(context.Context, Actor, uuid.UUID) (*Job, error)
	PrepareDestination(context.Context, Job) (string, error)
	FinishRebuild(context.Context, Job) error
	SavePrepared(context.Context, Job, string) error
	ReceivePrepared(context.Context, uuid.UUID, string) error
	Release(context.Context, Actor, uuid.UUID, string, string) (*Job, error)
	Activate(context.Context, Job, string) error
	Acknowledge(context.Context, uuid.UUID, string) error
	Cancel(context.Context, Actor, uuid.UUID, string) (*Job, error)
	Resume(context.Context, Actor, uuid.UUID) (*Job, error)
	Renew(context.Context, Actor, uuid.UUID) (*Job, error)
	FinishAttempt(context.Context, Job, *time.Time, string, bool) error
}

type Peer interface {
	Exchange(context.Context, string, WireRequest) (*WireReply, time.Duration, error)
}

type Authority interface {
	CheckControlAuthority(context.Context, Actor) error
}

type Rebuilder interface {
	RebuildBatch(context.Context, Job) (bool, error)
}

type PeerFailure struct {
	Status     int
	Reason     string
	Transient  bool
	RetryAfter time.Duration
	Waiting    bool
}

func (e *PeerFailure) Error() string { return "transfer peer request failed: " + e.Reason }
func (e *PeerFailure) Unwrap() error { return ErrPeerUnavailable }
