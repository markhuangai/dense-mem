package evalharness

import "time"

const maxImportWorkers = 100
const defaultAnswerWorkers = 4
const maxAnswerWorkers = 10
const scoringCondition = "off"

type CorpusItem struct {
	SourceDocID   string         `json:"source_doc_id"`
	Title         string         `json:"title,omitempty"`
	Content       string         `json:"content"`
	SourceDataset string         `json:"source_dataset,omitempty"`
	Labels        []string       `json:"labels,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

type Ref struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	SourceDocID string `json:"source_doc_id"`
}

type ImportedPartition struct {
	EvidenceID     string `json:"evidence_id"`
	OccurrenceID   string `json:"occurrence_id"`
	SourceItemID   string `json:"source_item_id"`
	PartitionIndex int    `json:"partition_index"`
	SpanStart      int    `json:"span_start"`
	SpanEnd        int    `json:"span_end"`
	ContentHash    string `json:"content_hash"`
}

type KnowledgeMapping struct {
	Partitions           map[string][]ImportedPartition `json:"partitions"`
	BySourceDocID        map[string]Ref                 `json:"by_source_doc_id"`
	BySourceDocIDAndType map[string]map[string][]Ref    `json:"by_source_doc_id_and_type"`
}

type Question struct {
	ID          string   `json:"id"`
	Query       string   `json:"query"`
	Answers     []string `json:"answers"`
	GoldSources []string `json:"gold_sources"`
}

// HostQuestion deliberately cannot carry gold labels into a conversation.
type HostQuestion struct {
	ID    string `json:"id"`
	Query string `json:"question"`
}

type Manifest struct {
	PreparedTopics       *TopicProof         `json:"prepared_topics,omitempty"`
	DecisionProvider     string              `json:"decision_provider,omitempty"`
	BoundSource          bool                `json:"bound_source,omitempty"`
	ExpectedHeadings     *HeadingMeasurement `json:"expected_headings,omitempty"`
	ScoringSet           string              `json:"scoring_set,omitempty"`
	QuestionIDs          []string            `json:"question_ids,omitempty"`
	PlannedRosterSHA256  string              `json:"-"` // Supplied independently by the workflow matrix.
	HeadingPolicy        string              `json:"heading_policy,omitempty"`
	MultiHop             *bool               `json:"multi_hop,omitempty"`
	ReaderMode           string              `json:"reader_mode,omitempty"`
	Phase                string              `json:"evaluation_phase,omitempty"`
	Pass                 string              `json:"retrieval_pass,omitempty"`
	PR                   string              `json:"pr_number,omitempty"`
	Version              int                 `json:"version"`
	RunID                string              `json:"run_id"`
	WorkflowRunID        string              `json:"workflow_run_id"`
	SeedBuildID          string              `json:"seed_build_id,omitempty"`
	IntakeProof          bool                `json:"intake_proof,omitempty"`
	ResumeScope          *Scope              `json:"resume_scope,omitempty"`
	SkipAISecurityReview bool                `json:"skip_ai_security_review,omitempty"`
	SourceRevision       string              `json:"source_revision"`
	Image                string              `json:"image"`
	RegistryHash         string              `json:"registry_sha256"`
	Dataset              string              `json:"dataset"`
	Mode                 string              `json:"mode"`
	Model                string              `json:"model"`
	EmbeddingModel       string              `json:"embedding_model"`
	EmbeddingDimensions  int                 `json:"embedding_dimensions"`
	ContextWindowTokens  int                 `json:"context_window_tokens"`
	ImportWorkers        int                 `json:"import_workers"`
	TopicWorkers         int                 `json:"topic_workers,omitempty"`
	AnswerWorkers        int                 `json:"answer_workers,omitempty"`
	Condition            string              `json:"condition,omitempty"`
	Operation            string              `json:"operation,omitempty"`
	SeedImage            string              `json:"seed_image,omitempty"`
	SeedDir              string              `json:"seed_dir,omitempty"`
	BaseRelease          string              `json:"base_release,omitempty"`
	Timings              map[string]float64  `json:"timings_ms,omitempty"`
	ModelDeadline        time.Time           `json:"model_deadline"`
	DataDir              string              `json:"data_dir"`
	OutputDir            string              `json:"output_dir"`
}

type Citation struct {
	EvidenceID string `json:"evidence_id"`
	Quote      string `json:"quote"`
}

type MemoryCall struct {
	Transport     []TransportAttempt `json:"-"`
	Attempts      int                `json:"-"`
	CorrelationID string             `json:"-"`
	Tool          string             `json:"tool"`
	Arguments     map[string]any     `json:"arguments"`
	Result        map[string]any     `json:"result"`
	ElapsedMS     float64            `json:"elapsed_ms"`
	Error         string             `json:"error,omitempty"`
}

type ProviderAttempt struct {
	CostUSD      *float64 `json:"reported_cost_usd,omitempty"`
	Cached       *int64   `json:"cached_tokens,omitempty"`
	Retry        bool     `json:"retry,omitempty"`
	Timeout      bool     `json:"timeout,omitempty"`
	Turn         int      `json:"turn,omitempty"`
	Regeneration int      `json:"regeneration,omitempty"`
	Number       int      `json:"number"`
	ElapsedMS    float64  `json:"elapsed_ms"`
	UsageState   string   `json:"usage_state"`
	Input        int      `json:"input_tokens"`
	Output       int      `json:"output_tokens"`
	Total        int      `json:"total_tokens"`
	Error        string   `json:"error,omitempty"`
}

type ReaderWaitTiming struct {
	HTTPUS    int64 `json:"reader_http_us"`
	QueueUS   int64 `json:"reader_queue_us"`
	BackoffUS int64 `json:"reader_backoff_us"`
	Attempts  int   `json:"reader_attempts"`
	Retries   int   `json:"reader_retries"`
	Timeouts  int   `json:"reader_timeouts"`
}

func (r *ReaderWaitTiming) observeHTTP(d time.Duration) {
	if r != nil {
		r.Attempts++
		r.HTTPUS += d.Microseconds()
	}
}

type CallTiming struct {
	Tool             string `json:"tool"`
	Successful       bool   `json:"successful"`
	ClientUS         int64  `json:"client_us"`
	ServerUS         int64  `json:"server_us"`
	SQLOnly          int64  `json:"sql_only_us"`
	ProviderOnly     int64  `json:"provider_only_us"`
	Overlap          int64  `json:"overlap_us"`
	Application      int64  `json:"application_us"`
	Queue            int64  `json:"queue_us"`
	Backoff          int64  `json:"backoff_us"`
	Residual         int64  `json:"residual_us"`
	Statements       int    `json:"statements"`
	ProviderAttempts int    `json:"provider_attempts"`
	Embedding        int64  `json:"embedding_http_us"`
	Assessment       int64  `json:"assessment_http_us"`
	Rerank           int64  `json:"rerank_http_us"`
	Fusion           int64  `json:"fusion_us"`
	Selection        int64  `json:"selection_us"`
	Merge            int64  `json:"space_merge_us"`
}

type HostResult struct {
	ReaderWait    ReaderWaitTiming  `json:"-"`
	ReaderVersion string            `json:"-"`
	ReaderDigest  string            `json:"-"`
	Policy        string            `json:"policy"`
	Answer        string            `json:"answer"`
	Citations     []Citation        `json:"citations"`
	Calls         []MemoryCall      `json:"calls"`
	Attempts      []ProviderAttempt `json:"attempts"`
	ElapsedMS     float64           `json:"elapsed_ms"`
	Error         string            `json:"error,omitempty"`
}

type Observation struct {
	QuestionID string       `json:"question_id"`
	Condition  string       `json:"condition"`
	Initial    MemoryCall   `json:"initial"`
	Hosts      []HostResult `json:"hosts"`
}

type CanonicalEvidence struct {
	SourceID string `json:"source_id"`
	Content  string `json:"content"`
}

type UsageTotals struct {
	Attempts    int   `json:"attempts"`
	Available   int   `json:"available"`
	Unavailable int   `json:"unavailable"`
	Partial     int   `json:"partial"`
	Input       int64 `json:"reported_input_tokens"`
	Output      int64 `json:"reported_output_tokens"`
	Total       int64 `json:"reported_total_tokens"`
}
