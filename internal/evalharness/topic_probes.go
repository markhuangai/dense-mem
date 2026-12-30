package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"

	judged "github.com/markhuangai/dense-mem/internal/testfixture/evaluation"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

const probeAlias = "atlasvault"

type ProbeResults struct {
	Searches    map[string]ProbeSearch `json:"searches"`
	Remember    ClientLatency          `json:"remember"`
	Recall      ClientLatency          `json:"recall"`
	Reused      bool                   `json:"semantic_reuse_verified"`
	Idle        bool                   `json:"idle_verified"`
	Repair      bool                   `json:"repair_verified"`
	Unrelated   bool                   `json:"unrelated_verified"`
	StaleMS     *float64               `json:"stale_upper_ms"`
	PauseMS     float64                `json:"paused_ms"`
	LastStaleMS float64                `json:"last_stale_ms"`
}
type ProbeSearch struct {
	Available           bool `json:"available"`
	Degraded            bool `json:"degraded"`
	Hits                int  `json:"hits"`
	DirectMemberVisible bool `json:"member_visible"`
	AliasRoute          bool `json:"alias_route"`
	Repeated            *int `json:"repeated_slots"`
}

type probeWorkload struct {
	*Native
	report             *TopicReport
	test               judged.OrganizationCase
	ids                map[string]string
	target, definition string
	private            Scope
}

func (n *Native) RunTopicProbes(ctx context.Context, m Manifest) (err error) {
	if !m.TopicProbes() || n == nil || n.Client == nil || n.Client.Capture == nil || n.DB == nil || n.StopRuntime == nil || n.RuntimeLogs == nil {
		return errors.New("verified Topic probe runtime required")
	}
	start := time.Now()
	r := NewReport(m, 0, 0)
	r.Topics = newTopicReport(m)
	c := n.Client.Capture
	c.Topics = r.Topics
	work, stop := context.WithCancel(ctx)
	defer stop()
	c.BeginCapture(stop)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(work), 2*time.Minute)
		defer cancel()
		if time.Now().Before(m.ModelDeadline) {
			err = errors.Join(err, n.Pause(shutdown))
		}
		stopped := n.StopRuntime(shutdown, !time.Now().Before(m.ModelDeadline))
		err = errors.Join(err, stopped)
		preserve, done := context.WithTimeout(context.WithoutCancel(work), 20*time.Minute)
		defer done()
		if stopped == nil {
			c.setPhase("log capture")
			if logErr := n.RuntimeLogs(preserve); logErr != nil {
				c.recordFailure(CaptureFailure{Phase: "log capture", Kind: "runtime_logs", Reason: "runtime_log_collection_failed"})
				err = errors.Join(err, logErr)
			}
		}
		err = errors.Join(err, c.DrainCapture(preserve, n.Scope, nil, r, err == nil))
		r.CaptureFailure = c.FirstFailure()
		r.CaptureComplete = stopped == nil && r.CaptureFailure == nil && err == nil
		r.Topics.finish(&r)
		r.ElapsedMS = elapsedMS(start)
		r.Complete = err == nil && r.ModelVerified && r.CaptureComplete && r.Topics.probesVerified()
		if !r.Complete {
			r.Failure = "Topic probes incomplete"
			err = errors.Join(err, errors.New(r.Failure))
		}
		err = errors.Join(err, writeScoreFile(filepath.Join(m.OutputDir, "scores.json"), r))
	}()
	if err = n.Pause(work); err != nil {
		return err
	}
	if err = n.configureTopics(work, m, false); err != nil {
		return err
	}
	var team struct{ ID string }
	if err = n.Control(work, http.MethodPost, "/teams", map[string]string{"name": "topic-measurement"}, &team); err != nil {
		return err
	}
	if _, err = uuid.Parse(team.ID); err != nil {
		return errors.New("invalid probe team")
	}
	n.Scope.TeamID = team.ID
	for _, role := range []string{"manager", "member"} {
		var response struct {
			Key        string `json:"api_key"`
			Credential struct{ ID string }
		}
		if err = n.Control(work, http.MethodPost, "/teams/"+team.ID+"/credentials", map[string]any{"name": "measurement-" + role, "role": role, "scopes": []string{"read", "write"}, "rate_limit": 300}, &response); err != nil {
			return err
		}
		if response.Key == "" || response.Credential.ID == "" {
			return errors.New("missing probe credential")
		}
		work = c.withProbeCredential(work, response.Key)
		if role == "manager" {
			n.Client.APIKey = response.Key
			n.Scope.CredentialID = response.Credential.ID
		} else {
			if err = n.ResolveScope(work); err != nil {
				return err
			}
			if _, err = n.Client.ensureContract(work); err != nil {
				return err
			}
			r.ServerSettings = n.serverSettings(work)
			if err = r.ServerSettings.verifySelection(m); err != nil {
				return err
			}
			if err = n.topicDecisions(work, r.Topics); err != nil {
				return err
			}
			initial, e := n.Snapshot(work)
			if e != nil {
				return e
			}
			if initial.EvidenceCount != 0 || initial.ForeignSources != 0 || initial.ForeignWork != 0 || len(initial.ProviderAttempts) != 0 || initial.TopicMaintenance.Enabled || !initial.TopicMaintenance.Paused {
				return errors.New("probe runtime is not empty and disabled")
			}
			peer := &HTTPClient{BaseURL: n.Client.BaseURL, APIKey: response.Key, Client: n.Client.Client, Capture: c}
			p := probeWorkload{Native: n, report: r.Topics, ids: map[string]string{}}
			if p.private, err = n.probePrivateScope(work, response.Credential.ID); err != nil {
				return err
			}
			if err = p.run(work, m, peer); err != nil {
				return err
			}
		}
	}
	if err = n.topicDecisions(work, r.Topics); err != nil {
		return err
	}
	if err = n.serverSettings(work).verifySelection(m); err != nil {
		return err
	}
	r.ModelVerified = work.Err() == nil && time.Now().Before(m.ModelDeadline)
	return work.Err()
}

