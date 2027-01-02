package evalharness

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"golang.org/x/sync/semaphore"
)

type completion struct {
	ImportedRows       int                    `json:"restored_rows"`
	CanonicalHash      string                 `json:"canonical_hash"`
	ElapsedMS          float64                `json:"elapsed_ms"`
	Failure            string                 `json:"failure"`
	NativeMeasurements []NativeObservation    `json:"native_measurements"`
	ServerUsage        map[string]UsageTotals `json:"server_usage"`
	Timings            map[string]float64     `json:"timings_ms"`
	ModelVerified      bool                   `json:"model_verified_before_cutoff"`
}

func Run(ctx context.Context, manifest Manifest, corpus []CorpusItem, questions []Question, client *HTTPClient, transport modelprovider.StructuredTransport, native *Native) (report Report, runErr error) {
	started := time.Now()
	report = NewReport(manifest, len(corpus), len(questions))
	if manifest.Phase == "answers" {
		runErr = report.AssignInitial(questions)
		if runErr != nil {
			return report, runErr
		}
	}
	if client == nil || client.Capture == nil || native == nil {
		return report, errors.New("runner dependencies are required")
	}
	if manifest.Condition != scoringCondition && !(manifest.PreparedTopics != nil && manifest.Condition == topicEnabled) {
		return report, errors.New("scoring requires a valid prepared Topic selection")
	}
	pilot := manifest.SeedImage == hotpotPilot.Seed
	if pilot && !hotpotPilot.accepts(manifest) {
		return report, errors.New("invalid HotpotQA pilot manifest")
	}
	manifest.AnswerWorkers = manifest.effectiveAnswerWorkers()
	if manifest.AnswerWorkers < defaultAnswerWorkers || manifest.AnswerWorkers > maxAnswerWorkers {
		return report, errors.New("answer_workers must be 4..10")
	}
	if err := os.MkdirAll(manifest.OutputDir, 0700); err != nil {
		return report, err
	}
	report.Timings = maps.Clone(manifest.Timings)
	if report.Timings == nil {
		report.Timings = map[string]float64{}
	}
	stage, timing, phaseStarted := "seed verification", "seed_verification", time.Now()
	if pilot {
		stage, timing = "loading trusted scoring inputs", "pilot_input_load"
	}
	work, stop := context.WithDeadline(ctx, manifest.ModelDeadline)
	defer stop()
	var scoringStarted time.Time
	client.Capture.BeginCapture(stop)
	var canonical map[string]CanonicalEvidence
	var checkpoint *scoreCheckpoint
	client.Capture.setPhase(stage)
	advance := func(next, key string) {
		report.Timings[timing] = elapsedMS(phaseStarted)
		stage, timing, phaseStarted = next, key, time.Now()
		client.Capture.setPhase(next)
		_ = client.Capture.EmitContext(work, "phase_started", map[string]any{"stage": stage, "condition": manifest.Condition, "answer_workers": manifest.AnswerWorkers})
	}
	var frozen *sql.Conn
	var baseline HeadingMeasurement
	defer func() {
		if frozen != nil {
			releaseHeadingLock(frozen)
		}
	}()
	var pausedAndDrained bool
	defer func() {
		report.Timings[timing] = elapsedMS(phaseStarted)
		logsComplete := true
		shutdownStarted := time.Now()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		interrupted := native.StopRuntime != nil && ctx.Err() != nil && time.Now().Before(manifest.ModelDeadline)
		if !interrupted && !pausedAndDrained && time.Now().Before(manifest.ModelDeadline) {
			if err := native.Pause(shutdown); err != nil {
				runErr = errors.Join(runErr, err)
			}
		}
		if native.StopRuntime != nil {
			cutoff := !time.Now().Before(manifest.ModelDeadline)
			if err := native.StopRuntime(shutdown, cutoff); err != nil {
				logsComplete = false
				if runErr == nil {
					stage = "runtime shutdown"
				}
				runErr = errors.Join(runErr, err)
			}
		}
		cancel()
		report.Timings["runtime_shutdown"] = elapsedMS(shutdownStarted)
		queue := client.Capture.queue
		preserve := queue.preservation(ctx)
		defer queue.cancelPreserve()
		captureStage := "log capture"
		client.Capture.setPhase(captureStage)
		if logsComplete && native.RuntimeLogs != nil {
			captureStarted := time.Now()
			if err := native.RuntimeLogs(preserve); err != nil {
				client.Capture.recordFailure(CaptureFailure{Phase: captureStage, Kind: "runtime_logs", Reason: "runtime_log_collection_failed"})
				logsComplete = false
				if runErr == nil {
					stage = "log capture"
				}
				runErr = errors.Join(runErr, fmt.Errorf("protected runtime capture: %w", err))
			}
			report.Timings["runtime_log_capture"] = elapsedMS(captureStarted)
		}
		if logsComplete {
			for _, score := range report.Scores {
				for _, call := range score.Followups {
					client.Capture.attachAttempts(call.Transport)
				}
			}
			report.InitialHops = client.Capture.initialHops()
			if report.Initial != nil {
				seen := map[string]bool{}
				for i, r := range report.Initial.Outcomes {
					client.Capture.attachAttempts(r.Transport)
					if r.Correlation == "" {
						continue
					}
					if seen[r.Correlation] {
						logsComplete = false
						runErr = errors.Join(runErr, errors.New("duplicate initial correlation"))
						break
					}
					seen[r.Correlation] = true
					if timing, ok := client.Capture.ServerTimings[r.Correlation]; ok && timing.Tool == "recall_memory" {
						timing.ClientUS = r.ElapsedNS / 1000
						report.Initial.Outcomes[i].Server = &timing
					}
				}
			}
			if manifest.HeadingPolicy != "" && manifest.MultiHopEnabled() && checkpoint != nil {
				if err := client.Capture.attachMembership(&report, checkpoint, questions); err != nil {
					logsComplete = false
					runErr = errors.Join(runErr, err)
					stage = "initial source membership"
				}
			}
			if report.ServerSettings != nil {
				report.ServerSettings.Expansion = client.Capture.ExpansionEnabled
			}
		}
		report.ServerUsage = native.ServerUsage
		if manifest.PreparedTopics != nil {
			report.NativeMeasurements = nil
		}
		if manifest.DecisionProvider == "absent" && (report.ServerUsage["recall_reranking"].Attempts != 0 || report.ServerUsage["recall_evidence_assessment"].Attempts != 0) {
			runErr = errors.Join(runErr, errors.New("unexpected Decision API traffic"))
		}
		if manifest.HeadingPolicy != "" && (report.ServerUsage["heading_assessment"].Attempts > 0 || report.ServerUsage["heading_embedding"].Attempts > 0) {
			if runErr == nil {
				stage = "unexpected heading generation"
			}
			runErr = errors.Join(runErr, errors.New("scoring performed historical heading work"))
		}
		report.RetrievalCounters = native.RetrievalCounters
		report.ElapsedMS = elapsedMS(started)
		if runErr != nil {
			report.Failure = stage + " incomplete"
			_ = client.Capture.EmitContext(preserve, "campaign_failed", map[string]any{"stage": stage, "error": client.Capture.protectError(preserve, runErr)})
			runErr = fmt.Errorf("%s: %w", report.Failure, runErr)
		}
		terminal := completion{ImportedRows: report.ImportedRows, CanonicalHash: report.Identity.CanonicalHash, ElapsedMS: report.ElapsedMS, Failure: report.Failure, NativeMeasurements: report.NativeMeasurements, ServerUsage: report.ServerUsage, Timings: report.Timings, ModelVerified: report.ModelVerified}
		if err := client.Capture.EmitContext(preserve, "finished", terminal); err != nil {
			runErr = errors.Join(runErr, err)
			report.Failure = "log capture incomplete"
		} else {
			report.CaptureComplete = logsComplete
		}
		flushStarted := time.Now()
		if err := client.Capture.DrainCapture(preserve, native.Scope, canonical, report, runErr == nil && report.CaptureComplete); err != nil {
			runErr = errors.Join(runErr, err)
			report.CaptureComplete = false
			report.Failure = "log capture incomplete"
		}
		report.Timings["scoring_capture_flush"] = elapsedMS(flushStarted)
		report.Timings["capture_queue_worker_ms"] = float64(queue.waitNS.Load()) / float64(time.Millisecond)
		report.Timings["capture_sink_ms"] = float64(queue.sinkNS.Load()) / float64(time.Millisecond)
		report.Timings["answer_http_worker_ms"] = float64(queue.httpNS.Load()) / float64(time.Millisecond)
		if finished := queue.scoringFinishedNS.Load(); finished != 0 && !scoringStarted.IsZero() {
			report.Timings["scoring_through_flush"] = float64(max(time.Unix(0, finished).Sub(scoringStarted), 0)) / float64(time.Millisecond)
		}
		report.CaptureFailure = client.Capture.FirstFailure()
		report.ElapsedMS = elapsedMS(started)
		if err := FinalizeReport(&report); err != nil {
			runErr = errors.Join(runErr, err)
		}
		if err := writeScoreFile(filepath.Join(manifest.OutputDir, "scores.json"), report); err != nil {
			runErr = errors.Join(runErr, err)
			report.Complete = false
			if report.Failure == "" {
				report.Failure = "score report publication incomplete"
			}
		}
		if logger := client.Capture.Logger; logger != nil {
			level := slog.LevelInfo
			if runErr != nil || !report.Complete {
				level = slog.LevelError
			}
			fields := []slog.Attr{
				slog.String("run_id", manifest.RunID), slog.String("dataset", manifest.Dataset),
				slog.String("reader_mode", report.Identity.ReaderMode),
				slog.Bool("interrupted_before_deadline", interrupted), slog.Time("model_deadline", manifest.ModelDeadline),
				slog.Int("completed_answers", report.CompletedAnswers), slog.Int("expected_answers", report.ExpectedAnswers),
				slog.Bool("model_verified_before_cutoff", report.ModelVerified), slog.Bool("capture_complete", report.CaptureComplete),
				slog.Bool("complete", report.Complete), slog.Any("timings_ms", report.Timings),
			}
			if report.Failure != "" {
				fields = append(fields, slog.String("failure", report.Failure))
			}
			if failure := report.CaptureFailure; failure != nil {
				fields = append(fields, slog.Group("capture_failure", "phase", failure.Phase, "kind", failure.Kind,
					"sequence", failure.Sequence, "reason", failure.Reason, "bytes", failure.Bytes,
					"check", failure.Check, "protection", failure.Protection, "source", failure.Source, "exchange_id", failure.ExchangeID))
			}
			logger.LogAttrs(context.WithoutCancel(ctx), level, "eval_dataset_outcome", fields...)
		}
	}()
	if err := client.Capture.emit(work, stage, "started", manifest); err != nil {
		return report, err
	}
	var seed SeedMetadata
	var mapping KnowledgeMapping
	var err error
	seedEvent := "seed_verified"
	if pilot {
		seedEvent = "trusted_pilot_loaded"
		seed, mapping, canonical, err = native.loadPilotInputs(work, manifest.SeedDir)
		// The startup session keeps the heading and search locks for this job.
		if err == nil {
			report.bindPilotProvenance(manifest, seed)
		}
	} else {
		var initial NativeObservation
		seed, mapping, canonical, initial, err = VerifySeed(work, manifest, corpus, client, native)
		if err == nil {
			report.Identity.CanonicalHash = initial.CanonicalHash
			initial.ProviderAttempts = nil
			report.NativeMeasurements = append(report.NativeMeasurements, initial)
		}
	}
	if err != nil {
		return report, err
	}
	report.ImportedRows = len(mapping.BySourceDocID)
	report.Identity.SeedImage = manifest.SeedImage
	report.Identity.SeedRelease = seed.BaseRelease
	report.Identity.SeedPreparationWorkers = seed.ImportWorkers
	if err = client.Capture.EmitContext(work, seedEvent, map[string]any{"seed_image": manifest.SeedImage, "corpus_rows": len(mapping.BySourceDocID), "canonical_evidence": len(canonical), "scope": native.Scope}); err != nil {
		return report, err
	}
	pausedAndDrained = true
	if manifest.Phase == "answers" {
		if manifest.Mode == "live" && manifest.DecisionProvider == "configured" {
			if err = native.Control(work, "PATCH", "/config/decisions", map[string]any{"items": []map[string]string{{"key": domain.AppConfigDecisionReranking, "value": "true"}}}, nil); err != nil {
				return report, err
			}
		}
		report.ServerSettings = native.serverSettings(work)
		if manifest.Mode == "live" {
			if err := client.Capture.EmitContext(work, "server_settings", report.ServerSettings); err != nil {
				return report, err
			}
			if err := report.ServerSettings.verifySelection(manifest); err != nil {
				stage = "live server settings"
				return report, err
			}
		}
	}
	if manifest.HeadingPolicy != "" && !pilot {
		advance("frozen heading verification", "heading_verification")
		frozen, report.Headings, err = native.verifyHeadings(work, manifest)
		if err != nil {
			return report, err
		}
		baseline = *report.Headings
		proof := baseline.Proof()
		report.Headings = &proof
		if _, _, _, _, err = VerifySeed(work, manifest, corpus, client, native); err != nil {
			return report, err
		}
		report.Limitations = append(report.Limitations, "Frozen seed headings are shared across readers. Historical preparation costs are excluded.")
	}
	if pilot {
		advance("selecting Topic reads", "topic_selection")
		if err = native.selectPilotTopics(work, manifest.Condition == topicEnabled); err != nil {
			return report, err
		}
	} else if manifest.PreparedTopics != nil {
		advance("prepared Topic verification", "topic_verification")
		if err = native.configureTopics(work, manifest, manifest.Condition == topicEnabled); err != nil {
			return report, err
		}
		if _, err = native.verifyScoringSeed(work, manifest, corpus); err != nil {
			return report, err
		}
	}
	if manifest.Phase == "answers" && manifest.Mode == "live" {
		current := native.serverSettings(work)
		if current.verifySelection(manifest) != nil || *current.RecallReranking != *report.ServerSettings.RecallReranking {
			return report, errors.New("scoring server settings changed during preparation")
		}
	}
	if manifest.PreparedTopics != nil {
		report.NativeMeasurements = nil
	}
	checkpoint, err = newScoreCheckpoint(manifest.OutputDir, report)
	if err != nil {
		stage = "score checkpoint"
		return report, fmt.Errorf("initialize evaluation score checkpoint: %w", err)
	}
	client.Capture.checkpoint.Store(checkpoint)
	client.Capture.saveCheckpointFailure(client.Capture.FirstFailure())
	if manifest.Condition == topicEnabled {
		advance("Topics enabled", "topics_enabled_scoring")
	} else {
		advance("ontology off", "ontology_off_scoring")
	}
	scoringStarted = phaseStarted
	if manifest.Phase == "answers" {
		client.Capture.InitialRecalls = make(map[string]*InitialHops)
		client.Capture.HopEvidence = canonical
	}
	report.Scores, err = runCondition(work, manifest, corpus, questions, mapping, canonical, client, transport, checkpoint)
	native.RequireRuntimeUsage = len(report.Scores) != 0
	if err != nil {
		return report, err
	}
	advance("final verification", "final_verification")
	if frozen != nil {
		if err = baseline.verifyFrozen(work, frozen); err != nil {
			return report, err
		}
	}
	if !pilot {
		final, err := native.verifyScoringSeed(work, manifest, corpus)
		if err != nil {
			return report, err
		}
		final.ProviderAttempts = nil
		report.NativeMeasurements = append(report.NativeMeasurements, final)
	}
	if manifest.Mode == "live" && manifest.Phase == "answers" {
		if current := native.serverSettings(work); current.verifySelection(manifest) != nil || *current.RecallReranking != *report.ServerSettings.RecallReranking {
			return report, errors.New("recall settings changed during scoring")
		}
	}
	if err := work.Err(); err != nil {
		return report, err
	}
	if !time.Now().Before(manifest.ModelDeadline) {
		return report, context.DeadlineExceeded
	}
	report.ModelVerified = true
	return report, nil
}

