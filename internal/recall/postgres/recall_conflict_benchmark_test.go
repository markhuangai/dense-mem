//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/recall"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// BenchmarkRecallConflictHydration measures one serial conflict read inside a
// full, single-space Recall. Keep the searchable corpus identical in both arms.
func BenchmarkRecallConflictHydration(b *testing.B) {
	for _, conflicts := range []int{0, 21} {
		b.Run(fmt.Sprintf("conflicts=%d", conflicts), func(b *testing.B) {
			f := newRecallOntologyFixture(b)
			const content = "The bounded recall citation is shared across cases."
			for i := range 21 {
				input := citedEvidenceRememberInput(f.team, f.owners[0], fmt.Sprintf("bounded-%d", i),
					content, fmt.Sprintf("The opposing citation is case %d.", i), f.space, f.generation)
				for j := range input.Evidence {
					input.Evidence[j].FragmentID = readPerformanceFixedID(fmt.Sprintf("citation-%d-%d", i, j))
					input.EvidenceSecurityResults[j].FragmentID = input.Evidence[j].FragmentID
					input.Commit.Items[j].FragmentID = input.Evidence[j].FragmentID
				}
				if conflicts == 0 {
					input.Commit.EvidenceConflictResults = nil
				}
				commitCitedEvidenceFixture(b, b.Context(), f.knowledge, input)
			}
			known := time.Now().UTC()
			for _, history := range []bool{false, true} {
				for _, fresh := range []bool{false, true} {
					b.Run(fmt.Sprintf("historical=%t/fresh=%t", history, fresh), func(b *testing.B) {
						zero := 0
						req := recall.RecallRequest{Query: "bounded", Limit: 10, TopicLimit: &zero}
						if history {
							req.KnownAt = &known
						}
						measureConflictHydration(b, f, req, fresh, min(conflicts, EvidenceConflictMaxResults))
					})
				}
			}
		})
	}
}

func measureConflictHydration(b *testing.B, f *recallOntologyFixture, req recall.RecallRequest, fresh bool, want int) {
	pool, err := f.app.DB()
	require.NoError(b, err)
	var counters readPerformanceBenchmarkCounters
	db := newReadPerformanceCountedDB(f.app.WithContext(b.Context()), &counters)
	store := newSearchFixtureStore(db, f.rls).recall
	var stage time.Duration
	var queries int64
	// The reader is called synchronously after transaction-local RLS setup.
	store.evidenceConflicts = func(ctx context.Context, tx *gorm.DB, in RecallEvidenceInput, hits []RecallEvidenceHit) ([]EvidenceConflictCaseRecord, error) {
		before := counters.statements.Load()
		start := time.Now()
		out, err := LoadRecallEvidenceConflictRecords(ctx, tx, in, hits)
		stage += time.Since(start)
		queries += counters.statements.Load() - before
		return out, err
	}
	service := recall.NewRecallService(recall.RecallDependencies{Search: store, DisableQueryEmbedding: true})
	actor := f.actor(2, "member")
	// Verify the setup statements once, without recording SQL text in timed samples.
	counters.capture = &recallQueryCapture{}
	warmup, err := service.Recall(actor, req)
	require.NoError(b, err)
	require.Len(b, warmup.Results, 1)
	require.Equal(b, readPerformanceFixedID("citation-0-0"), warmup.Results[0].EvidenceID)
	require.Len(b, warmup.Conflicts, want)
	baseline, conflictSQL := counters.snapshot(), queries
	var setup int64
	for _, statement := range counters.capture.Statements {
		if strings.Contains(statement.SQL, "set_config(") {
			setup++
		}
	}
	counters.capture = nil
	require.Equal(b, baseline.transactions, setup)
	require.Equal(b, baseline.transactions, baseline.commits)
	require.Positive(b, conflictSQL)
	if !fresh {
		for range 19 { // Twenty warmups including the setup check.
			_, err := service.Recall(actor, req)
			require.NoError(b, err)
		}
	}

	var whole, conflict, residual []time.Duration
	var failed, timedOut int
	b.ResetTimer()
	for range b.N {
		if fresh {
			// Start each request with an empty pool. Connections can still
			// be reused between transactions of that request.
			pool.SetMaxIdleConns(0)
			pool.SetMaxIdleConns(1)
			require.Zero(b, pool.Stats().OpenConnections)
		}
		ctx, cancel := context.WithTimeout(actor, 5*time.Second)
		stage, queries = 0, 0
		counters.reset()
		start := time.Now()
		got, err := service.Recall(ctx, req)
		elapsed := time.Since(start)
		cancel()
		if err != nil {
			failed++
			if errors.Is(err, context.DeadlineExceeded) {
				timedOut++
			}
			b.Errorf("Recall failed: %v", err)
			continue
		}
		require.Equal(b, warmup.Results, got.Results)
		require.Equal(b, warmup.Conflicts, got.Conflicts)
		require.Equal(b, baseline, counters.snapshot())
		require.Equal(b, conflictSQL, queries)
		require.Positive(b, stage)
		require.LessOrEqual(b, stage, elapsed)
		whole = append(whole, elapsed)
		conflict = append(conflict, stage)
		residual = append(residual, elapsed-stage)
	}
	b.StopTimer()
	b.ReportMetric(float64(failed), "failures")
	b.ReportMetric(float64(timedOut), "timeouts")
	if len(whole) == 0 {
		return
	}
	b.ReportMetric(float64(setup), "setup-sql/op")
	b.ReportMetric(float64(baseline.statements-setup), "nonsetup-sql/op")
	b.ReportMetric(float64(conflictSQL), "conflict-sql/op")
	report := func(name string, samples []time.Duration) time.Duration {
		slices.Sort(samples)
		median, tail := samples[(len(samples)-1)/2], samples[(95*len(samples)-1)/100]
		b.ReportMetric(float64(median)/float64(time.Millisecond), name+"-p50-ms")
		b.ReportMetric(float64(tail)/float64(time.Millisecond), name+"-p95-ms")
		return tail
	}
	total := report("call", whole)
	report("conflict", conflict)
	bound := total - report("residual", residual)
	b.ReportMetric(float64(bound)/float64(time.Millisecond), "bound-p95-ms")
	b.ReportMetric(100*float64(bound)/float64(total), "bound-p95-%")
}
