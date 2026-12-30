package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

const topicEnabled = "enabled"

func (m Manifest) TopicProbes() bool { return m.TopicBaseline && m.Condition == "probes" }

func (m Manifest) validTopicArm() bool {
	if m.HeadingPolicy != knowledge.HeadingPolicy || m.Operation != "run" || m.SeedBuildID != "" || m.Mode != "live" || m.Phase != "answers" || m.ScoringSet != scoringQuick ||
		m.ReaderMode != readerSingle || m.DecisionProvider != "configured" || !m.MultiHopEnabled() || m.AnswerWorkers != 4 ||
		m.Condition != os.Getenv("EVAL_TOPIC_ARM") || m.Dataset != os.Getenv("EVAL_DATASET") || m.SourceRevision != os.Getenv("EVAL_SOURCE_REVISION") ||
		m.Image != os.Getenv("EVAL_IMAGE") || m.SeedImage != os.Getenv("EVAL_SEED_IMAGE") || os.Getenv("GITHUB_JOB") != "datasets" {
		return false
	}
	if m.TopicProbes() {
		return m.Dataset == "topic_probes" && m.SeedImage == "" && m.QuestionIDs == nil && m.PlannedRosterSHA256 == ""
	}
	return (m.Condition == scoringCondition || m.Condition == topicEnabled) && m.Dataset != "topic_probes" && len(m.QuestionIDs) == 100 && digestPattern.MatchString(m.PlannedRosterSHA256)
}

type InitialSources struct {
	Recall5  float64 `json:"recall_at_5"`
	Recall10 float64 `json:"recall_at_10"`
	All      bool    `json:"all_support_at_10"`
}

// Only this numeric projection goes to the comparison artifact. In particular,
// maintenance commands, team IDs and the correlation index stay private.
type TopicReport struct {
	Version       int                    `json:"version"`
	Mapping       string                 `json:"mapping_sha256,omitempty"`
	Search        string                 `json:"search_sha256,omitempty"`
	Frozen        string                 `json:"derived_sha256,omitempty"`
	Decisions     domain.DecisionTasks   `json:"decisions"`
	Revision      string                 `json:"decision_revision_sha256"`
	Policy        string                 `json:"policy_sha256,omitempty"`
	Concurrency   int                    `json:"maintenance_concurrency,omitempty"`
	State         TopicState             `json:"state"`
	Phases        map[string]*TopicPhase `json:"phases"`
	Probes        *ProbeResults          `json:"probes,omitempty"`
	observeRepair func() error
	batches       map[string]*topicBatch
	calls         map[string]string
}
type TopicState struct {
	Enabled     bool                           `json:"enabled"`
	Paused      bool                           `json:"paused"`
	Discovery   bool                           `json:"discovery_complete"`
	Coverage    bool                           `json:"coverage_complete"`
	Counts      topic.MaintenanceCounts        `json:"counts"`
	Work        topic.WorkCounts               `json:"work"`
	Communities topic.CommunityPlacementCounts `json:"communities"`
	Equivalence topic.EquivalenceCounts        `json:"equivalence"`
	Active      int                            `json:"active"`
	Usage       topic.MaintenanceUsage         `json:"usage"`
}
type TopicPhase struct {
	WallMS    float64                `json:"wall_ms"`
	Items     int64                  `json:"items"`
	PerSecond *float64               `json:"items_per_second"`
	Settled   bool                   `json:"settled"`
	Stages    map[string]*TopicUsage `json:"stages"`
}