func (t *TopicReport) probesVerified() bool {
	p := t.Probes
	if !p.Idle || !p.Repair || !p.Unrelated || !p.Reused || !p.Searches["enabled_alias"].AliasRoute || !p.Searches["enabled_direct"].DirectMemberVisible {
		return false
	}
	for stage, u := range t.phase("replay").Stages {
		if stage != "remember" && u.Requests > 0 {
			return false
		}
	}
	return t.phase("private").stage("foreground_assignment").Requests == 0
}

func (p *probeWorkload) run(ctx context.Context, m Manifest, peer *HTTPClient) error {
	for _, c := range judged.OntologyOrganizationCohort() {
		if c.ID == "paraphrases" {
			p.test = c
		}
	}
	if len(p.test.Sources) != 2 {
		return errors.New("missing judged probe sources")
	}
	for i, s := range p.test.Sources {
		part, err := p.write(ctx, p.Client, fmt.Sprintf("setup_%d", i), s.ID, s.Text, true)
		if err != nil {
			return err
		}
		p.ids[part.EvidenceID] = s.ID
		if i == 0 {
			p.target = part.EvidenceID
		}
	}
	if len(p.ids) != 2 {
		return errors.New("judged paraphrases did not retain separate identities")
	}
	def := topic.Definition{Key: "atlas-storage", Label: "Atlas PostgreSQL storage", Description: "Atlas uses PostgreSQL for durable data storage.", Aliases: []string{probeAlias}}
	id, err := p.define(ctx, "", 0, def)
	if err != nil {
		return err
	}
	p.definition = id
	before, err := p.Snapshot(ctx)
	if err != nil {
		return err
	}
	if err = p.searches(ctx, "off"); err != nil {
		return err
	}
	if err = p.configureTopics(ctx, m, true); err != nil {
		return err
	}
	if err = p.resumeAndSettle(ctx, m, p.report, "catch_up"); err != nil {
		return err
	}
	if err = p.emptyPass(ctx); err != nil {
		return err
	}
	if err = p.Pause(ctx); err != nil {
		return err
	}
	if err = p.searches(ctx, "enabled"); err != nil {
		return err
	}
	if err = p.repair(ctx, m); err != nil {
		return err
	}
	prior, _, err := p.members(ctx)
	if err != nil {
		return err
	}
	if _, err = p.define(ctx, "", 0, topic.Definition{Key: "marine-navigation", Label: "Marine navigation", Description: "Coastal tide tables and nautical charts."}); err != nil {
		return err
	}
	if err = p.resumeAndSettle(ctx, m, p.report, "unrelated"); err != nil {
		return err
	}
	if err = p.Pause(ctx); err != nil {
		return err
	}
	after, _, err := p.members(ctx)
	if err != nil {
		return err
	}
	p.report.Probes.Unrelated = prior == after
	frozen, err := p.Snapshot(ctx)
	if err != nil {
		return err
	}
	if before.CanonicalHash != frozen.CanonicalHash || !settled(frozen.TopicMaintenance) || !frozen.TopicMaintenance.Paused {
		return errors.New("probe corpus changed or incomplete")
	}
	p.report.recordStatus(frozen.TopicMaintenance)
	const content = "Orchid uses Redis to coordinate background jobs."
	first, err := p.write(ctx, p.Client, "new", "first", content, false)
	if err != nil {
		return err
	}
	replay, err := p.write(ctx, p.Client, "replay", "first", content, false)
	if err != nil {
		return err
	}
	if first != replay {
		return errors.New("probe replay changed receipt")
	}
	exact, err := p.write(ctx, p.Client, "same_text", "second", content, false)
	if err != nil {
		return err
	}
	if first.EvidenceID != exact.EvidenceID || first.OccurrenceID == exact.OccurrenceID || first.SourceItemID == exact.SourceItemID {
		return errors.New("new-key reuse lost occurrence identity")
	}
	similar, err := p.write(ctx, p.Client, "semantic", "semantic", "Background jobs for Orchid are coordinated using Redis.", false)
	if err != nil {
		return err
	}
	p.report.Probes.Reused = similar.EvidenceID == first.EvidenceID && similar.OccurrenceID != first.OccurrenceID && similar.OccurrenceID != exact.OccurrenceID
	private, err := p.write(ctx, peer, "private", "private", content, false)
	if err != nil {
		return err
	}
	if private.EvidenceID == first.EvidenceID {
		return errors.New("private identity crossed scopes")
	}
	for _, check := range []struct {
		client  *HTTPClient
		name    string
		visible bool
	}{{peer, "private_owner", true}, {p.Client, "isolation", false}} {
		call, err := dispatchMemory(ctx, check.client, "recall_memory", map[string]any{"query": content, "limit": 10})
		p.observe(ctx, check.name, call, err)
		if err != nil {
			return err
		}
		if err = validateInitial(call); err != nil {
			return err
		}
		rows, _ := call.Result["results"].([]any)
		found := false
		for _, raw := range rows {
			hit, _ := raw.(map[string]any)
			equivalents, _ := hit["equivalent_evidence_ids"].([]any)
			if hit["evidence_id"] == private.EvidenceID || slices.Contains(equivalents, any(private.EvidenceID)) {
				found = true
			}
		}
		if found != check.visible {
			return errors.New("unexpected private Recall visibility")
		}
	}
	return nil
}

