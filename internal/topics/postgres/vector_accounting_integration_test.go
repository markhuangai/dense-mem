//go:build integration

package postgres

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Fail exactly one repository callback. Any accidental retry reaches the real store.
type vectorAccountingFault struct {
	*Store
	failAdmission, failReport int
	admissions, reports       int
	batchID                   string
}

func (s *vectorAccountingFault) AdmitVectorExchange(ctx context.Context, c topic.MaintenanceClaim) error {
	s.batchID = c.ID
	s.admissions++
	if s.admissions == s.failAdmission {
		return &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}
	}
	return s.Store.AdmitVectorExchange(ctx, c)
}

func (s *vectorAccountingFault) RecordVectorUsage(ctx context.Context, c topic.MaintenanceClaim, tokens int64) error {
	s.reports++
	if s.reports == s.failReport {
		return &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	}
	return s.Store.RecordVectorUsage(ctx, c, tokens)
}

func checkVectorAccounting(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		admission, report, requests, storedReports int
	}{
		{"admission before dispatch", 1, 0, 0, 0},
		{"usage after HTTP 200", 0, 1, 1, 0},
		{"usage on second chunk", 0, 2, 2, 1},
		{"admission on second chunk", 2, 0, 1, 1},
		{"provider 503 then success", 0, 0, 4, 3},
		{"batched retry without usage", 0, 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := t.Context()
			_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
			require.NoError(t, err)
			changes := make([]topic.Change, 3)
			items := make([]topic.WorkDisposition, 3)
			for i := range changes {
				rec := testTopic(fmt.Sprintf("vector-accounting-%d", i))
				rec.ID = fmt.Sprintf("20000000-0000-4000-8000-%012d", i+1)
				changes[i].Record = rec
				items[i].ID = rec.ID
			}
			revalidationPublish(t, f, changes...)
			providerRetry := tc.admission == 0 && tc.report == 0
			width := 1
			if tc.name == "batched retry without usage" {
				width = len(items)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && providerRetry {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if width > 1 {
					fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1,0]},{"index":1,"embedding":[0,1,0]},{"index":2,"embedding":[0,1,0]}]}`)
					return
				}
				fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1,0]}],"usage":{"prompt_tokens":17}}`)
			}))
			defer server.Close()
			provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "fixture", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingMaxBatchItems: width, AIEmbeddingTimeoutSeconds: 5}, server.Client())
			repo := &vectorAccountingFault{Store: f.store, failAdmission: tc.admission, failReport: tc.report}
			service, _ := maintenanceServiceFixture(t, f, maintenanceSettings(t, f), nil)
			service.WithTopicEmbeddings(repo, embedding.NewRetryEmbeddingProviderWithKey(provider, nil, "fixture"), 5*time.Second)
			for range 8 {
				_, err = service.RunTurn(ctx)
				if repo.admissions > 0 {
					break
				}
				require.NoError(t, err)
			}
			require.EqualValues(t, tc.requests, calls.Load())
			if providerRetry {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, topic.ErrAccounting)
				require.ErrorIs(t, err, syscall.ECONNRESET)
			}
			require.Equal(t, max(tc.requests, tc.admission), repo.admissions)
			require.Equal(t, max(tc.storedReports, tc.report), repo.reports)
			var exchanges, reports, tokens, vectors, logical, skipped int
			require.NoError(t, f.admin.Raw(`SELECT vector_calls,vector_reports,vector_input,logical_count,skipped_count,
 (SELECT count(*) FROM topic_embeddings WHERE team_id=b.team_id) FROM topic_maintenance_batches b WHERE batch_id=?::uuid`, repo.batchID).Row().Scan(&exchanges, &reports, &tokens, &logical, &skipped, &vectors))
			require.Equal(t, min(tc.requests*width, len(items)), logical)
			if width > 1 {
				pool, err := f.admin.DB()
				require.NoError(t, err)
				n := evalharness.Native{DB: pool, Scope: evalharness.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation}}
				phase, err := n.TopicPhaseForTest(ctx)
				require.NoError(t, err)
				u := phase.Stages["topic_embedding"]
				require.NotNil(t, u)
				require.EqualValues(t, 3, u.Logical)
				require.EqualValues(t, 2, u.Requests)
				require.EqualValues(t, 1, u.Retries)
				require.EqualValues(t, 2, u.Unknown)
				n.Scope.Generation++
				other, err := n.TopicPhaseForTest(ctx)
				require.NoError(t, err)
				require.Empty(t, other.Stages)
			}
			require.Equal(t, len(items)-logical, skipped)
			require.Equal(t, tc.requests, exchanges)
			require.Equal(t, tc.storedReports, reports)
			require.Equal(t, 17*reports, tokens)
			require.NoError(t, f.store.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
				return readDispositionCalls(tx, topic.MaintenanceClaim{Kind: "topic_embedding", ID: repo.batchID, Dispositions: &items})
			}))
			if providerRetry {
				require.Equal(t, 3, vectors)
				require.Equal(t, 2, items[0].Calls)
				require.False(t, items[0].UsageAvailable)
				return
			}
			require.Zero(t, vectors)
			failed, err := service.Work(ctx, "topic_embedding", "", "failed", 0, 10)
			require.NoError(t, err)
			reasons := map[string]string{}
			for _, item := range failed.Items {
				reasons[item.ID] = item.Reason
				require.Nil(t, item.NextAt)
				require.NotNil(t, item.Attempts)
				if item.Dispatch == "attempted" {
					require.Equal(t, 1, *item.Attempts)
				} else {
					require.Zero(t, *item.Attempts)
				}
			}
			for i, item := range items {
				if i < tc.requests {
					require.Equal(t, 1, item.Calls)
				} else {
					require.Zero(t, item.Calls)
				}
				require.Equal(t, i < tc.storedReports, item.UsageAvailable)
				if i < tc.storedReports {
					require.Equal(t, "embedding_batch_blocked", reasons[item.ID])
				}
				if i+1 == tc.report {
					require.Equal(t, "accounting_unavailable", reasons[item.ID])
				}
			}
		})
	}
}
