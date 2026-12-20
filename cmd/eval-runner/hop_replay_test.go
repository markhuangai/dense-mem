package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

func TestRecallHopPostStopReplayBindsScopeReaderAndRankings(t *testing.T) {
	for _, variant := range []string{"ok", "unknown_union", "missing", "missing_assessment", "false_receipt", "refused", "truncated", "two_choices", "bad_status", "deadline_no_rank", "deadline_raw", "deadline_missing_terminal", "deadline_forged_hash",
		"bad_exclusion", "timeout_524", "timeout_unknown", "local_deadline", "input_overrun", "complete_failed", "duplicate", "wrong_parent", "foreign_space",
		"wrong_text", "wrong_order", "dropped_stage", "wrong_assessment_items", "wrong_reader", "extra_call", "extra_ranking", "unattributed_union", "info_only", "bad_chunk",
		"exact_schema_retry", "schema_non_strict", "schema_round", "schema_open", "schema_required", "schema_repair_changed",
		"forged_exhausted", "forged_no_result", "forged_no_progress", "degraded_without_mcp", "empty_raw_order", "missing_selected", "unattested_request",
		"optional_reader_failed", "optional_mixed", "optional_required", "optional_unknown", "optional_flag_removed",
		"projection_initial_pending", "projection_initial_failed", "projection_target_pending", "projection_target_failed",
		"projection_target_false_public", "projection_target_false_final_rank", "projection_target_conflicting_receipt", "projection_target_unknown",
		"projection_target_healthy_terminal", "projection_target_mixed_cause", "projection_target_false_degraded", "projection_target_false_healthy", "projection_fused_pending",
		"projection_guard_recovered", "projection_guard_missing", "projection_guard_wrong_phase", "projection_guard_assessment_recheck", "projection_guard_before_target",
		"limits_unicode", "limits_second_round", "limits_short_unicode", "limits_no_basis", "limits_wrong_reason",
		"limits_under_200", "limits_repeat_without_history", "limits_repeat_after_one", "limits_unexpected_basis",
		"no_clue_natural", "no_clue_missing_basis", "no_clue_available", "no_clue_omitted_rank",
		"no_clue_after_lookup", "no_clue_after_lookup_available", "provider_no_clue_with_basis", "provider_no_clue_missing_physical",
		"assessment_option_omitted", "assessment_options_reordered", "assessment_option_id_changed",
		"summary_missing_vote", "summary_vote_disagrees", "summary_channel_count_mismatch", "deadline_summary_only",
		"initial_omitted_plan", "target_omitted_plan", "target_stale_plan", "deadline_raw_stale_plan"} {
		t.Run(variant, func(t *testing.T) {
			protectedQuestion, protectedText := "Where was the project registered?", "Project Orion.  "
			secondText := "Seattle."
			switch variant {
			case "limits_unicode", "limits_no_basis", "limits_wrong_reason":
				protectedQuestion = strings.Repeat("界", 511)
			case "limits_second_round":
				protectedQuestion = strings.Repeat("界", 506)
			case "limits_short_unicode":
				protectedQuestion = strings.Repeat("界", 447)
			case "limits_unexpected_basis":
				protectedQuestion, protectedText = strings.Repeat("界", 511), "— 。"
			case "no_clue_natural", "no_clue_missing_basis", "no_clue_omitted_rank":
				protectedText = "— 。"
			case "no_clue_after_lookup", "no_clue_after_lookup_available":
				protectedText = "Orion."
				if variant == "no_clue_after_lookup" {
					secondText = "Orion!"
				}
			}
			const secret = "hop-credential-in-private-console-only"
			phase := uuid.NewString()
			const recallID = "rec_protected_hop_fixture"
			const initialID = "10000000-0000-4000-8000-000000000001"
			const targetID = "10000000-0000-4000-8000-000000000002"
			q := h.Question{ID: "hotpotqa:fixture", Query: protectedQuestion, Answers: []string{"Seattle"}, GoldSources: []string{"protected-a", "protected-b"}}
			credentialID := uuid.New()
			a := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), CredentialID: &credentialID}
			space, corr := uuid.NewString(), uuid.NewString()
			scope := h.Scope{TeamID: a.TeamID.String(), OwnerID: a.OwnerID.String(), CredentialID: credentialID.String(), SpaceID: space, Generation: 1}
			ctx := correlation.WithID(observability.WithAuthenticationSecrets(requestctx.WithActor(t.Context(), a), secret), corr)
			m := h.Manifest{Version: 3, TrialIdentity: h.TrialIdentity{RecallTrial: "hop", ReaderPolicy: "single"}, Strategy: "generation_hop", RunID: "42-hotpotqa-hop", Model: "dense-mem-testing", ContextWindowTokens: 500000, PR: "1081", Phase: "answers", Condition: "off", Dataset: "hotpotqa"}
			r := newRetrievalReplay(m, []h.Question{q})
			r.seed = &h.RetrievalSeed{
				Scope: scope,
				Canonical: map[string]h.CanonicalEvidence{
					initialID: {SourceID: "protected-a", Content: protectedText},
					targetID:  {SourceID: "protected-b", Content: secondText},
				},
				Corpus: map[string]h.CorpusItem{"protected-a": {Content: protectedText}, "protected-b": {Content: secondText}},
				Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{
					"protected-a": {{EvidenceID: initialID, SpanEnd: len(protectedText)}},
					"protected-b": {{EvidenceID: targetID, SpanEnd: len(secondText)}},
				}},
			}
			initial := []h.ReplayHit{{ID: initialID, Context: protectedText}}
			final := []h.ReplayHit{initial[0], {ID: targetID, Context: secondText}}
			interrupted := strings.HasPrefix(variant, "deadline_")
			failureAtAssessment := strings.HasPrefix(variant, "timeout_") || strings.HasPrefix(variant, "optional_") ||
				slices.Contains([]string{"local_deadline", "input_overrun", "complete_failed"}, variant)
			completed, attempted, rounds, stop := 1, 1, 2, "no_clue"
			if interrupted {
				completed, rounds, stop = 0, 1, "deadline"
			}
			if failureAtAssessment {
				completed, attempted, rounds, stop = 0, 0, 1, "assessment_unavailable"
			}
			switch variant {
			case "local_deadline":
				stop = "deadline"
			case "forged_exhausted":
				rounds, stop = 1, "exhausted"
			case "forged_no_result", "forged_no_progress":
				rounds, stop = 1, "no_progress"
			case "degraded_without_mcp":
				rounds, stop = 1, "search_degraded"
			}
			initialState, targetState, wireState := "current", "current", "current"
			wireTargetState, guardPhase := "", ""
			if strings.HasPrefix(variant, "projection_initial_") {
				initialState = strings.TrimPrefix(variant, "projection_initial_")
				wireState = initialState
				completed, attempted, rounds, stop = 0, 0, 0, "initial_degraded"
			}
			if strings.HasPrefix(variant, "projection_target_") {
				rounds, stop = 1, "search_degraded"
				targetState = "pending"
				if variant == "projection_target_failed" || variant == "projection_target_false_healthy" {
					targetState = "failed"
				}
				wireState, wireTargetState = targetState, targetState
				switch variant {
				case "projection_target_false_public", "projection_target_false_final_rank":
					wireState = "current"
				case "projection_target_conflicting_receipt":
					wireTargetState = "current"
				case "projection_target_unknown":
					wireTargetState = "unsupported"
				case "projection_target_healthy_terminal":
					stop = "no_clue"
				case "projection_target_mixed_cause":
					guardPhase = "pre_assessment"
				}
			}
			if variant == "projection_fused_pending" {
				rounds, stop = 1, "search_degraded"
			}
			if strings.HasPrefix(variant, "projection_guard_") {
				completed, attempted, rounds, stop = 0, 0, 0, "search_degraded"
				guardPhase = "pre_assessment"
				switch variant {
				case "projection_guard_missing":
					guardPhase = ""
				case "projection_guard_wrong_phase":
					guardPhase = "assessment_recheck"
				case "projection_guard_assessment_recheck":
					guardPhase, rounds = "assessment_recheck", 1
				case "projection_guard_before_target":
					guardPhase, rounds, attempted = "pre_target_search", 1, 1
				}
			}
			basisReason := ""
			if strings.HasPrefix(variant, "limits_") {
				completed, attempted, rounds, stop = 0, 0, 0, "query_limit"
				basisReason = stop
				switch variant {
				case "limits_second_round":
					completed, attempted, rounds = 1, 1, 1
				case "limits_no_basis":
					basisReason = ""
				case "limits_wrong_reason":
					basisReason = "exclusion_limit"
				case "limits_under_200":
					stop, basisReason = "exclusion_limit", "exclusion_limit"
				case "limits_repeat_after_one":
					completed, attempted, rounds = 1, 1, 1
					stop, basisReason = "repeat_query", "repeat_query"
				case "limits_repeat_without_history":
					stop, basisReason = "repeat_query", "repeat_query"
				case "limits_unexpected_basis":
					stop = "no_clue"
				}
			}
			switch variant {
			case "no_clue_natural", "no_clue_available", "no_clue_omitted_rank":
				completed, attempted, rounds, basisReason = 0, 0, 0, "no_clue"
			case "no_clue_missing_basis":
				completed, attempted, rounds = 0, 0, 0
			case "no_clue_after_lookup", "no_clue_after_lookup_available":
				rounds, basisReason = 1, "no_clue"
			case "provider_no_clue_with_basis":
				basisReason = "no_clue"
			}
			if wireTargetState == "" {
				wireTargetState = targetState
			}
			delivered := final[:completed+1]
			rows := make([]any, 0, len(delivered))
			for _, hit := range delivered {
				rows = append(rows, map[string]any{"evidence_id": hit.ID, "context": hit.Context})
			}
			// Use the same []any result shape as actual MCP JSON and score the
			// actual call. Replaying only ranks would construct degraded:false.
			degradations := []any{}
			appendDegradation := func(code string, required bool) {
				degradations = append(degradations, map[string]any{"code": code, "frontier": "evidence",
					"optional": true, "required_failure": required})
			}
			if stop == "deadline" {
				appendDegradation("recall_hop_provider_timeout", false)
			} else if stop == "assessment_unavailable" {
				code := "recall_hop_assessment_unavailable"
				switch variant {
				case "input_overrun":
					code = "recall_hop_size"
				case "optional_unknown":
					code = "recall_hop_unknown_test_code"
				}
				appendDegradation(code, variant == "optional_required")
				if variant == "optional_mixed" {
					appendDegradation("provider_unavailable", false)
				}
			} else if stop == "search_degraded" && variant != "degraded_without_mcp" {
				appendDegradation("recall_hop_search_degraded", false)
			} else if variant == "projection_initial_failed" {
				appendDegradation("evidence_vector_failed", false)
			}
			call := h.MemoryCall{CorrelationID: corr, Tool: "recall_memory", ElapsedMS: 20,
				Arguments: map[string]any{"query": q.Query, "limit": 10, "topic_limit": 3},
				Result:    map[string]any{"recall_id": recallID, "results": rows, "degradations": degradations, "search_states": map[string]any{"evidence": wireState}}}
			result := call
			if variant == "wrong_reader" {
				result.Result = map[string]any{"recall_id": recallID, "results": rows, "degradations": degradations, "search_states": map[string]any{"evidence": wireState}, "related_topics": []string{"unverified_private_result"}}
			}
			payload := func(v any) []byte { b, err := json.Marshal(v); require.NoError(t, err); return b }
			require.NoError(t, r.Initial(payload(map[string]any{"question_id": q.ID, "condition": "off", "correlation_id": corr, "call": call})))
			host := h.HostResult{Policy: m.ReaderPolicy, Calls: []h.MemoryCall{call}, ElapsedMS: 5, Answer: "Seattle"}
			if variant == "optional_reader_failed" {
				host.Error = "synthetic reader did not complete"
			}
			other := host
			other.Policy = "multi_turn"
			scores, err := h.ScoreObservation(q, h.Observation{QuestionID: q.ID, Condition: "off", Initial: call, Hosts: []h.HostResult{host, other}},
				r.seed.Corpus, r.seed.Mapping, r.seed.Canonical)
			require.NoError(t, err)
			score := scores[0]
			require.Equal(t, len(degradations) > 0, score.Degraded)
			score.FirstReaderDigest, score.ReaderDigest, err = h.TrialReaderDigests(q.Query, m.ReaderPolicy, result)
			require.NoError(t, err)
			score.FirstReaderVersion, score.ReaderVersion = "first-reader-v1", "memory-calls-v1"
			score.TrialOutcome = &h.TrialOutcome{Version: 1, Hit1: true, Hit5: true, Hit10: true}
			if variant == "optional_reader_failed" {
				score.TrialOutcome.Failure = "reader_error"
			}
			if variant == "optional_flag_removed" {
				score.Degraded = false
			}
			if variant == "extra_call" {
				host.Calls = append(host.Calls, call)
			}
			score.TrialObservation = &h.Observation{QuestionID: q.ID, Initial: call, Hosts: []h.HostResult{host}}
			report := h.NewReport(m, len(r.seed.Corpus), 1)
			report.Identity.CanonicalHash, report.Identity.MappingHash = strings.Repeat("a", 64), strings.Repeat("b", 64)
			report.CaptureComplete, report.ModelVerified, report.ImportedRows = true, true, len(r.seed.Corpus)
			report.Scores = []h.CaseScore{score}
			protector := h.NewRunnerCredentialProtector(secret)
			var server, runner bytes.Buffer
			level := slog.LevelDebug
			if variant == "info_only" {
				level = slog.LevelInfo
			}
			logger := observability.NewConsoleWithProtector(level, protector, &server).ContextSlog()
			trace := func(round, lookup int, cap string) []slog.Attr {
				return []slog.Attr{slog.String("hop_operation", phase), slog.String("recall_id", recallID), slog.Int("hop_round", round),
					slog.Int("hop_lookup", lookup), slog.String("diagnostic_capture_id", cap)}
			}
			record := func(event string, round, lookup int, value any) {
				observability.LogDiagnosticBody(ctx, logger, protector, event, payload(value), maxReplayPacket, trace(round, lookup, uuid.NewString())...)
			}
			branch := func(round int, key, content, query string, known []string) {
				id := uuid.NewString()
				header := append(trace(round, round, id), slog.String("space_id", space))
				weight, reason, vectorCount := recall.RelaxedTextWeight, "usable_vector", 1
				if variant == "summary_vote_disagrees" {
					weight, reason = 1, "no_usable_vector"
				}
				if variant == "summary_channel_count_mismatch" {
					vectorCount++
				}
				attrs := append(slicesCloneAttrs(header), slog.Int("strict", 0), slog.Int64("generation", 1), slog.String("index_id", "locked-index"), slog.Int("index_generation", 1),
					slog.Int("limit", 10), slog.Int("candidate_limit", 60), slog.Int("text_hit_count", 0), slog.Int("vector_hit_count", vectorCount))
				if variant != "summary_missing_vote" {
					attrs = append(attrs, slog.Float64("relaxed_weight", weight), slog.String("weight_reason", reason))
				}
				logger.LogAttrs(ctx, slog.LevelDebug, "recall_ranking", attrs...)
				if round == 1 && variant == "deadline_summary_only" {
					return
				}
				state := initialState
				if round > 0 {
					state = targetState
				}
				p := map[string]any{"hop_operation": phase, "hop_round": round, "hop_lookup": round, "diagnostic_capture_id": id, "search_state": state,
					"space_id": space, "Expected": map[string]int64{space: 1}, "Generation": 1, "IndexID": "locked-index", "IndexGeneration": 1,
					"query": query, "plan": recall.HopReplayTextPlan(query), "known": known, "TextRun": true, "VectorRun": true, "Limit": 10, "CandidateLimit": 60, "Strict": 0,
					"relaxed_weight": recall.RelaxedTextWeight, "weight_reason": "usable_vector",
					"Fused": []any{map[string]any{"ID": key, "Score": 1.0 / 61, "BestBranchRank": 1}},
					"Pool":  []string{key}, "Omitted": nil, "Hydrated": map[string]string{key: hashBytes([]byte(content))}, "selected": []string{key},
					"Scores": []float64{1.0 / 61}, "order": []string{key}, "text": []any{},
					"vector": []any{rawHopChannel(key, a.TeamID.String())}}
				if variant == "initial_omitted_plan" && round == 0 {
					delete(p, "plan")
				}
				if round == 1 {
					switch variant {
					case "target_omitted_plan":
						delete(p, "plan")
					case "target_stale_plan", "deadline_raw_stale_plan":
						stale := recall.HopReplayTextPlan(q.Query)
						require.NotEqual(t, p["plan"], stale, "the extra clue changes this fixture's lexical plan")
						p["plan"] = stale
					case "missing_selected":
						p["selected"] = nil
					case "empty_raw_order":
						p["order"] = []string{}
					}
				}
				observability.LogDiagnosticBody(ctx, logger, protector, "recall_ranked_candidates", payload(p), maxReplayPacket, header...)
			}
			rank := func(name, reason string, lookup int, items []hopItem, verified bool, candidateIDs []string) {
				round, attemptedRank := lookup, lookup
				if name == "assessment" {
					round++
				}
				if name == "final" {
					round, attemptedRank = rounds, attempted
				}
				selected, pools := []hopItem{}, []any{}
				state, retained, degraded := initialState, "current", false
				if name == "initial" {
					retained, degraded = unavailableHopSearchState, variant == "projection_initial_failed"
				}
				if name == "final" {
					degraded = len(degradations) > 0
				}
				if name == "lookup" && variant == "projection_fused_pending" {
					retained = "pending"
				}
				for i := 0; i <= lookup; i++ {
					item := hopItem{Space: space, ID: final[i].ID, Hash: hashBytes([]byte(final[i].Context)), Rank: i + 1}
					selected = append(selected, item)
					item.Rank = 1
					branchState := initialState
					if i > 0 {
						branchState = targetState
					}
					state = foldHopSearchState(state, branchState)
					pools = append(pools, map[string]any{"lookup": i, "eligible_ranks": []hopItem{item}, "search_state": branchState})
				}
				if name == "initial" || name == "lookup" {
					verified = true
					candidateIDs = []string{initial[0].ID}
					if lookup > 0 {
						candidateIDs = append(candidateIDs, final[1].ID)
					}
				}
				scoped := foldHopSearchState(state, retained)
				top := scoped
				if name == "final" && variant == "projection_target_false_final_rank" {
					top = "current"
				}
				body := map[string]any{"version": 1, "operation_id": phase, "recall_id": recallID, "phase": name,
					"round": round, "lookup": lookup, "attempted_lookups": attemptedRank, "initial_us": 5000, "items": items, "reason": reason, "limit": 10,
					"candidate_union_verified": verified, "candidate_ids": candidateIDs, "search_state": top, "search_degraded": degraded,
					"spaces": []any{map[string]any{"space_id": space, "space_kind": "team_shared", "lookups": pools, "selected": selected,
						"candidate_union_verified": verified, "candidate_ids": candidateIDs, "search_state": scoped, "retained_search_state": retained}}}
				if name == "final" && guardPhase != "" {
					body["projection_stop"] = map[string]any{"phase": guardPhase, "round": round, "lookup": lookup, "search_state": "pending", "search_degraded": false}
				}
				record("recall_hop_ranking", round, lookup, body)
			}
			items := []hopItem{{Space: space, ID: initial[0].ID, Hash: hashBytes([]byte(initial[0].Context)), Rank: 1},
				{Space: space, ID: final[1].ID, Hash: hashBytes([]byte(final[1].Context)), Rank: 2}}
			branch(0, initial[0].ID, initial[0].Context, q.Query, nil)
			rank("initial", "", 0, items[:1], false, []string{})
			if rounds > 0 {
				rank("assessment", "", 0, items[:1], false, []string{})
			}
			// Protected assessment packets bind to actual OpenAI-compatible serialized
			// requests and separately correlated physical response and timing proof.
			var assessed []stageInterval
			choice := fixtureBoundClue(q.Query, space, initial[0], 1, 0, 8, 13, "Orion")
			if strings.HasPrefix(variant, "no_clue_after_lookup") {
				choice = fixtureBoundClue(q.Query, space, initial[0], 1, 0, 0, 5, "Orion")
			}
			rankInput := hopAssessmentItem{ID: initial[0].ID, Space: space, Text: initial[0].Context}
			if variant == "wrong_assessment_items" {
				rankInput = hopAssessmentItem{ID: final[1].ID, Space: space, Text: final[1].Context}
			}
			emitAssessment := func(packet hopAssessmentPacket, assessment string, ordinal int, selected, transportCase string) {
				exchange := uuid.NewString()
				input := payload(packet)
				wire := []slog.Attr{slog.String("operation_id", phase), slog.String("assessment_id", assessment),
					slog.String("exchange_id", exchange), slog.Int("attempt", ordinal)}
				verdict, selection := "validated", selected
				if failureAtAssessment || transportCase == "invalid_before_repair" {
					verdict, selection = "failed", ""
					if transportCase == "invalid_before_repair" {
						verdict = "invalid"
					}
				}
				attempt := append(slicesCloneAttrs(wire), slog.String("recall_id", recallID), slog.Int("round", packet.Round), slog.Int("lookup", packet.Round-1),
					slog.String("route", "generation"), slog.String("model", m.Model), slog.String("settings_revision", "fixture"),
					slog.String("input_sha256", hashBytes(input)), slog.String("outcome", verdict), slog.String("selected_option", selection))
				logger.LogAttrs(ctx, slog.LevelDebug, "recall_hop_assessment_attempt", attempt...)
				if transportCase != "missing_assessment" {
					observability.LogDiagnosticBody(ctx, logger, protector, "recall_hop_assessment", input, maxReplayPacket, append(slicesCloneAttrs(attempt), slog.String("diagnostic_capture_id", exchange))...)
				}
				var options []string
				for _, o := range packet.Options {
					options = append(options, o.Option)
				}
				wireRequest := transcriptFixtureRequest(t, m.Model, input, packet.Round, options)
				for i := 1; i < ordinal; i++ {
					prior := payload(hopWireChoice{Round: packet.Round, Option: "outside-schema"})
					transcriptFixtureChoiceRepair(t, &wireRequest, string(prior))
				}
				if transportCase == "schema_repair_changed" {
					slices.Reverse(options)
				}
				boundRound := packet.Round
				if transportCase == "schema_round" {
					boundRound++
				}
				required := []string{"round", "option"}
				if transportCase == "schema_required" {
					required = []string{"option"}
				}
				schema := map[string]any{"type": "object", "additionalProperties": transportCase == "schema_open", "required": required,
					"properties": map[string]any{"round": map[string]any{"type": "integer", "enum": []int{boundRound}},
						"option": map[string]any{"type": "string", "enum": options}}}
				wireRequest.Schema = schema
				request, err := modelprovider.MarshalStructuredRequest(wireRequest)
				require.NoError(t, err)
				if transportCase == "schema_non_strict" {
					request = bytes.Replace(request, []byte(`"strict":true`), []byte(`"strict":false`), 1)
				}
				requestState := "captured"
				if transportCase == "unattested_request" {
					requestState = "not_captured"
				}
				observability.LogDiagnosticBody(ctx, logger, protector, "ai_exchange_payload", request, maxReplayPacket,
					append(slicesCloneAttrs(wire), slog.String("direction", "request"), slog.String("transport_capture_state", requestState))...)
				reported := selected
				switch transportCase {
				case "false_receipt":
					reported = "no_clue"
				case "invalid_before_repair":
					reported = "outside-schema"
				}
				response := payload(hopWireChoice{Round: packet.Round, Option: reported})
				message := map[string]string{"role": "assistant", "content": string(response)}
				finish, status, state := "stop", 200, "captured"
				switch transportCase {
				case "refused":
					message["refusal"] = "declined the assignment"
				case "truncated":
					finish = "length"
				case "bad_status":
					status = 502
				case "timeout_524", "optional_reader_failed", "optional_mixed", "optional_required", "optional_unknown", "optional_flag_removed":
					status = 524
				case "timeout_unknown":
					status, state = 0, "no_response"
				}
				validLooking := map[string]any{"finish_reason": finish, "message": message}
				choices := []any{validLooking}
				if transportCase == "two_choices" {
					choices = append(choices, validLooking)
				}
				var wireResponse []byte
				if state == "captured" {
					body := map[string]any{"choices": choices}
					if transportCase == "input_overrun" {
						body["usage"] = map[string]int{"prompt_tokens": m.ContextWindowTokens - hopTrialOutputTokens + 1}
					}
					wireResponse = payload(body)
				}
				observability.LogDiagnosticBody(ctx, logger, protector, "ai_exchange_payload", wireResponse, maxReplayPacket,
					append(slicesCloneAttrs(wire), slog.String("direction", "response"), slog.String("transport_capture_state", state), slog.Int("status_code", status))...)
				begin := int64(1000 + 3000*(packet.Round-1) + 700*(ordinal-1))
				httpOutcome, providerOutcome := "success", "success"
				if status != 200 || state != "captured" {
					httpOutcome, providerOutcome = "error", "error"
				} else if finish != "stop" || message["refusal"] != "" || len(choices) != 1 {
					providerOutcome = "error"
				}
				assessed = append(assessed, stageInterval{Stage: "provider_attempt", Outcome: providerOutcome, Offset: begin, Duration: 300},
					stageInterval{Stage: "assessment_http", Outcome: httpOutcome, Offset: begin + 50, Duration: 200, Exchange: exchange})
			}
			// The normal fixture supplies both exact production options.
			// The capped query and single-word fixture admit only "Orion".
			firstOptions := []hopClue{{Option: "sufficient"}, {Option: "no_clue"}}
			if variant != "limits_second_round" && !strings.HasPrefix(variant, "no_clue_after_lookup") && variant != "assessment_option_omitted" {
				firstOptions = append(firstOptions, fixtureBoundClue(q.Query, space, initial[0], 1, 0, 0, 13, "Project Orion"))
			}
			firstOptions = append(firstOptions, choice)
			switch variant {
			case "assessment_options_reordered":
				slices.Reverse(firstOptions[2:])
			case "assessment_option_id_changed":
				firstOptions[2].Option = "r1_i0_wrong_but_wire_agrees"
			}
			packet := hopAssessmentPacket{Round: 1, Question: q.Query, Items: []hopAssessmentItem{rankInput}, Options: firstOptions}
			assessment := uuid.NewString()
			if variant == "exact_schema_retry" || variant == "schema_repair_changed" {
				emitAssessment(packet, assessment, 1, choice.Option, "invalid_before_repair")
				emitAssessment(packet, assessment, 2, choice.Option, variant)
			} else if rounds > 0 {
				emitAssessment(packet, assessment, 1, choice.Option, variant)
			}
			target := q.Query + " Orion"
			known := []string{initial[0].ID}
			if variant == "bad_exclusion" {
				known = []string{}
			}
			if completed > 0 || strings.HasPrefix(variant, "deadline_raw") || variant == "deadline_summary_only" {
				branch(1, final[1].ID, final[1].Context, target, known)
			}
			filterHash := hashJSONValue([]any{nil, nil, nil, nil, []string{}})
			queryHash := hashBytes([]byte(target))
			if variant == "deadline_forged_hash" {
				queryHash = hashBytes([]byte(q.Query))
			}
			if attempted > 0 && variant != "deadline_missing_terminal" {
				disposition := "completed"
				switch {
				case interrupted:
					disposition = "deadline"
				case variant == "forged_no_result":
					disposition = "no_result"
				case variant == "forged_no_progress":
					disposition = "no_progress"
				case guardPhase == "pre_target_search":
					disposition = "search_unavailable"
				case stop == "search_degraded":
					disposition = "search_degraded"
				}
				logger.DebugContext(ctx, "recall_hop_lookup_terminal", "hop_operation", phase, "recall_id", recallID, "hop_round", 1, "hop_lookup", 1,
					"space_id", space, "version", 1, "completed", completed == 1, "disposition", disposition,
					"query_sha256", queryHash, "known_evidence_sha256", hashJSONValue(known), "filter_sha256", filterHash)
			}
			if variant == "extra_ranking" {
				branch(2, initial[0].ID, initial[0].Context, target, nil)
			}
			if completed > 0 && variant != "missing" {
				start := choice.Start
				if variant == "wrong_parent" {
					start--
				}
				targetDegraded := targetState == "failed"
				if variant == "projection_target_false_degraded" || variant == "projection_target_false_healthy" {
					targetDegraded = !targetDegraded
				}
				record("recall_hop_search", 1, 1, map[string]any{"round": 1, "lookup": 1, "remaining_lookups": 1, "filter_sha256": filterHash, "space_generation": 1,
					"clue":                map[string]any{"id": choice.Option, "evidence_id": initial[0].ID, "space_id": space, "text": choice.Text, "start": start, "end": choice.End},
					"request":             map[string]any{"query": target, "limit": 10, "topic_limit": 3, "known_evidence_ids": known},
					"target_search_state": wireTargetState, "target_degraded": targetDegraded,
					"before": []string{initial[0].ID}, "after": []string{initial[0].ID, final[1].ID},
					"recovered": []string{final[1].ID}, "displaced": []string{}})
			}
			lookupItems := items
			if variant == "dropped_stage" {
				lookupItems = lookupItems[:1]
			}
			if completed > 0 {
				rank("lookup", "", 1, lookupItems, false, []string{})
			}
			if basisReason != "" {
				basisItems := items[:completed+1]
				if variant == "no_clue_omitted_rank" {
					basisItems = basisItems[:0]
				}
				rank(hopPreAssessmentStopPhase, basisReason, completed, basisItems, false, []string{})
			}
			if rounds == 2 {
				rank("assessment", "", 1, items, false, []string{})
				if variant != "provider_no_clue_missing_physical" {
					emitAssessment(hopAssessmentPacket{Round: 2, Question: q.Query,
						Items: []hopAssessmentItem{{ID: initial[0].ID, Space: space, Text: initial[0].Context},
							{ID: final[1].ID, Space: space, Text: final[1].Context}},
						Options: []hopClue{{Option: "sufficient"}, {Option: "no_clue"},
							fixtureBoundClue(q.Query, space, initial[0], 2, 0, 0, 13, "Project Orion"),
							fixtureBoundClue(q.Query, space, final[1], 2, 1, 0, 7, "Seattle")}},
						uuid.NewString(), 1, "no_clue", "")
				}
			}
			finalItems := append([]hopItem{}, items[:completed+1]...)
			switch variant {
			case "foreign_space":
				finalItems[1].Space = uuid.NewString()
			case "wrong_text":
				finalItems[0].Hash = hashBytes([]byte(strings.TrimSpace(initial[0].Context)))
			case "wrong_order":
				finalItems[0], finalItems[1] = finalItems[1], finalItems[0]
				finalItems[0].Rank, finalItems[1].Rank = 1, 2
			}
			candidates := []string{initial[0].ID, final[1].ID}[:completed+1]
			verified := variant != "unknown_union" && stop != "deadline"
			if !verified {
				candidates = []string{}
			} else if variant == "unattributed_union" {
				candidates = append(candidates, "foreign")
			}
			rank("final", stop, completed, finalItems, verified, candidates)
			if variant == "duplicate" {
				rank("final", stop, completed, finalItems, verified, candidates)
			}
			logger.InfoContext(ctx, "recall_hop_finished", "hop_operation", phase, "recall_id", recallID, "reason", stop, "rounds", rounds, "lookups", completed, "attempted_lookups", attempted)
			logger.DebugContext(ctx, "recall_selected", "recall_id", recallID, "evidence_ids", []string{initial[0].ID, final[1].ID}[:completed+1])
			// These represent real metrics inputs to the stopped-server collector.
			identity := []slog.Attr{slog.String("tool", "recall_memory"), slog.Int("timing_version", 1), slog.String("clock", "server_monotonic"), slog.Int("statements", 1), slog.Int("sql_omitted", 0)}
			logger.LogAttrs(ctx, slog.LevelDebug, "eval_sql_intervals", append(slicesCloneAttrs(identity), slog.Any("sql_offsets_us", [][]int64{{1, 10}}))...)
			names := []string{"decode", "validation", "encode", "invoke", "evidence_recall.fusion", "provider_wait"}
			var intervals []stageInterval
			for _, name := range names {
				intervals = append(intervals, stageInterval{Stage: name, Outcome: "success", Offset: 100, Duration: 200})
			}
			intervals = append(intervals, assessed...)
			for i := 0; i < rounds; i++ {
				outcome := "success"
				if failureAtAssessment {
					outcome = "error"
					if variant == "local_deadline" {
						outcome = "deadline_exceeded"
					}
				}
				intervals = append(intervals, stageInterval{Stage: "hop_assessment", Outcome: outcome, Offset: int64(900 + i*3000), Duration: 2600})
			}
			logger.LogAttrs(ctx, slog.LevelDebug, "mcp_tool_timing", append(slicesCloneAttrs(identity), slog.Any("intervals", fixtureRuntimeIntervals(intervals)),
				slog.Int("interval_count", len(intervals)), slog.Int("elapsed_us", 10000), slog.String("application_outcome", "success"))...)
			logger.WarnContext(ctx, "protected_fixture", "detail", protectedText+secret+" "+base64.StdEncoding.EncodeToString([]byte(secret)))
			require.NotContains(t, server.String(), secret)
			require.NotContains(t, server.String(), base64.StdEncoding.EncodeToString([]byte(secret)))
			input := server.String()
			if variant == "bad_chunk" {
				// Change the declared companion length without changing the protected body hash.
				input = strings.Replace(input, `"protected_bytes":`, `"protected_bytes":1`, 1)
			}
			out := h.NewConsoleCapture(&runner, nil, protector, m.RunID)
			logs := &searchLogs{scope: scope, answers: true, split: true, hop: true, capture: out, replay: r}
			r.trialLogs = logs
			err = logReader(context.WithValue(ctx, searchLogKey{}, logs), strings.NewReader(input), out, map[string]h.UsageTotals{})
			if err == nil {
				err = r.finishTrial(ctx, report, out.Emit)
			}
			require.NotContains(t, runner.String(), secret)
			require.NotContains(t, runner.String(), base64.StdEncoding.EncodeToString([]byte(secret)))
			if !slices.Contains([]string{"ok", "unknown_union", "deadline_no_rank", "deadline_raw", "deadline_summary_only", "timeout_524", "timeout_unknown",
				"local_deadline", "input_overrun", "exact_schema_retry", "optional_reader_failed",
				"projection_initial_pending", "projection_initial_failed", "projection_target_pending", "projection_target_failed", "projection_fused_pending",
				"projection_guard_recovered", "projection_guard_assessment_recheck", "projection_guard_before_target",
				"limits_unicode", "limits_second_round", "no_clue_natural", "no_clue_after_lookup"}, variant) {
				require.Error(t, err)
				switch variant {
				case "assessment_option_omitted", "assessment_options_reordered", "assessment_option_id_changed":
					require.ErrorContains(t, err, "hop_assessment_does_not_match_exact_policy")
				case "no_clue_available", "no_clue_after_lookup_available":
					require.ErrorContains(t, err, "unproven_hop_pre_assessment_stop")
				case "no_clue_omitted_rank":
					require.ErrorContains(t, err, "incomplete_or_conflicting_hop_order_proof")
				case "initial_omitted_plan", "target_omitted_plan", "target_stale_plan", "deadline_raw_stale_plan":
					require.ErrorContains(t, err, "unbound_hop_text_plan")
				case "summary_missing_vote":
					require.ErrorContains(t, err, "invalid_hop_ranking_summary")
				case "summary_vote_disagrees", "summary_channel_count_mismatch":
					require.ErrorContains(t, err, "incomplete_or_conflicting_hop_ranking")
				case "no_clue_missing_basis", "provider_no_clue_with_basis":
					require.ErrorContains(t, err, "contradictory_hop_stop_state")
				case "provider_no_clue_missing_physical":
					require.ErrorContains(t, err, "missing_or_conflicting_hop_assessment_exchange")
				}
				require.Nil(t, report.Scores[0].Hop)
				require.NotContains(t, runner.String(), "hop_capture_verified")
				return
			}
			require.NoError(t, err)
			got := report.Scores[0]
			require.NotNil(t, got.Hop)
			require.Equal(t, len(degradations) > 0, got.Degraded)
			initialDegraded := stop == "initial_degraded"
			require.Equal(t, got.Degraded && !initialDegraded, got.Hop.OptionalDegradation)
			require.NoError(t, h.FinalizeReport(&report))
			require.Equal(t, variant != "optional_reader_failed" && !initialDegraded, report.Complete)
			require.Equal(t, len(degradations), report.Matrix[0].Degraded)
			require.Equal(t, got.Recall10, report.Matrix[0].Mean.Recall10)
			if initialDegraded {
				require.NotNil(t, got.Timing, "retain the independently captured duration")
				require.Nil(t, report.SuccessfulTimings.InitialSearch)
				require.Nil(t, report.SuccessfulTimings.ReturnedRecall)
			} else {
				require.Equal(t, 5.0, report.SuccessfulTimings.InitialSearch.P95)
				require.Equal(t, 20.0, report.SuccessfulTimings.ReturnedRecall.P95)
			}
			if got.Hop.OptionalDegradation {
				serialized := string(payload(report.Scores[0]))
				require.Contains(t, serialized, `"degraded":true`)
				require.Contains(t, serialized, `"optional_degradation":true`)
			}
			if variant == "optional_reader_failed" {
				require.False(t, got.Completed)
				require.Nil(t, report.SuccessfulTimings.TimeToAnswer)
				require.Equal(t, 25.0, report.SuccessfulTimings.TimeToFailure.P95)
			} else {
				require.Equal(t, 1.0, report.Matrix[0].Mean.EM)
				require.Equal(t, 25.0, report.SuccessfulTimings.TimeToAnswer.P95)
			}
			require.False(t, got.Hop.FirstRankChanged)
			require.Equal(t, verified, got.Hop.CandidateUnionVerified)
			require.Equal(t, int64(5000), got.Hop.InitialSearchUS)
			require.Equal(t, attempted, got.Hop.AttemptedLookups)
			require.Equal(t, completed, got.Hop.Lookups)
			require.Equal(t, stop, got.Hop.StopReason)
			require.Len(t, got.Hop.Stages, completed+1)
			require.NotNil(t, got.Hop.Assessment)
			retries := 0
			if variant == "exact_schema_retry" {
				retries = 1
			}
			require.Equal(t, rounds+retries, got.Hop.Assessment.Attempts)
			require.Equal(t, retries, got.Hop.Assessment.Retries)
			recovered := uint32(2)
			if completed == 0 {
				recovered = 0
			}
			if interrupted {
				require.Equal(t, "deadline", got.Hop.IncompleteLookup)
			} else if guardPhase == "pre_target_search" {
				require.Equal(t, "search_unavailable", got.Hop.IncompleteLookup)
			} else {
				require.Empty(t, got.Hop.IncompleteLookup)
			}
			if variant == "timeout_unknown" {
				require.Nil(t, got.Hop.Assessment.Timeouts)
			} else {
				require.NotNil(t, got.Hop.Assessment.Timeouts)
				if variant == "timeout_524" || variant == "optional_reader_failed" {
					require.Equal(t, 1, *got.Hop.Assessment.Timeouts)
				} else {
					require.Zero(t, *got.Hop.Assessment.Timeouts)
				}
			}
			require.Equal(t, []uint32{recovered}, got.Hop.RecoveredTop10)
			require.Equal(t, []uint32{0}, got.Hop.DisplacedTop10)
			require.Equal(t, []uint32{1}, got.Hop.Stages[0].Membership.Returned)
			require.Equal(t, []uint32{1 | recovered}, got.Membership.Returned)
			require.Nil(t, got.WeightReplay)
			require.Nil(t, got.TrialObservation)
			for _, private := range []string{protectedQuestion, protectedText, secondText, phase, recallID, space, corr, secret, initial[0].ID, final[1].ID} {
				require.NotContains(t, string(payload(got)), private)
			}
		})
	}
}