func newTopicReport(m Manifest) *TopicReport {
	t := &TopicReport{Version: 1, Phases: map[string]*TopicPhase{}, batches: map[string]*topicBatch{}, calls: map[string]string{}}
	if m.TopicProbes() {
		t.Probes = &ProbeResults{Searches: map[string]ProbeSearch{}}
	}
	return t
}
func (t *TopicReport) phase(name string) *TopicPhase {
	if t.Phases[name] == nil {
		t.Phases[name] = &TopicPhase{Stages: map[string]*TopicUsage{}}
	}
	return t.Phases[name]
}
func (p *TopicPhase) measure(ms float64, items int64) {
	p.WallMS = ms
	p.Items = items
	if ms > 0 {
		p.PerSecond = new(float64(items) * 1000 / ms)
	}
}
func (t *TopicReport) recordStatus(s topic.MaintenanceStatus) {
	t.State = TopicState{s.Enabled, s.Paused, s.DiscoveryComplete, s.CoverageComplete, s.Counts, s.Work, s.Communities, s.Equivalence, s.ActiveWork, s.Usage}
}
func (n *Native) topicDecisions(ctx context.Context, t *TopicReport) error {
	var cfg domain.DecisionConfigSettings
	if err := n.Control(ctx, http.MethodGet, "/config/decisions", nil, &cfg); err != nil {
		return err
	}
	d := cfg.Effective
	if d.Stale || d.ConfigurationError != "" || !d.Provider.Configured || d.Revision == "" {
		return errors.New("unverified Decision configuration")
	}
	raw, err := json.Marshal([]any{d.Revision, d.Provider, d.Effective})
	if err != nil {
		return err
	}
	digest := bytesHash(raw)
	if t.Revision != "" && t.Revision != digest {
		return errors.New("decision settings changed")
	}
	t.Revision, t.Decisions = digest, d.Effective
	return nil
}

func (n *Native) configureTopics(ctx context.Context, m Manifest, enabled bool) error {
	items := []map[string]string{}
	for key, value := range map[string]string{
		domain.AppConfigTopicMaintenanceEnabled:     strconv.FormatBool(enabled),
		domain.AppConfigTopicMaintenanceConcurrency: "4", domain.AppConfigTopicMaintenanceTeamConcurrency: "4",
		domain.AppConfigTopicMaintenanceModel: m.Model, domain.AppConfigTopicMaintenanceContextWindow: strconv.Itoa(m.ContextWindowTokens),
	} {
		items = append(items, map[string]string{"key": key, "value": value})
	}
	if err := n.Control(ctx, http.MethodPatch, "/config/topic-maintenance", map[string]any{"items": items}, nil); err != nil {
		return err
	}
	var s topic.MaintenanceStatus
	if err := n.maintenanceControl(ctx, http.MethodGet, "status", nil, &s); err != nil {
		return err
	}
	if !s.Paused || s.Enabled != enabled || s.ConfigurationError != "" || s.ActiveWork != 0 {
		return errors.New("unexpected Topic configuration during pause")
	}
	return nil
}

func settled(s topic.MaintenanceStatus) bool {
	c := s.Counts
	return s.Enabled && s.ConfigurationError == "" && s.DiscoveryComplete && s.CoverageComplete && c.Eligible > 0 &&
		c.Eligible == c.Organized+c.Uncategorized && c.Pending+c.Failed+c.Ambiguous == 0 &&
		s.Work.Complete() && s.Work.Delayed == 0 && s.Equivalence.Pending+s.Equivalence.Failed+s.Communities.Pending+s.Communities.Failed == 0 &&
		s.ActiveWork == 0 && s.Usage.UnreconciledAttempts == 0
}

func (n *Native) organize(ctx context.Context, m Manifest, t *TopicReport, phase string) error {
	if n.legacyMaintenance {
		return errors.New("topic measurement requires current maintenance schema")
	}
	if err := n.configureTopics(ctx, m, true); err != nil {
		return err
	}
	if err := n.resumeAndSettle(ctx, m, t, phase); err != nil {
		return err
	}
	return n.Pause(ctx)
}

