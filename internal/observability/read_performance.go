package observability

import (
	"context"
	"errors"
	"maps"
	"sync"
	"time"
)

type ReadOperation string

const (
	ReadOperationEvidenceRecall ReadOperation = "evidence_recall"

	ReadOperationSearchContract  ReadOperation = "search_contract"
	ReadOperationSearchReadiness ReadOperation = "search_readiness"
	ReadOperationFullTextSearch  ReadOperation = "full_text_search"
	ReadOperationVectorSearch    ReadOperation = "vector_search"
)

type ReadStage string

const (
	ReadStageTotal            ReadStage = "total"
	ReadStageContract         ReadStage = "contract"
	ReadStageReadiness        ReadStage = "readiness"
	ReadStageFullText         ReadStage = "full_text"
	ReadStageVector           ReadStage = "vector"
	ReadStageExpansion        ReadStage = "expansion"
	ReadStageFusion           ReadStage = "fusion"
	ReadStageHydration        ReadStage = "hydration"
	ReadStageSelection        ReadStage = "selection"
	ReadStageConflicts        ReadStage = "conflicts"
	ReadStageSearchState      ReadStage = "search_state"
	ReadStageTransactionSetup ReadStage = "transaction_setup"
)

type ReadOutcome string

const (
	ReadOutcomeSuccess          ReadOutcome = "success"
	ReadOutcomeError            ReadOutcome = "error"
	ReadOutcomeCancellation     ReadOutcome = "cancellation"
	ReadOutcomeDeadlineExceeded ReadOutcome = "deadline_exceeded"
)

type readPerformanceContextKey struct{}

type readStatementKey struct {
	operation ReadOperation
	stage     ReadStage
}

// ReadPerformanceMetrics is an optional, bounded telemetry surface for
// complete Search and Recall reads.
type ReadPerformanceMetrics interface {
	ObserveReadStage(operation ReadOperation, stage ReadStage, outcome ReadOutcome, duration time.Duration, items int)
	IncReadSQLStatement(operation ReadOperation, stage ReadStage)
}

type readPerformanceContext struct {
	recorder  ReadPerformanceMetrics
	operation ReadOperation
	stage     ReadStage
}

type ReadStageObservation struct {
	call      *MCPCall
	recorder  ReadPerformanceMetrics
	operation ReadOperation
	stage     ReadStage
	started   time.Time
}

func (observation ReadStageObservation) Active() bool {
	return !observation.started.IsZero()
}

// WithReadPerformance attaches a read recorder without changing the required
// DiscoverabilityMetrics contract.
func WithReadPerformance(ctx context.Context, metrics DiscoverabilityMetrics) context.Context {
	if ctx == nil || metrics == nil {
		return ctx
	}
	recorder, ok := metrics.(ReadPerformanceMetrics)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, readPerformanceContextKey{}, &readPerformanceContext{recorder: recorder})
}

// StartReadStage scopes statement attribution and returns a completion receipt
// for the full stage, including row decoding and final row-error checks.
func StartReadStage(ctx context.Context, operation ReadOperation, stage ReadStage) (context.Context, ReadStageObservation) {
	if ctx == nil {
		return ctx, ReadStageObservation{}
	}
	parent, _ := ctx.Value(readPerformanceContextKey{}).(*readPerformanceContext)
	call, _ := ctx.Value(mcpTimingKey{}).(*MCPCall)
	if parent == nil {
		if call == nil || !call.detail {
			return ctx, ReadStageObservation{}
		}
		parent = &readPerformanceContext{}
	}
	if operation == "" {
		operation = parent.operation
	}
	if !validReadOperation(operation) || !validReadStage(stage) {
		return ctx, ReadStageObservation{}
	}
	scoped := *parent
	scoped.operation = operation
	scoped.stage = stage
	stageCtx := context.WithValue(ctx, readPerformanceContextKey{}, &scoped)
	return stageCtx, ReadStageObservation{call: call,
		recorder:  parent.recorder,
		operation: operation,
		stage:     stage,
		started:   time.Now(),
	}
}