func fixtureBoundClue(question, space string, hit h.ReplayHit, round, slot, start, end int, text string) hopClue {
	hash := hashJSONValue([4]string{question, space, hit.ID, hashBytes([]byte(hit.Context))})
	return hopClue{Option: fmt.Sprintf("r%d_i%d_%d_%d_%s", round, slot, start, end, hash),
		ID: hit.ID, Space: space, Text: text, Start: start, End: end}
}

// Match the collector's plain scalar maps. The protected logger intentionally
// refuses arbitrary Go structs even if they could otherwise marshal to JSON.
func fixtureRuntimeIntervals(spans []stageInterval) []map[string]any {
	rows := make([]map[string]any, 0, len(spans))
	for _, span := range spans {
		row := map[string]any{"stage": span.Stage, "outcome": span.Outcome, "offset_us": span.Offset, "duration_us": span.Duration}
		if span.Exchange != "" {
			row["exchange_id"] = span.Exchange
		}
		rows = append(rows, row)
	}
	return rows
}

func slicesCloneAttrs(attrs []slog.Attr) []slog.Attr { return append([]slog.Attr{}, attrs...) }

func TestRecallHopConsoleRequiresOwnedPrivateInode(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "protected-console.log")
	owned, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	defer owned.Close()
	public, err := os.CreateTemp(parent, "other")
	require.NoError(t, err)
	defer public.Close()
	output := filepath.Join(parent, "public")
	require.NoError(t, checkPrivateConsole(output, target, owned, owned))
	require.Error(t, checkPrivateConsole(output, target, owned, public))
	require.Error(t, checkPrivateConsole(output, public.Name(), public, public))
	require.NoError(t, owned.Chmod(0644))
	require.Error(t, checkPrivateConsole(output, target, owned, owned))
	var out bytes.Buffer
	bounded := &boundedRuntimeLog{writer: &out, left: 2}
	_, err = bounded.Write([]byte("OK"))
	require.NoError(t, err)
	_, err = bounded.Write([]byte("private"))
	require.Error(t, err)
	require.True(t, bounded.exceeded)
	require.Equal(t, "OK", out.String())
}