func (n *Native) resumeAndSettle(ctx context.Context, m Manifest, t *TopicReport, phase string) (err error) {
	p := t.phase(phase)
	start := time.Now()
	if err = n.maintenanceControl(ctx, http.MethodPost, "resume", map[string]string{"operation_key": uuid.NewString()}, nil); err != nil {
		return err
	}
	defer func() {
		// On deadline keep the last verified observation. A partial ledger cannot certify settlement.
		snapshot, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		err = errors.Join(err, n.readBatches(snapshot, t, phase))
		p.measure(elapsedMS(start), p.Items)
		p.Settled = err == nil
	}()
	var last time.Time
	for {
		var s topic.MaintenanceStatus
		if err = n.maintenanceControl(ctx, http.MethodGet, "status", nil, &s); err != nil {
			return err
		}
		t.recordStatus(s)
		if !s.Enabled || s.Paused || s.ConfigurationError != "" {
			return errors.New("topic scheduler unavailable")
		}
		if s.Window != nil {
			if err = nativeTopicMaintenancePolicy(s, m, n.Scope.TeamID); err != nil {
				return err
			}
			if err = t.checkPolicy(s); err != nil {
				return err
			}
			if t.observeRepair != nil {
				if err = t.observeRepair(); err != nil {
					return err
				}
			}
			if settled(s) {
				return nil
			}
		}
		if time.Since(last) >= time.Minute {
			last = time.Now()
			p.measure(elapsedMS(start), s.Counts.Organized+s.Counts.Uncategorized)
			if err = writeScoreFile(filepath.Join(m.OutputDir, "progress.json"), map[string]any{"run_id": m.RunID, "phase": phase, "elapsed_ms": p.WallMS, "state": t.State}); err != nil {
				return err
			}
			if err = n.Client.Capture.EmitContext(ctx, "topic_progress", map[string]any{"phase": phase, "team_id": n.Scope.TeamID, "profile_id": n.Scope.OwnerID, "state": t.State, "elapsed_ms": p.WallMS}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (t *TopicReport) checkPolicy(s topic.MaintenanceStatus) error {
	raw, err := json.Marshal(s.Window.Policy)
	if err != nil {
		return err
	}
	hash := bytesHash(raw)
	if t.Policy != "" && t.Policy != hash {
		return errors.New("topic maintenance policy changed")
	}
	t.Policy, t.Concurrency = hash, s.Window.Policy.MaxConcurrency
	return nil
}

// VerifySeed still guards both restores. Only this post-admission boundary
// permits organization, never a change to the published Evidence or search.
func (n *Native) frozenTopics(ctx context.Context, m Manifest, corpus []CorpusItem, t *TopicReport) (NativeObservation, error) {
	_, _, _, o, err := verifySeedContent(ctx, m, corpus, n.Client, n)
	if err != nil {
		return o, err
	}
	s := o.TopicMaintenance
	if !settled(s) || !s.Paused || o.ActiveBatches != 0 || o.ActivePreparations != 0 || o.Unreconciled != 0 || o.ForeignWork != 0 || o.ForeignSources != 0 {
		return o, errors.New("topic maintenance is not settled and drained")
	}
	if err = nativeTopicMaintenancePolicy(s, m, n.Scope.TeamID); err != nil {
		return o, err
	}
	if err = t.checkPolicy(s); err != nil {
		return o, err
	}
	if err = n.topicDecisions(ctx, t); err != nil {
		return o, err
	}
	search := o.Search
	if search.Contract == nil || search.Contract.Model != m.EmbeddingModel || search.Contract.Dimensions != m.EmbeddingDimensions || search.Status != "converged" || search.Expected != search.Current || search.Drifted != 0 {
		return o, errors.New("search drift during Topic measurement")
	}
	tx, err := n.systemTx(ctx)
	if err != nil {
		return o, err
	}
	defer tx.Rollback()
	var hash string
	err = tx.QueryRowContext(ctx, `WITH rows AS (
 SELECT 'topic' k,to_jsonb(t)::text v FROM topics t WHERE (team_id,shared_space_id,space_generation)=($1::uuid,$2::uuid,$3::bigint)
 UNION ALL SELECT 'membership',to_jsonb(m)::text FROM topic_memberships m WHERE (team_id,shared_space_id,space_generation)=($1,$2,$3)
 UNION ALL SELECT 'equivalence',to_jsonb(e)::text FROM evidence_equivalences e WHERE (team_id,shared_space_id,space_generation)=($1,$2,$3)
 UNION ALL SELECT 'vector',encode(sha256(convert_to(to_jsonb(v)::text,'UTF8')),'hex') FROM topic_embeddings v WHERE (team_id,shared_space_id,space_generation)=($1,$2,$3)
 ) SELECT encode(sha256(convert_to(coalesce(string_agg(k||v,'' ORDER BY k,v),''),'UTF8')),'hex') FROM rows`, n.Scope.TeamID, n.Scope.SpaceID, n.Scope.Generation).Scan(&hash)
	if err != nil {
		return o, err
	}
	before := t.State
	t.recordStatus(s)
	if t.Frozen != "" && (t.Frozen != hash || before != t.State) {
		return o, errors.New("topic state changed during scoring")
	}
	t.Frozen = hash
	return o, nil
}