func (n *Native) probePrivateScope(ctx context.Context, credential string) (Scope, error) {
	tx, err := n.systemTx(ctx)
	if err != nil {
		return Scope{}, err
	}
	defer tx.Rollback()
	s := Scope{TeamID: n.Scope.TeamID, CredentialID: credential}
	err = tx.QueryRowContext(ctx, `SELECT a.legacy_owner_id::text,sp.id::text,sp.generation
 FROM credentials c JOIN team_memberships m USING(team_id,actor_identity_id)
 JOIN ownership_aliases a ON a.team_id=c.team_id AND a.canonical_identity_id=c.actor_identity_id AND a.credential_id=c.id
 JOIN memory_spaces sp ON sp.team_id=m.team_id AND sp.owner_membership_id=m.id
 WHERE c.team_id=$1::uuid AND c.id=$2::uuid AND sp.kind='private' AND sp.lifecycle_state='active'`, s.TeamID, credential).Scan(&s.OwnerID, &s.SpaceID, &s.Generation)
	return s, err
}

func (p *probeWorkload) write(ctx context.Context, c *HTTPClient, name, key, text string, force bool) (ImportedPartition, error) {
	space := "team_shared"
	if name == "private" {
		space = "private"
	}
	args := map[string]any{"target_space": space, "idempotency_key": "topics-v1-" + key, "evidence": []any{map[string]any{"source_type": "document", "content": text, "force_insert": force}}}
	call, err := dispatchMemory(ctx, c, "remember", args)
	p.observe(ctx, name, call, err)
	if err != nil {
		return ImportedPartition{}, err
	}
	mapping, err := c.importTerminalRememberResult(CorpusItem{Content: text, SourceDocID: key}, call.Result, newKnowledgeMapping())
	if err != nil {
		return ImportedPartition{}, err
	}
	if len(mapping.Partitions[key]) != 1 {
		return ImportedPartition{}, errors.New("probe requires one exact passage")
	}
	part := mapping.Partitions[key][0]
	tx, err := p.systemTx(ctx)
	if err != nil {
		return part, err
	}
	defer tx.Rollback()
	scope := p.Scope
	if space == "private" {
		scope = p.private
	}
	var exact bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM evidence_occurrences o JOIN remember_submitted_items s USING(team_id,ingest_id,space_id,space_generation)
 JOIN evidence_fragments f ON f.team_id=o.team_id AND f.fragment_id=o.canonical_fragment_id AND f.space_id=o.space_id AND f.space_generation=o.space_generation
 WHERE o.team_id=$1::uuid AND o.occurrence_id=$2::uuid AND o.canonical_fragment_id=$3::uuid AND s.source_item_id=$4::uuid
 AND o.content=$5 AND s.content=$5 AND o.space_id=$6::uuid AND o.space_generation=$7 AND o.owner_profile_id=$8::uuid
 AND s.owner_profile_id=$8 AND f.owner_profile_id=$8 AND ($9 OR f.content=$5))`, scope.TeamID, part.OccurrenceID, part.EvidenceID, part.SourceItemID, text, scope.SpaceID, scope.Generation, scope.OwnerID, name == "semantic").Scan(&exact)
	if err != nil {
		return part, err
	}
	if !exact {
		return part, errors.New("probe Evidence or occurrence changed")
	}
	return part, nil
}

func (p *probeWorkload) observe(ctx context.Context, name string, call MemoryCall, err error) {
	l := &p.report.Probes.Recall
	if call.Tool == "remember" {
		l = &p.report.Probes.Remember
	}
	phase := p.report.phase(name)
	phase.measure(call.ElapsedMS, 1)
	client := phase.stage(call.Tool)
	client.Logical++
	client.Requests++
	l.Count++
	if err != nil {
		client.Failures++
		l.Failures++
		plan := planScoringRetry(ctx, err, 1)
		if errors.Is(err, context.DeadlineExceeded) || plan.network == modelprovider.NetworkTimeout || plan.status == 408 || plan.status == 504 || plan.status == 524 {
			l.Timeouts++
			client.Timeouts++
		}
	} else {
		l.samples = append(l.samples, call.ElapsedMS)
	}
	if call.CorrelationID != "" {
		p.report.calls[opaqueReference(call.CorrelationID)] = name
	}
	if log := p.Client.Capture.Logger; log != nil {
		log.InfoContext(ctx, "topic_probe_call", "run_id", p.Client.Capture.RunID, "team_id", p.Scope.TeamID, "correlation_id", call.CorrelationID, "phase", name, "tool", call.Tool, "elapsed_ms", call.ElapsedMS, "failed", err != nil)
	}
	if call.Tool == "remember" {
		u := phase.stage("foreground_assignment")
		if name == "private" || name == "replay" || strings.HasPrefix(name, "setup_") {
			u.Skipped++
			if name == "replay" {
				for _, stage := range []string{"intake_partition", "intake_assessment", "embedding"} {
					phase.stage(stage).Skipped++
				}
			}
		} else {
			u.Logical++
		}
	}
}

func (p *probeWorkload) define(ctx context.Context, id string, version int64, def topic.Definition) (string, error) {
	body := topic.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Topic measurement fixture", Edits: []topic.ManagementEdit{{Kind: topic.Topic, Action: "define", RecordID: id, ExpectedVersion: version, Definition: &def}}}
	var out struct{ Data topic.PublicationResult }
	if err := p.Client.doJSON(ctx, "POST", p.Client.BaseURL+"/ui/api/topics/edits", p.Client.APIKey, body, &out); err != nil {
		return "", err
	}
	if len(out.Data.Records) != 1 || out.Data.Records[0].ID == "" {
		return "", errors.New("missing manager save receipt")
	}
	return out.Data.Records[0].ID, nil
}

func (p *probeWorkload) searches(ctx context.Context, phase string) error {
	for _, query := range []struct {
		name string
		args map[string]any
	}{
		{"ordinary", map[string]any{"query": "Which database does Atlas use?"}},
		{"alias", map[string]any{"query": probeAlias}},
		{"direct", map[string]any{"topic_ids": []string{p.definition}}},
		{"paraphrases", map[string]any{"query": "Atlas PostgreSQL storage"}},
	} {
		query.args["limit"] = 10
		name := phase + "_" + query.name
		call, err := dispatchMemory(ctx, p.Client, "recall_memory", query.args)
		if name == "off_direct" {
			var tool *StructuredToolError
			if !errors.As(err, &tool) || tool.Result["reason_code"] != "topic_unavailable" {
				return errors.New("expected unavailable off Topic filter")
			}
			p.report.Probes.Searches[name] = ProbeSearch{}
			if call.CorrelationID != "" {
				p.report.calls[opaqueReference(call.CorrelationID)] = name
			}
			continue
		}
		p.observe(ctx, name, call, err)
		if err != nil {
			return err
		}
		if err = validateInitial(call); err != nil {
			return err
		}
		rows, _ := call.Result["results"].([]any)
		degraded, _ := call.Result["degradations"].([]any)
		result := ProbeSearch{Available: true, Hits: len(rows), Degraded: len(degraded) > 0}
		var items []judged.OrganizationItem
		for _, raw := range rows {
			row, _ := raw.(map[string]any)
			ids := []string{stringValue(row["evidence_id"])}
			equivalents, _ := row["equivalent_evidence_ids"].([]any)
			for _, v := range equivalents {
				ids = append(ids, stringValue(v))
			}
			item := judged.OrganizationItem{ID: ids[0]}
			result.DirectMemberVisible = result.DirectMemberVisible || slices.Contains(ids, p.target)
			for _, id := range ids {
				if p.ids[id] == "" {
					return errors.New("probe result outside verified sources")
				}
				item.SourceIDs = append(item.SourceIDs, p.ids[id])
			}
			items = append(items, item)
		}
		if query.name == "paraphrases" {
			score, err := judged.ScoreOrganization(p.test, items)
			if err != nil {
				return err
			}
			result.Repeated = &score.RepeatedSlots
		}
		p.report.Probes.Searches[name] = result
	}
	return nil
}

func (t *TopicReport) ObserveRanking(correlation string, body []byte) {
	if t == nil || t.Probes == nil {
		return
	}
	name := t.calls[opaqueReference(correlation)]
	if !strings.HasSuffix(name, "_alias") {
		return
	}
	var packet struct {
		Query               string
		OrganizationEnabled bool
		Organization        []struct{ SourceID string }
	}
	if json.Unmarshal(body, &packet) == nil && packet.Query == probeAlias && packet.OrganizationEnabled && len(packet.Organization) > 0 {
		row := t.Probes.Searches[name]
		row.AliasRoute = true
		t.Probes.Searches[name] = row
	}
}

func (p *probeWorkload) emptyPass(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	phase := p.report.phase("idle")
	started := time.Now()
	defer func() { phase.measure(elapsedMS(started), 0) }()
	var requested topic.MaintenanceRun
	if err := p.maintenanceControl(ctx, http.MethodPost, "runs", map[string]any{"operation_key": uuid.NewString(), "max_batches": 1}, &requested); err != nil {
		return err
	}
	if requested.ID == "" {
		return errors.New("missing idle command receipt")
	}
	for {
		var page topic.MaintenanceRunPage
		if err := p.maintenanceControl(ctx, http.MethodGet, "runs?limit=50", nil, &page); err != nil {
			return err
		}
		for _, run := range page.Runs {
			if run.ID != requested.ID || run.Status == "pending" || run.Status == "running" {
				continue
			}
			var s topic.MaintenanceStatus
			if err := p.maintenanceControl(ctx, http.MethodGet, "status", nil, &s); err != nil {
				return err
			}
			if run.Status != "completed" || run.CompletedBatches != 0 || !settled(s) || s.Usage != p.report.State.Usage {
				return errors.New("settled pass performed unexpected work")
			}
			phase.Settled = true
			p.report.Probes.Idle = true
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// An accepted membership can remain readable after a material edit. Only
// its version and a new assignment outcome establish that repair occurred.
func (p *probeWorkload) members(ctx context.Context) (int64, bool, error) {
	tx, err := p.systemTx(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	var count int64
	var current bool
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM topic_assignment_outcomes WHERE team_id=$1::uuid AND shared_space_id=$2::uuid AND space_generation=$3 AND evidence_id=$4::uuid),
 EXISTS(SELECT FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE m.team_id=$1 AND m.shared_space_id=$2 AND m.space_generation=$3 AND m.evidence_id=$4 AND m.topic_id=$5::uuid AND NOT m.retired AND NOT t.retired AND m.topic_version>=t.material_definition_version)`, p.Scope.TeamID, p.Scope.SpaceID, p.Scope.Generation, p.target, p.definition).Scan(&count, &current)
	return count, current, err
}