func TestRecallHopOrderRejectsHydratedButUnselectedEvidence(t *testing.T) {
	replay := &retrievalReplay{seed: &h.RetrievalSeed{Scope: h.Scope{SpaceID: "space", Generation: 1}}}
	selected := []hopItem{{Space: "space", ID: "a", Hash: "hash-a", Rank: 1}, {Space: "space", ID: "b", Hash: "hash-b", Rank: 2}}
	step, yes := 0, true
	p := &hopRequest{}
	p.steps[0].branches = map[string]hopBranch{"space": {
		summary: hopBranchSummary{rankingSummary: rankingSummary{Generation: 1}}, selected: []string{"a", "b"}, searchState: "current",
		hydrated: map[string]string{"a": "hash-a", "b": "hash-b", "c": "hash-c"},
	}}
	rank := hopRank{Phase: "initial", Limit: 10, Lookup: &step, SearchState: "current", Items: append([]hopItem{}, selected...), UnionVerified: &yes, Candidates: []string{"a", "b", "c"},
		Spaces: []hopRankSpace{{Space: "space", Kind: "team_shared", UnionProof: &yes, Candidates: []string{"a", "b", "c"}, Selected: selected,
			SearchState: "current", RetainedSearchState: unavailableHopSearchState,
			Lookups: []hopRankLookup{{Lookup: &step, Eligible: append([]hopItem{}, selected...), SearchState: "current"}}}}}
	union, verified, err := replay.proveHopRank(p, &rank)
	require.NoError(t, err)
	require.True(t, verified)
	require.Equal(t, []string{"a", "b", "c"}, union)
	rank.Spaces[0].Lookups[0].Eligible[1] = hopItem{Space: "space", ID: "c", Hash: "hash-c", Rank: 2}
	_, _, err = replay.proveHopRank(p, &rank)
	require.Error(t, err)
}