func elapsedMS(started time.Time) float64 {
	return float64(time.Since(started)) / float64(time.Millisecond)
}

func runCondition(ctx context.Context, manifest Manifest, corpus []CorpusItem, questions []Question, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence, client *HTTPClient, transport modelprovider.StructuredTransport, checkpoint *scoreCheckpoint) ([]CaseScore, error) {
	condition := manifest.Condition
	if condition == "" {
		condition = scoringCondition
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := client.Capture.EmitContext(ctx, "condition_started", map[string]string{"condition": condition}); err != nil {
		return nil, err
	}
	policies := readerPolicies(manifest.readerMode())
	if len(policies) == 0 {
		return nil, errors.New("invalid reader_mode")
	}
	progress := captureProgress{Stage: "questions", Condition: condition, Unit: "answers", Total: len(questions) * len(policies)}
	retrieval := manifest.Phase == "retrieval"
	if retrieval {
		progress.Unit = "searches"
		progress.Total = len(questions)
		policies = []string{"retrieval"}
	}
	if err := client.Capture.emitProgressContext(ctx, progress, false); err != nil {
		return nil, err
	}
	bySource := map[string]CorpusItem{}
	for _, item := range corpus {
		bySource[item.SourceDocID] = item
	}
	workers := int64(manifest.effectiveAnswerWorkers())
	active := semaphore.NewWeighted(workers)
	resident := semaphore.NewWeighted(2 * workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	scores := []CaseScore{}
	var first error
	var progressWriter sync.Mutex
	lastProgress := time.Now()
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
		cancel()
	}
	for ordinal := range questions {
		queued := time.Now()
		if resident.Acquire(ctx, 1) != nil {
			break
		}
		wg.Go(func() {
			defer resident.Release(1)
			slot := &answerSlot{active: active}
			if slot.acquire(ctx) != nil {
				return
			}
			defer slot.release()
			question := questions[ordinal]
			args := map[string]any{"query": question.Query, "limit": 10, "topic_limit": 3}
			// The active answer worker is scheduling, not admission to a Recall call.
			offered := time.Now()
			var initial MemoryCall
			var terminal map[string]any
			if !retrieval && manifest.Mode == "live" {
				initial, terminal = scoringMemoryAttempts(ctx, client, "recall_memory", args, slot, question.ID, 0)
			} else {
				initial = memoryCall(ctx, client, "recall_memory", args)
			}
			status := "validated"
			if initial.Error != "" {
				status = "failed"
				if ctx.Err() != nil {
					status = "interrupted"
				}
			}
			if err := validateInitial(initial); err != nil {
				if status == "validated" {
					status = "invalid"
				}
				initial.Error = err.Error()
			}
			rows, _ := initial.Result["results"].([]any)
			if status == "validated" {
				for _, raw := range rows {
					row, _ := raw.(map[string]any)
					text, valid := row["context"].(string)
					if _, ok := canonical[stringValue(row["evidence_id"])]; !ok || len(rows) > 10 || !valid || text == "" {
						status = "invalid"
						initial.Error = "unmapped or oversized initial response"
						break
					}
				}
			}
			elapsed := time.Since(offered)
			if terminal != nil {
				if err := client.Capture.EmitTerminal(ctx, "memory_transport_attempt", terminal); err != nil {
					status, initial.Error = "failed", client.Capture.ProtectError(err)
				}
			}
			if checkpoint != nil && checkpoint.initial != nil {
				initial.ElapsedMS = float64(elapsed) / float64(time.Millisecond)
				outcome := InitialOutcome{Digest: initialDigest(rows, canonical), Transport: initial.Transport, Ordinal: ordinal, Question: question.ID, Status: status, ElapsedNS: int64(elapsed), WorkerWaitNS: int64(offered.Sub(queued)), Attempts: initial.Attempts}
				if initial.CorrelationID != "" {
					outcome.Correlation = bytesHash([]byte(initial.CorrelationID))
				}
				if status == "validated" {
					if id := stringValue(initial.Result["recall_id"]); id != "" {
						outcome.Recall = bytesHash([]byte(id))
					}
					degraded, _ := initial.Result["degradations"].([]any)
					outcome.Degraded = len(degraded) > 0
					outcome.Hits = len(rows)
					if manifest.Mode == "live" {
						score, _, err := scoreInitial(question, Observation{QuestionID: question.ID, Condition: condition, Initial: initial}, bySource, mapping, canonical)
						if err != nil {
							fail(err)
							return
						}
						outcome.Sources = &InitialSources{score.Recall5, score.Recall10, score.AllSupport}
					}
					outcome.Support = sentenceCoverage(client.Capture.SupportFacts[question.ID], rows, mapping, canonical)
				}
				if err := checkpoint.saveInitial(outcome); err != nil {
					fail(err)
					return
				}
			}
			if initial.Error == "" {
				mu.Lock()
				client.Capture.RegisterInitial(stringValue(initial.Result["recall_id"]), question)
				mu.Unlock()
			}
			observation := Observation{QuestionID: question.ID, Condition: condition, Initial: initial, Hosts: []HostResult{}}
			if err := client.Capture.EmitContext(ctx, "initial_recall", map[string]any{"question_id": question.ID, "condition": condition, "correlation_id": initial.CorrelationID, "call": initial}); err != nil {
				fail(err)
				return
			}
			var scorer func(HostResult) (CaseScore, *normalizationEdge, error)
			var err error
			if !retrieval {
				scorer, err = newAnswerScorer(question, observation, bySource, mapping, canonical)
				if err != nil {
					fail(err)
					return
				}
			}
			for _, policy := range policies {
				if ctx.Err() != nil {
					break
				}
				var score CaseScore
				var edge *normalizationEdge
				if retrieval {
					score, _, err = scoreInitial(question, observation, bySource, mapping, canonical)
					score.Policy = policy
					score.Completed = initial.Error == "" && !score.Degraded
				} else {
					host := runHost(ctx, client, transport, manifest, HostQuestion{ID: question.ID, Query: question.Query}, initial, policy, condition, slot)
					observation.Hosts = append(observation.Hosts, host)
					score, edge, err = scorer(host)
					if manifest.SeedImage == hotpotPilot.Seed && score.Completed {
						score.AnswerDigest = bytesHash([]byte(question.ID + "\n" + host.Answer))
					}
				}
				if err != nil {
					fail(err)
					break
				}
				if manifest.HeadingPolicy != "" {
					gold := map[string]bool{}
					for _, s := range question.GoldSources {
						gold[s] = true
					}
					var returned []string
					rows, _ := initial.Result["results"].([]any)
					if initial.Error == "" {
						for _, raw := range rows[:min(len(rows), 10)] {
							row, _ := raw.(map[string]any)
							returned = append(returned, canonical[stringValue(row["evidence_id"])].SourceID)
						}
					}
					score.Membership = membership(gold, returned)
				}
				if checkpoint != nil {
					if err := checkpoint.save(ordinal, score); err != nil {
						fail(fmt.Errorf("persist evaluation score checkpoint for question %d policy %s: %w", ordinal, policy, err))
						break
					}
				}
				mu.Lock()
				scores = append(scores, score)
				if score.Completed {
					progress.Completed++
				} else {
					progress.Failed++
				}
				mu.Unlock()
				if edge != nil {
					if err := client.Capture.EmitTerminal(ctx, "answer_normalization_edge", map[string]any{
						"ordinal": ordinal, "question_id": question.ID, "condition": condition, "policy": policy, "scoring_policy": answerScoringPolicy, "decision": edge, "em": score.EM, "f1": score.F1,
					}); err != nil {
						fail(err)
						break
					}
				}
			}
			if !retrieval {
				err = client.Capture.EmitTerminal(ctx, "observation", observationReceipt(observation))
			}
			// Workers can continue scoring while another worker publishes progress.
			if err == nil && progressWriter.TryLock() {
				if time.Since(lastProgress) >= time.Minute {
					mu.Lock()
					current := progress
					mu.Unlock()
					err = client.Capture.emitProgressContext(ctx, current, true)
					lastProgress = time.Now()
				}
				progressWriter.Unlock()
			}
			if err != nil {
				fail(err)
			}
		})
	}
	wg.Wait()
	if err := client.Capture.emitProgressContext(ctx, progress, true); first == nil {
		first = err
	}
	if err := client.Capture.EmitTerminal(ctx, "condition_finished", map[string]string{"condition": condition}); first == nil {
		first = err
	}
	if first != nil {
		return scores, first
	}
	return scores, ctx.Err()
}

func observationReceipt(observation Observation) any {
	hosts := make([]HostResult, len(observation.Hosts))
	for i, host := range observation.Hosts {
		if len(host.Calls) != 0 {
			host.Calls = host.Calls[1:]
		}
		hosts[i] = host
	}
	return struct {
		Version   int          `json:"version"`
		Question  string       `json:"question_id"`
		Condition string       `json:"condition"`
		Hosts     []HostResult `json:"hosts"`
	}{2, observation.QuestionID, observation.Condition, hosts}
}