func (observation ReadStageObservation) Finish(err error, items int) {
	if observation.started.IsZero() {
		return
	}
	if items < 0 {
		items = 0
	}
	end := time.Now()
	outcome := readOutcome(err)
	if observation.call != nil {
		observation.call.record(string(observation.operation)+"."+string(observation.stage), string(outcome), observation.started, end)
	}
	if observation.recorder == nil {
		return
	}
	observation.recorder.ObserveReadStage(
		observation.operation,
		observation.stage,
		outcome,
		end.Sub(observation.started),
		items,
	)
}

// RecordReadSQLStatement attributes one GORM statement to the innermost read
// stage. Transaction begin and commit calls do not pass through GORM Trace.
func RecordReadSQLStatement(ctx context.Context) {
	if ctx == nil {
		return
	}
	scope, ok := ctx.Value(readPerformanceContextKey{}).(*readPerformanceContext)
	if !ok || scope == nil || scope.recorder == nil || scope.operation == "" || scope.stage == "" {
		return
	}
	scope.recorder.IncReadSQLStatement(scope.operation, scope.stage)
}

func readOutcome(err error) ReadOutcome {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ReadOutcomeDeadlineExceeded
	case errors.Is(err, context.Canceled):
		return ReadOutcomeCancellation
	case err != nil:
		return ReadOutcomeError
	default:
		return ReadOutcomeSuccess
	}
}

func validReadOperation(operation ReadOperation) bool {
	switch operation {
	case ReadOperationEvidenceRecall,
		ReadOperationSearchContract, ReadOperationSearchReadiness,
		ReadOperationFullTextSearch, ReadOperationVectorSearch:
		return true
	default:
		return false
	}
}

func validReadStage(stage ReadStage) bool {
	switch stage {
	case ReadStageTotal, ReadStageContract, ReadStageReadiness,
		ReadStageFullText, ReadStageVector, ReadStageExpansion,
		ReadStageFusion, ReadStageHydration, ReadStageSelection,
		ReadStageConflicts, ReadStageSearchState, ReadStageTransactionSetup:
		return true
	default:
		return false
	}
}

func validReadOutcome(outcome ReadOutcome) bool {
	switch outcome {
	case ReadOutcomeSuccess, ReadOutcomeError, ReadOutcomeCancellation, ReadOutcomeDeadlineExceeded:
		return true
	default:
		return false
	}
}

// ReadTimings also records stages when the optional metrics exporter is disabled.
type ReadTimings struct {
	mu         sync.Mutex
	parent     ReadPerformanceMetrics
	stages     map[string]int64
	statements int
}

func WithReadTimings(ctx context.Context) (context.Context, *ReadTimings) {
	t := &ReadTimings{stages: map[string]int64{}}
	if previous, ok := ctx.Value(readPerformanceContextKey{}).(*readPerformanceContext); ok {
		t.parent = previous.recorder
	}
	return context.WithValue(ctx, readPerformanceContextKey{}, &readPerformanceContext{recorder: t}), t
}
func (t *ReadTimings) ObserveReadStage(op ReadOperation, stage ReadStage, outcome ReadOutcome, d time.Duration, n int) {
	t.mu.Lock()
	t.stages[string(op)+"."+string(stage)+"."+string(outcome)] += d.Microseconds()
	t.mu.Unlock()
	if t.parent != nil {
		t.parent.ObserveReadStage(op, stage, outcome, d, n)
	}
}
func (t *ReadTimings) IncReadSQLStatement(op ReadOperation, stage ReadStage) {
	t.mu.Lock()
	t.statements++
	t.mu.Unlock()
	if t.parent != nil {
		t.parent.IncReadSQLStatement(op, stage)
	}
}
func (t *ReadTimings) Durations() map[string]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.stages)
}
func (t *ReadTimings) Statements() int { t.mu.Lock(); defer t.mu.Unlock(); return t.statements }