func TestRecallHopVerifiedUnionRequiresTheCanonicalSeedSpace(t *testing.T) {
	const private = "10000000-0000-4000-8000-100000000001"
	const shared = "10000000-0000-4000-8000-100000000002"
	zero, one, yes := 0, 1, true
	scope := h.Scope{TeamID: uuid.NewString(), SpaceID: shared, Generation: 7}
	replay := &retrievalReplay{seed: &h.RetrievalSeed{Scope: scope, Canonical: map[string]h.CanonicalEvidence{}}}
	ids := make([]string, 12)
	for i := range ids {
		ids[i] = fmt.Sprintf("20000000-0000-4000-8000-%012d", i+1)
		replay.seed.Canonical[ids[i]] = h.CanonicalEvidence{SourceID: fmt.Sprintf("seed-source-%d", i), Content: "seed evidence"}
	}

	makeFrame := func(privateIDs, sharedIDs []string) (*hopRequest, *hopRank) {
		t.Helper()
		generation := map[string]int64{private: 3, shared: scope.Generation}
		req := &hopRequest{}
		req.steps[0].branches = map[string]hopBranch{}
		rank := &hopRank{Phase: "initial", Lookup: &zero, Limit: 10, SearchState: "current", Items: []hopItem{}, UnionVerified: &yes, Candidates: ids}
		for _, b := range []struct {
			space, kind string
			candidates  []string
		}{
			{private, "private", privateIDs}, {shared, "team_shared", sharedIDs},
		} {
			x := replayLogIdentity{Team: scope.TeamID, Space: b.space, Operation: "hop", Capture: b.space, Round: &zero, Lookup: &zero}
			wire := rawHopBranchFixture(x)
			wire["Generation"], wire["Expected"] = generation[b.space], generation
			wire["Pool"] = b.candidates
			wire["order"] = append([]string{}, b.candidates...)
			selected := append([]string{}, b.candidates[:min(10, len(b.candidates))]...)
			channels, fused, scores := []any{}, []any{}, []float64{}
			hydrated := map[string]string{}
			for i, id := range b.candidates {
				score := 1 / (60 + float64(i+1))
				channels = append(channels, rawHopChannel(id, scope.TeamID))
				fused = append(fused, rawHopFused(id, i+1, score))
				hydrated[id] = hashBytes([]byte(replay.seed.Canonical[id].Content))
				if i < len(selected) {
					scores = append(scores, score)
				}
			}
			if len(channels) == 0 {
				wire["weight_reason"], wire["relaxed_weight"] = "no_usable_vector", 1.
			}
			wire["vector"], wire["Fused"], wire["Hydrated"] = channels, fused, hydrated
			wire["selected"], wire["Scores"] = selected, scores
			data, err := json.Marshal(wire)
			require.NoError(t, err)
			raw, err := readHopBranch(x, data)
			require.NoError(t, err, "the raw rank, exact hashes, team and pool are self-consistent")
			req.steps[0].branches[b.space] = raw
			items := []hopItem{}
			for i, id := range selected {
				items = append(items, hopItem{Space: b.space, ID: id, Hash: hydrated[id], Rank: i + 1})
			}
			rank.Spaces = append(rank.Spaces, hopRankSpace{Space: b.space, Kind: b.kind,
				SearchState: "current", RetainedSearchState: unavailableHopSearchState,
				Lookups: []hopRankLookup{{Lookup: &zero, Eligible: items, SearchState: "current"}}, Selected: items,
				UnionProof: &yes, Candidates: append([]string{}, b.candidates...)})
		}
		// Equal branch ranks put private first; only the first ten are returned.
		for i := 0; i < 10 && len(rank.Items) < 10; i++ {
			for _, b := range rank.Spaces {
				if i < len(b.Selected) && len(rank.Items) < 10 {
					item := b.Selected[i]
					item.Rank = len(rank.Items) + 1
					rank.Items = append(rank.Items, item)
				}
			}
		}
		return req, rank
	}

	positive, positiveRank := makeFrame(nil, ids)
	require.NoError(t, replay.verifyHopSeedRankings(positive))
	union, verified, err := replay.proveHopRank(positive, positiveRank)
	require.NoError(t, err)
	require.True(t, verified, "an empty private branch does not stop measuring the seeded shared branch")
	require.Equal(t, ids, union)

	// All the claimed private rows have real canonical hashes, but solely in
	// the shared seed. The last such row would inflate the candidate union
	// despite appearing in neither branch's selected top ten.
	forged, forgedRank := makeFrame(ids[1:], ids[:1])
	tail := ids[len(ids)-1]
	require.Contains(t, forgedRank.Candidates, tail)
	require.False(t, slices.ContainsFunc(forgedRank.Items, func(item hopItem) bool { return item.ID == tail }))
	require.ErrorContains(t, replay.verifyHopSeedRankings(forged), "unbound_hop_seed_hydration_scope")
	_, verified, err = replay.proveHopRank(forged, forgedRank)
	require.ErrorContains(t, err, "unbound_hop_seed_hydration_scope")
	require.False(t, verified)

	// An attempted-only raw packet receives no candidate credit, but its
	// contradictory scope must still invalidate the capture.
	positive.stop = &hopStop{Rounds: &one, Lookups: &zero, Attempted: &one}
	positive.steps[1].branches = map[string]hopBranch{private: forged.steps[0].branches[private]}
	require.ErrorContains(t, replay.verifyHopSeedRankings(positive), "unbound_hop_seed_hydration_scope")
	positive.steps[1].branches = nil

	wrongGeneration := positive.steps[0].branches[shared]
	wrongGeneration.summary.Generation++
	wrongGeneration.expected[shared]++
	positive.steps[0].branches[shared] = wrongGeneration
	require.ErrorContains(t, replay.verifyHopSeedRankings(positive), "unbound_hop_seed_hydration_scope")
	_, verified, err = replay.proveHopRank(positive, positiveRank)
	require.ErrorContains(t, err, "unbound_hop_seed_hydration_scope")
	require.False(t, verified)
}