func (p *probeWorkload) editMemberTopic(ctx context.Context) error {
	var view struct{ Data topic.RecordView }
	if err := p.Client.doJSON(ctx, "GET", p.Client.BaseURL+"/ui/api/topics/records/"+p.definition, p.Client.APIKey, nil, &view); err != nil {
		return err
	}
	if view.Data.ID != p.definition || view.Data.Definition == nil {
		return errors.New("probe Topic unavailable")
	}
	def := *view.Data.Definition
	def.Description = "Database software used by Atlas to persist records, including its PostgreSQL database."
	version := view.Data.EditVersion
	if version == 0 {
		version = view.Data.Version
	}
	if _, err := p.define(ctx, p.definition, version, def); err != nil {
		return err
	}
	return nil
}

func (p *probeWorkload) repair(ctx context.Context, m Manifest) error {
	before, current, err := p.members(ctx)
	if err != nil {
		return err
	}
	if !current {
		return errors.New("unverified probe membership before edit")
	}
	if err = p.editMemberTopic(ctx); err != nil {
		return err
	}
	start := time.Now()
	_, current, err = p.members(ctx)
	if err != nil {
		return err
	}
	if current {
		return errors.New("material edit did not invalidate the fixture assignment")
	}
	if err = p.searches(ctx, "immediate"); err != nil {
		return err
	}
	probe := p.report.Probes
	probe.PauseMS = elapsedMS(start)
	p.report.observeRepair = func() error {
		count, ready, e := p.members(ctx)
		if e != nil {
			return e
		}
		if ready && count > before {
			probe.StaleMS = new(elapsedMS(start))
			p.report.observeRepair = nil
		} else {
			probe.LastStaleMS = elapsedMS(start)
		}
		return nil
	}
	if err = p.resumeAndSettle(ctx, m, p.report, "repair"); err != nil {
		return err
	}
	p.report.observeRepair = nil
	if err = p.Pause(ctx); err != nil {
		return err
	}
	if err = p.searches(ctx, "repaired"); err != nil {
		return err
	}
	probe.Repair = probe.StaleMS != nil && probe.Searches["repaired_direct"].DirectMemberVisible
	return nil
}