func TestRecallHopPreservesAuthenticatedTimingsAcrossFailedCapture(t *testing.T) {
	key := uuid.New()
	a := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), CredentialID: &key}
	scope := h.Scope{TeamID: a.TeamID.String(), OwnerID: a.OwnerID.String(), CredentialID: key.String()}
	protector := h.NewRunnerCredentialProtector("timing-canary-not-a-live-key")
	var raw, console bytes.Buffer
	log := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &raw).ContextSlog()
	m := h.Manifest{Version: 3, TrialIdentity: h.TrialIdentity{RecallTrial: "hop", ReaderPolicy: "single"}, Strategy: "generation_hop", Phase: "answers", Condition: "off", RunID: "fixture-hop"}
	qs := []h.Question{{ID: "hotpotqa:0", Query: "failed first call"}, {ID: "hotpotqa:1", Query: "valid timing only"}, {ID: "hotpotqa:2", Query: "missing SQL"}}
	r := newRetrievalReplay(m, qs)
	out := h.NewConsoleCapture(&console, nil, protector, m.RunID)
	timings := &searchLogs{split: true, hop: true, answers: true, scope: scope, replay: r, capture: out}
	r.trialLogs = timings
	report := h.NewReport(m, 0, len(qs))
	for i, q := range qs {
		correlationID := uuid.NewString()
		ctx := correlation.WithID(requestctx.WithActor(t.Context(), a), correlationID)
		call := h.MemoryCall{CorrelationID: correlationID, Tool: "recall_memory", ElapsedMS: 7,
			Arguments: map[string]any{"query": q.Query, "limit": 10, "topic_limit": 3}, Result: map[string]any{"recall_id": "rec-" + correlationID, "results": []any{}}}
		claim := &h.TrialOutcome{Version: 1}
		if i == 0 {
			call.Error, call.Result, claim.Failure = "fixture initial Recall rejected", nil, "initial_recall"
		}
		data, err := json.Marshal(map[string]any{"question_id": q.ID, "condition": "off", "correlation_id": correlationID, "call": call})
		require.NoError(t, err)
		require.NoError(t, r.Initial(data))
		neutral, actual, err := h.TrialReaderDigests(q.Query, "single", call)
		require.NoError(t, err)
		s := h.CaseScore{QuestionID: q.ID, Condition: "off", Policy: "single", Completed: i != 0, MemoryCalls: 1, InitialMS: 7, ElapsedMS: 2, FullMS: 9,
			InitialDigest: hashBytes([]byte("[]")), FirstReaderVersion: "first-reader-v1", FirstReaderDigest: neutral, ReaderVersion: "memory-calls-v1", ReaderDigest: actual, TrialOutcome: claim,
			TrialObservation: &h.Observation{QuestionID: q.ID, Condition: "off", Initial: call, Hosts: []h.HostResult{{Policy: "single", Calls: []h.MemoryCall{call}}}}}
		report.Scores = append(report.Scores, s)
		outcome, n := "success", 1
		if i == 0 {
			outcome, n = "tool_error", 0
		}
		identity := []slog.Attr{slog.String("tool", "recall_memory"), slog.Int("timing_version", 1), slog.String("clock", "server_monotonic"), slog.Int("statements", n), slog.Int("sql_omitted", 0)}
		if i == 1 {
			log.LogAttrs(ctx, slog.LevelDebug, "eval_sql_intervals", append(slicesCloneAttrs(identity), slog.Any("sql_offsets_us", [][]int64{{1, 10}}))...)
		}
		intervals := []stageInterval{}
		for _, stage := range []string{"decode", "validation", "invoke", "encode", "evidence_recall.fusion"} {
			intervals = append(intervals, stageInterval{Stage: stage, Outcome: "success", Duration: 20})
		}
		log.LogAttrs(ctx, slog.LevelDebug, "mcp_tool_timing", append(slicesCloneAttrs(identity), slog.Any("intervals", fixtureRuntimeIntervals(intervals)), slog.Int("interval_count", len(intervals)),
			slog.Int("elapsed_us", 4000), slog.String("application_outcome", outcome))...)
	}
	log.DebugContext(t.Context(), "recall_hop_ranking", "capture_state", "interrupted")
	err := logReader(context.WithValue(t.Context(), searchLogKey{}, timings), strings.NewReader(raw.String()), out, map[string]h.UsageTotals{})
	require.ErrorContains(t, err, "runtime_interrupted")
	require.Len(t, timings.preserved, 2, "only complete timing groups survive the separate capture failure")
	r.PreserveTimings(t.Context(), report)
	require.NotNil(t, report.Scores[0].Timing, "retain the authenticated failed call")
	require.Len(t, report.Scores[0].Timing.Calls, 1)
	require.False(t, report.Scores[0].Timing.Calls[0].Successful)
	require.NotNil(t, report.Scores[1].Timing, "retain the authenticated successful call")
	require.Len(t, report.Scores[1].Timing.Calls, 1)
	require.True(t, report.Scores[1].Timing.Calls[0].Successful)
	require.Nil(t, report.Scores[2].Timing)
	require.Nil(t, report.Scores[0].Membership)
	require.Nil(t, report.Scores[1].Hop)
	require.NoError(t, h.FinalizeReport(&report))
	require.False(t, report.Complete)
	require.NotNil(t, report.SuccessfulTimings)
	require.Nil(t, report.SuccessfulTimings.InitialSearch)
	require.NotNil(t, report.SuccessfulTimings.ReturnedRecall)
	require.Equal(t, 7.0, report.SuccessfulTimings.ReturnedRecall.P95)
	require.NotNil(t, report.SuccessfulTimings.TimeToFailure)
	require.Equal(t, 9.0, report.SuccessfulTimings.TimeToFailure.P95)
	require.Equal(t, 1, report.SuccessfulTimings.FailedAnswers)
}

func TestRecallHopInvalidVerdictRequiresAnActuallyInvalidCompleteChoice(t *testing.T) {
	packet := &hopAssessmentPacket{Options: []hopClue{{Option: "sufficient"}, {Option: "no_clue"}, {Option: "only-admitted-option"}}}
	wrap := func(content, finish, refusal string) []byte {
		body, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": finish,
			"message": map[string]string{"role": "assistant", "content": content, "refusal": refusal}}}})
		require.NoError(t, err)
		return body
	}
	for _, tc := range []struct {
		name, content, finish, refusal string
		invalid                        bool
	}{
		{"valid cannot be marked invalid", `{"round":1,"option":"only-admitted-option"}`, "stop", "", false},
		{"stale round", `{"round":2,"option":"only-admitted-option"}`, "stop", "", true},
		{"foreign option", `{"round":1,"option":"other"}`, "stop", "", true},
		{"null is not a round", `{"round":null,"option":"only-admitted-option"}`, "stop", "", true},
		{"extra field", `{"round":1,"option":"only-admitted-option","other":""}`, "stop", "", true},
		{"truncation is not schema verdict", `{"round":1,"option":"only-admitted-option"}`, "length", "", false},
		{"refusal is not schema verdict", `{"round":1,"option":"only-admitted-option"}`, "stop", "declined", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readWireChoice(200, "captured", wrap(tc.content, tc.finish, tc.refusal))
			require.Equal(t, tc.invalid, assessWireVerdict(hopAttempt{Round: 1, Outcome: "invalid"}, packet, got, hopHTTPReceipt{Delivered: true}, 491808))
		})
	}
}

func TestRecallHopTerminalBindsEarlierSameSpaceSelectionsAndNovelQuery(t *testing.T) {
	p := &hopRequest{}
	p.steps[0].branches = map[string]hopBranch{
		"target": {known: []string{"own-caller-filter"}, selected: []string{"seed-a", "seed-b"}},
		"other":  {selected: []string{"unrelated-other-space"}},
	}
	p.steps[1].branches = map[string]hopBranch{"target": {selected: []string{"lookup-one"}}}
	last, attempted, done := 1, 2, false
	p.stop = &hopStop{Lookups: &last, Attempted: &attempted, Reason: "deadline"}
	clue := hopClue{ID: "lookup-one", Space: "target", Option: "r2-option", Text: "Seattle"}
	q := h.Question{Query: "Where is the office?"}
	want := []string{"own-caller-filter", "seed-a", "seed-b", "lookup-one"}
	good := &hopLookupTerminal{Space: "target", Completed: &done, Disposition: "deadline",
		QueryHash: hashBytes([]byte(q.Query + " Seattle")), KnownHash: hashJSONValue(want),
		FilterHash: hashJSONValue([]any{nil, nil, nil, nil, []string{"own-caller-filter"}})}
	p.steps[2].terminal = good
	r := &retrievalReplay{}
	require.Equal(t, want, expectedHopKnown(p, "target", 2))
	seen := map[string]bool{}
	require.NoError(t, r.verifyHopLookup(q, p, 2, clue, seen))
	require.Error(t, r.verifyHopLookup(q, p, 2, clue, seen), "normalized duplicate lookups may not be attempted")
	got := *good
	p.steps[2].terminal = &got
	got.KnownHash = hashJSONValue(want[1:])
	require.Error(t, r.verifyHopLookup(q, p, 2, clue, map[string]bool{}), "original exclusions are mandatory")
	got.KnownHash = hashJSONValue(append(want, "unrelated-other-space"))
	require.Error(t, r.verifyHopLookup(q, p, 2, clue, map[string]bool{}), "another space's exclusions cannot substitute")
	p.steps[2].terminal = good
	p.steps[2].rank = &hopRank{}
	require.Error(t, r.verifyHopLookup(q, p, 2, clue, map[string]bool{}), "a typed interrupted lookup cannot fabricate a rank")
}

func TestRecallHopAssessmentTimeoutAttributionDoesNotUseOuterRecall(t *testing.T) {
	receipts := assessmentHTTPReceipts([]stageInterval{
		{Stage: "invoke", Outcome: "deadline_exceeded", Offset: 0, Duration: 1000},
		{Stage: "provider_attempt", Outcome: "success", Offset: 100, Duration: 200},
		{Stage: "assessment_http", Outcome: "success", Offset: 120, Duration: 150, Exchange: "complete"},
		{Stage: "provider_attempt", Outcome: "deadline_exceeded", Offset: 400, Duration: 200},
		{Stage: "assessment_http", Outcome: "error", Offset: 425, Duration: 150, Exchange: "typed-timeout"},
		{Stage: "embedding_http", Outcome: "deadline_exceeded", Offset: 800, Duration: 200, Exchange: "unrelated"},
	})
	require.False(t, receipts["complete"].TimedOut)
	require.True(t, receipts["typed-timeout"].TimedOut)
	require.NotContains(t, receipts, "unrelated")
}

func TestRecallHopCompletedDispositionsRequireActualNewEligibleTargetRows(t *testing.T) {
	lookup, no := 1, false
	row := hopItem{Space: "target", ID: "new-evidence", Hash: "bound-context", Rank: 1}
	step := hopRound{
		terminal: &hopLookupTerminal{Space: row.Space},
		branches: map[string]hopBranch{row.Space: {selected: []string{row.ID}, hydrated: map[string]string{row.ID: row.Hash}, searchState: "current"}},
		search:   &hopSearchReceipt{hopSearch: hopSearch{TargetState: "current", TargetDegraded: &no}},
		rank: &hopRank{SearchState: "current", SearchDegraded: &no,
			Spaces: []hopRankSpace{
				{Space: row.Space, Lookups: []hopRankLookup{{Lookup: &lookup, Eligible: []hopItem{row}}}},
			},
		}, // The globally merged cutoff need not change at all.
	}
	for _, disposition := range []string{"completed", "no_progress", "no_result"} {
		step.terminal.Disposition = disposition
		require.Equal(t, disposition == "completed", validCompletedHopLookup(step, lookup, nil))
	}
	step.terminal.Disposition = "completed"
	require.False(t, validCompletedHopLookup(step, lookup, []string{row.ID}), "known rows cannot justify progress")
	look := &step.rank.Spaces[0].Lookups[0]
	look.Eligible = []hopItem{}
	step.terminal.Disposition = "no_progress"
	require.True(t, validCompletedHopLookup(step, lookup, nil))
	step.terminal.Disposition = "no_result"
	require.False(t, validCompletedHopLookup(step, lookup, nil), "raw branch selected a row even though none survived")
	step.branches[row.Space] = hopBranch{searchState: "current"}
	require.True(t, validCompletedHopLookup(step, lookup, nil))
	step.terminal.Disposition = "completed"
	require.False(t, validCompletedHopLookup(step, lookup, nil))
	step.terminal.Disposition = "no_result"
	look.Eligible = []hopItem{row}
	require.False(t, validCompletedHopLookup(step, lookup, nil), "zero raw selected rows cannot emit an eligible result")
	look.Eligible = nil
	require.False(t, validCompletedHopLookup(step, lookup, nil), "absent lookup proof is not a proved empty result")
}

func TestRecallHopStopRequiresLegalSequenceAndIndependentMCPStatus(t *testing.T) {
	done, yes, no := 2, true, false
	rounds, attempted := 2, 2
	p := &hopRequest{stop: &hopStop{Reason: "exhausted", Rounds: &rounds, Lookups: &done, Attempted: &attempted},
		final: &hopRank{UnionVerified: &no, SearchState: "current"}}
	p.steps[0].rank = &hopRank{Items: []hopItem{{ID: "initial"}}, SearchState: "current", SearchDegraded: &no}
	verify := func(degradations []hopMCPDegradation) error {
		degraded := len(degradations) > 0
		p.final.SearchDegraded = &degraded
		optional, err := verifyHopStop(p, "current", degradations)
		require.Equal(t, len(degradations) == 1 && err == nil, optional)
		return err
	}
	for i := 1; i <= 2; i++ {
		p.steps[i].terminal = &hopLookupTerminal{Completed: &yes, Disposition: "completed"}
	}
	require.NoError(t, verify(nil))
	p.steps[1].terminal.Disposition = "no_progress"
	require.Error(t, verify(nil), "cannot continue after a terminal first lookup")
	p.steps[1].terminal.Disposition = "completed"
	p.steps[2].terminal.Disposition = "no_result"
	require.Error(t, verify(nil), "cannot exhaust with a non-progressing final lookup")
	p.stop.Reason = "no_progress"
	require.NoError(t, verify(nil))
	p.steps[2].terminal.Disposition = "search_degraded"
	p.stop.Reason = "search_degraded"
	require.Error(t, verify(nil), "protected labels cannot replace the actual returned optional degradation")
	require.NoError(t, verify([]hopMCPDegradation{{Code: "recall_hop_search_degraded", Frontier: "evidence", Optional: true}}))

	rounds, done, attempted = 1, 1, 1
	p.stop.Reason = "exhausted"
	require.Error(t, verify(nil), "a single progressing search cannot exhaust both hops")
	p.stop.Reason = "no_progress"
	require.Error(t, verify(nil), "a progressing search cannot assert no progress")
	p.stop.Reason = "no_clue"
	require.Error(t, verify(nil), "a pre-assessment no-clue stop requires the refreshed basis")
	p.preAssessmentStop = &hopRank{}
	require.NoError(t, verify(nil), "sequence accepts a basis for the independent policy proof")
	rounds++
	require.Error(t, verify(nil), "the provider-choice path cannot also claim a deterministic stop")
	p.preAssessmentStop = nil
	require.NoError(t, verify(nil), "provider-choice sequence is checked against the physical exchange")
	rounds--
	p.stop.Reason = "sufficient"
	require.Error(t, verify(nil), "sufficient requires a new assessed round")
}

func TestRecallHopLocalPostResponseDeadlineRequiresUniqueLastAssessmentAttempt(t *testing.T) {
	spans := []stageInterval{
		{Stage: "invoke", Outcome: "deadline_exceeded", Offset: 0, Duration: 1000},
		{Stage: "hop_assessment", Outcome: "deadline_exceeded", Offset: 100, Duration: 800},
		{Stage: "provider_attempt", Outcome: "success", Offset: 150, Duration: 200},
		{Stage: "assessment_http", Outcome: "success", Offset: 170, Duration: 150, Exchange: "before-repair"},
		{Stage: "provider_attempt", Outcome: "success", Offset: 400, Duration: 200},
		{Stage: "assessment_http", Outcome: "success", Offset: 425, Duration: 150, Exchange: "after-repair"},
	}
	receipts := assessmentHTTPReceipts(spans)
	require.False(t, receipts["before-repair"].LocalDeadline)
	require.Equal(t, hopHTTPReceipt{Delivered: true, LocalDeadline: true}, receipts["after-repair"])
	for _, other := range []stageInterval{
		{Stage: "hop_assessment", Outcome: "success", Offset: 100, Duration: 800},
		{Stage: "provider_attempt", Outcome: "success", Offset: 400, Duration: 200},
	} {
		ambiguous := assessmentHTTPReceipts(append(slices.Clone(spans), other))
		require.False(t, ambiguous["after-repair"].LocalDeadline, "ambiguous enclosing attribution must not attest a failed choice")
	}
}

func TestRecallHopBranchRebuildsRefinementFromExactHydratedSeed(t *testing.T) {
	round := 1
	x := replayLogIdentity{Operation: "hop", Capture: "capture", Space: "target", Team: uuid.NewString(), Round: &round, Lookup: &round}
	a, b, c, omitted := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	score := map[string]float64{a: 1. / 61, omitted: 1. / 62, b: 1. / 63, c: 1. / 64}
	frame := func(order, selected []string) map[string]any {
		scores := make([]float64, 0, len(selected))
		for _, id := range selected {
			scores = append(scores, score[id])
		}
		p := rawHopBranchFixture(x)
		p["Pool"] = []string{a, omitted, b, c}
		p["Fused"] = []any{rawHopFused(a, 1, score[a]), rawHopFused(omitted, 2, score[omitted]), rawHopFused(b, 3, score[b]), rawHopFused(c, 4, score[c])}
		p["vector"] = []any{rawHopChannel(a, x.Team), rawHopChannel(omitted, x.Team), rawHopChannel(b, x.Team), rawHopChannel(c, x.Team)}
		p["Hydrated"] = map[string]string{a: hashBytes([]byte("A")), b: hashBytes([]byte("B")), c: hashBytes([]byte("grounded span"))}
		p["Omitted"], p["order"], p["selected"], p["Scores"] = []string{omitted}, order, selected, scores
		return p
	}
	parse := func(p map[string]any) (hopBranch, error) {
		t.Helper()
		data, err := json.Marshal(p)
		require.NoError(t, err)
		return readHopBranch(x, data)
	}
	read := func(p map[string]any) error {
		_, err := parse(p)
		return err
	}
	replay := &retrievalReplay{seed: &h.RetrievalSeed{
		Scope: h.Scope{TeamID: x.Team, SpaceID: x.Space, Generation: 1},
		Canonical: map[string]h.CanonicalEvidence{
			a: {SourceID: "a", Content: "A"}, b: {SourceID: "b", Content: "B"},
			c: {SourceID: "c", Content: "grounded span"},
		},
	}}
	prove := func(p map[string]any) error {
		t.Helper()
		branch, err := parse(p)
		require.NoError(t, err, "the captured fusion, declared order and selected prefix agree")
		req := &hopRequest{}
		req.steps[round].branches = map[string]hopBranch{x.Space: branch}
		return replay.verifyHopSeedRankings(req)
	}
	original, selected := []string{a, omitted, b, c}, []string{a, b, c}
	refinedOrder, refined := []string{a, omitted, c, b}, []string{a, c, b}
	require.NoError(t, prove(frame(refinedOrder, refined)), "new term coverage promotes C; A and the unhydrated slot stay put")
	require.ErrorContains(t, prove(frame(original, selected)), "unbound_hop_refinement_order")
	require.ErrorContains(t, prove(frame([]string{omitted, a, c, b}, refined)), "unbound_hop_refinement_order",
		"unchanged selected prefix does not justify moving an unhydrated slot")
	require.ErrorContains(t, prove(frame([]string{c, omitted, a, b}, []string{c, a, b})), "unbound_hop_refinement_order",
		"the first eligible item may not be promoted away")
	matchingLeads := func(order, selected []string) map[string]any {
		p := frame(order, selected)
		p["text"] = []any{rawHopChannel(a, x.Team)}
		// The first text hit is relaxed, so Strict is still zero. Its matching
		// vector leader nevertheless short-circuits refinement.
		score := score[a] + recall.RelaxedTextWeight/61
		p["Fused"].([]any)[0] = rawHopFused(a, 1, score)
		p["Scores"].([]float64)[0] = score
		return p
	}
	require.NoError(t, prove(matchingLeads(original, selected)), "matching lexical and vector leads preserve fused order")
	require.ErrorContains(t, prove(matchingLeads(refinedOrder, refined)), "unbound_hop_refinement_order")
	for _, tc := range []struct{ order, selected []string }{
		{[]string{a, omitted, c, b}, selected},
		{original, []string{b, c}}, {original, []string{a, b}},
		{[]string{a, omitted, b, uuid.NewString()}, selected},
		{[]string{a, omitted, b, a}, selected}, {[]string{}, selected},
	} {
		require.Error(t, read(frame(tc.order, tc.selected)))
	}

	p := frame(original[:3], selected[:2])
	p["Pool"], p["Fused"] = original[:3], p["Fused"].([]any)[:3]
	delete(p["Hydrated"].(map[string]string), c)
	require.ErrorContains(t, read(p), "inexact_hop_fused_pool",
		"the same eligible recorded vector hit cannot disappear from all downstream fields")
	p = frame(original, selected)
	p["Scores"].([]float64)[1] = 1. / 61
	require.ErrorContains(t, read(p), "unbound_hop_selection_scores")
}

func TestRecallHopBranchRequiresExplicitStrictOnlyPlan(t *testing.T) {
	zero := 0
	x := replayLogIdentity{Operation: "hop", Capture: "capture", Space: "shared", Team: uuid.NewString(), Round: &zero, Lookup: &zero}
	query := "Where was Orion not registered?"
	frame := func() map[string]any {
		p := rawHopBranchFixture(x)
		p["query"], p["plan"] = query, recall.HopReplayTextPlan(query)
		p["relaxed_weight"], p["weight_reason"] = 1., "no_usable_vector"
		p["vector"], p["Fused"], p["Pool"], p["Scores"] = nil, nil, nil, nil
		p["Hydrated"], p["order"], p["selected"] = map[string]string{}, []string{}, []string{}
		return p
	}
	read := func(p map[string]any) error {
		t.Helper()
		body, err := json.Marshal(p)
		require.NoError(t, err)
		_, err = readHopBranch(x, body)
		return err
	}
	p := frame()
	plan, err := json.Marshal(p["plan"])
	require.NoError(t, err)
	require.JSONEq(t, `{"Terms":null,"Phrases":null,"Pairs":null,"Required":null}`, string(plan))
	require.NoError(t, read(p), "strict-only search still has an explicit producer-shaped plan")
	for _, value := range []any{nil, map[string]any{}, map[string]any{"Terms": nil, "Phrases": nil, "Pairs": nil}} {
		p := frame()
		p["plan"] = value
		require.ErrorContains(t, read(p), "unbound_hop_text_plan")
	}
	p = frame()
	p["Plan"] = p["plan"]
	require.ErrorContains(t, read(p), "unbound_hop_text_plan", "reject competing case-variant fields")
}

func TestRecallHopBranchBindsWeightToUsableNonKnownEvidence(t *testing.T) {
	const known = "a0000000-0000-4000-8000-000000000001"
	round := 1
	x := replayLogIdentity{Operation: "hop", Capture: "capture", Space: "target", Team: uuid.NewString(), Round: &round, Lookup: &round}
	a := uuid.NewString()
	frame := func() map[string]any {
		p := rawHopBranchFixture(x)
		p["known"], p["text"], p["vector"] = []string{known}, []any{rawHopChannel(a, x.Team)}, []any{rawHopChannel(known, x.Team)}
		p["relaxed_weight"], p["weight_reason"] = 1., "no_usable_vector"
		p["Fused"], p["Pool"] = []any{rawHopFused(a, 1, 1./61)}, []string{a}
		p["Hydrated"] = map[string]string{a: hashBytes([]byte("A"))}
		p["order"], p["selected"], p["Scores"] = []string{a}, []string{a}, []float64{1. / 61}
		return p
	}
	read := func(p map[string]any) (hopBranch, error) {
		data, err := json.Marshal(p)
		require.NoError(t, err)
		return readHopBranch(x, data)
	}
	b, err := read(frame())
	require.NoError(t, err, "only excluded Evidence in vector means the relaxed vote is full")
	require.False(t, b.degraded, "the vector channel ran even though it supplied no usable votes")

	p := frame()
	v := uuid.NewString()
	p["vector"] = []any{rawHopChannel(known, x.Team), rawHopChannel(v, x.Team)}
	p["relaxed_weight"], p["weight_reason"] = recall.RelaxedTextWeight, "usable_vector"
	p["Fused"], p["Pool"] = []any{rawHopFused(v, 2, 1./62), rawHopFused(a, 1, recall.RelaxedTextWeight/61)}, []string{v, a}
	p["Hydrated"].(map[string]string)[v] = hashBytes([]byte("V"))
	p["order"], p["selected"], p["Scores"] = []string{v, a}, []string{v, a}, []float64{1. / 62, recall.RelaxedTextWeight / 61}
	_, err = read(p)
	require.NoError(t, err, "the known row supplies no vote and does not compress the raw vector order")

	p = frame()
	p["vector"], p["VectorRun"] = nil, false
	b, err = read(p)
	require.NoError(t, err, "a lexical fallback retains the same actual vote reason")
	require.True(t, b.degraded)

	p = frame()
	p["text"], p["Pool"], p["Scores"] = nil, nil, nil
	p["Fused"], p["Hydrated"] = []any{}, map[string]string{}
	p["order"], p["selected"] = []string{}, []string{}
	_, err = read(p)
	require.NoError(t, err, "an explicitly empty eligible pool is not a missing receipt")

	for _, tc := range []struct {
		key  string
		v    any
		want string
	}{
		{"weight_reason", nil, "missing_hop_candidate_field"},
		{"relaxed_weight", nil, "missing_hop_candidate_field"},
		{"known", nil, "missing_hop_candidate_field"},
		{"weight_reason", "historical_control", "unbound_hop_relaxed_vote"},
		{"weight_reason", "usable_vector", "unbound_hop_relaxed_vote"},
		{"relaxed_weight", recall.RelaxedTextWeight, "unbound_hop_relaxed_vote"},
		{"vector", []any{map[string]string{"SourceID": known, "SourceKind": "topic"}}, "invalid_hop_evidence_channel"},
		{"text", []any{map[string]string{"SourceID": a}}, "invalid_hop_evidence_channel"},
		{"text", []any{rawHopChannel(a, x.Team), rawHopChannel(a, x.Team)}, "invalid_hop_evidence_channel"},
		{"text", []any{rawHopChannel(a, uuid.NewString())}, "unbound_hop_hit_team"},
		{"vector", []any{rawHopChannel(known, "")}, "unbound_hop_hit_team"},
		{"known", []string{strings.ToUpper(known)}, "invalid_hop_known_id"},
	} {
		p := frame()
		if tc.v == nil {
			delete(p, tc.key)
		} else {
			p[tc.key] = tc.v
		}
		_, err := read(p)
		require.ErrorContains(t, err, tc.want)
	}
}

func rawHopBranchFixture(x replayLogIdentity) map[string]any {
	return map[string]any{
		"hop_operation": x.Operation, "hop_round": *x.Round, "hop_lookup": *x.Lookup, "diagnostic_capture_id": x.Capture,
		"space_id": x.Space, "Generation": 1, "Expected": map[string]int64{x.Space: 1}, "IndexID": "locked", "IndexGeneration": 1,
		"Limit": 10, "CandidateLimit": 60, "query": "grounded span", "plan": recall.HopReplayTextPlan("grounded span"), "search_state": "current", "known": nil,
		"Strict": 0, "TextRun": true, "VectorRun": true, "text": []any{}, "Omitted": nil,
		"relaxed_weight": recall.RelaxedTextWeight, "weight_reason": "usable_vector",
	}
}

func rawHopFused(id string, rank int, score float64) map[string]any {
	return map[string]any{"ID": id, "BestBranchRank": rank, "Score": score}
}

func rawHopChannel(id, team string) map[string]string {
	return map[string]string{"SourceKind": "evidence", "SourceID": id, "TeamID": team}
}

func TestRecallHopProjectionFoldDropsOnlyInactiveLookupLineage(t *testing.T) {
	const space = "space"
	initial, targeted := 0, 1
	no := false
	p := &hopRequest{}
	p.steps[0].branches = map[string]hopBranch{space: {summary: hopBranchSummary{rankingSummary: rankingSummary{Generation: 1}},
		searchState: "current", selected: []string{"parent"}, hydrated: map[string]string{"parent": "parent_hash"}}}
	p.steps[1].branches = map[string]hopBranch{space: {summary: hopBranchSummary{rankingSummary: rankingSummary{Generation: 1}},
		searchState: "failed", selected: []string{"target"}, hydrated: map[string]string{"target": "target_hash"}}}
	p.steps[1].search = &hopSearchReceipt{Clue: hopClue{ID: "parent", Space: space}}
	replay := &retrievalReplay{seed: &h.RetrievalSeed{Scope: h.Scope{SpaceID: space, Generation: 1}}}

	// With the original parent no longer admitted, the earlier failed
	// lookup cannot vote or worsen current evidence. The stop can still
	// be attested by that earlier lookup's protected phase.
	rank := &hopRank{Phase: "final", SearchState: "current", Limit: 10, Lookup: &targeted,
		UnionVerified: &no, Candidates: []string{}, Items: []hopItem{},
		Spaces: []hopRankSpace{{Space: space, Kind: "team_shared", SearchState: "current",
			RetainedSearchState: unavailableHopSearchState, UnionProof: &no,
			Candidates: []string{}, Selected: []hopItem{},
			Lookups: []hopRankLookup{{Lookup: &initial, SearchState: "current", Eligible: []hopItem{}}}}}}
	_, _, err := replay.proveHopRank(p, rank)
	require.NoError(t, err)
	rank.SearchState, rank.Spaces[0].SearchState = "failed", "failed"
	_, _, err = replay.proveHopRank(p, rank)
	require.Error(t, err, "a discarded lineage cannot be asserted as the final state")
	rank.SearchState, rank.Spaces[0].SearchState = "current", "current"
	rank.Spaces[0].Lookups[0].SearchState = "failed"
	_, _, err = replay.proveHopRank(p, rank)
	require.Error(t, err, "scope proof cannot rewrite its raw initial projection")
}

func TestRecallHopReplayPolicyUsesFeasibleUnicodeSpansAndScopedHistory(t *testing.T) {
	one := []recall.RecallResultItem{{EvidenceID: "a", Context: "harbor"}}
	spaces := map[string]string{"a": "target"}
	check := func(want string, round int, query string, hits []recall.RecallResultItem, prior []string, excluded map[string]int) []byte {
		t.Helper()
		wire, stop, err := recall.ReplayHopPolicy(round, query, hits, spaces, prior, excluded)
		require.NoError(t, err)
		require.Equal(t, want, stop)
		return wire
	}
	atLimit, overLimit := strings.Repeat("界", 505), strings.Repeat("界", 506)
	// Six Unicode characters and a separator fit at 512, but not at 513.
	check("", 1, atLimit, one, nil, nil)
	check("query_limit", 1, overLimit, one, nil, nil)
	check("", 1, "Where?", one, nil, map[string]int{"target": 200, "other": 201})
	check("exclusion_limit", 1, "Where?", one, nil, map[string]int{"target": 201})
	check("no_clue", 2, "Where?", one, []string{" HARBOR "}, nil)
	check("no_clue", 1, overLimit, []recall.RecallResultItem{{EvidenceID: "a", Context: "— 。"}}, nil, nil)

	query := strings.Repeat("界", 500)
	long := []recall.RecallResultItem{{EvidenceID: "a",
		Context: "cedars spruce canyon forests lantern mountains oceans islands bridges marinas prairies meadow orange violets"}}
	// These long leading options exceed the query cap, but they must not
	// consume the ten allowed slots for shorter spans from the same hit.
	var packet hopAssessmentPacket
	require.NoError(t, json.Unmarshal(check("", 1, query, long, nil, nil), &packet))
	require.Len(t, packet.Options, 12)
	for _, option := range packet.Options[2:] {
		require.LessOrEqual(t, len([]rune(option.Text)), 11)
	}
}
