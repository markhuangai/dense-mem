//go:build integration

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/observability"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type expiredVectorPublication struct{ *Store }

func (s expiredVectorPublication) CompleteTopicEmbeddingBatch(ctx context.Context, turn topic.MaintenanceTurn, batch topic.TopicEmbeddingBatch, result semantic.Result) (int, error) {
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	return s.Store.CompleteTopicEmbeddingBatch(expired, turn, batch, result)
}

func checkDeletedVectorUsage(t *testing.T) {
	for _, mode := range []string{"late", "expired", "released"} {
		t.Run(mode, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := topic.WithTopicEmbeddingStage(t.Context())
			_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
			require.NoError(t, err)
			revalidationPublish(t, f, topic.Change{Record: testTopic("pending-vector")})
			window := maintenanceWindow(t, f, maintenanceSettings(t, f))
			turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
			require.NoError(t, err)
			require.NotNil(t, batch)
			require.Len(t, batch.Topics, 1)
			ok, err := f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, time.Now(), batch)
			require.NoError(t, err)
			require.True(t, ok)
			claim := *batch.Claim
			// The first exchange had no usage report. Only its serial retry
			// can still deliver one when deletion commits.
			require.NoError(t, f.store.AdmitVectorExchange(ctx, claim))
			require.NoError(t, f.store.AdmitVectorExchange(ctx, claim))
			if mode == "released" {
				require.NoError(t, f.admin.Exec(`WITH pairing AS (
 INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(gen_random_uuid(),'source','{}',now()) RETURNING id
 ), job AS (
 INSERT INTO team_transfer_jobs(id,team_id,pairing_id,direction,phase,expires_at,body)
 SELECT gen_random_uuid(),?,id,'source','completed',now(),'{}' FROM pairing RETURNING id,team_id)
 INSERT INTO team_transfer_fences(team_id,job_id,direction,state) SELECT team_id,id,'source','released' FROM job`, f.team).Error)
			}
			repo := accesspg.NewTeamRepository(f.app, f.rls).WithTeamMemoryPurger(privacy.NewPrivateMemoryRepository(f.app, f.rls))
			_, err = repo.DeleteLocal(ctx, uuid.MustParse(f.team), audit.Entry{ID: uuid.NewString(), ProfileID: &f.team, EntityID: f.team,
				Timestamp: time.Now().UTC(), ActorRole: "control", Operation: "DELETE", EntityType: "team", Metadata: []byte("{}"), CorrelationID: uuid.NewString()})
			require.NoError(t, err)
			stale := claim
			stale.LeaseToken = uuid.NewString()
			require.ErrorIs(t, f.store.RecordVectorUsage(ctx, stale, 100), topic.ErrLeaseLost)
			if mode == "expired" {
				require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_batches SET lease_until=now()-interval '1 second' WHERE batch_id=?", claim.ID).Error)
			}
			var expected int64
			if mode == "late" {
				require.NoError(t, f.store.RecordVectorUsage(ctx, claim, 17))
				expected = 17
			}
			require.ErrorIs(t, f.store.RecordVectorUsage(ctx, claim, 17), topic.ErrLeaseLost)
			require.ErrorIs(t, f.store.AdmitVectorExchange(ctx, claim), topic.ErrLeaseLost)
			item := batch.Topics[0]
			result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model,
				Embeddings: []semantic.Embedding{{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{1, 0, 0}}}}
			_, err = f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
			require.ErrorIs(t, err, topic.ErrLeaseLost)
			var valid bool
			require.NoError(t, f.admin.Raw(`SELECT status='lost' AND shared_space_id IS NULL AND vector_input=$1
 AND vector_calls=2 AND vector_reports=CASE WHEN $1>0 THEN 1 ELSE 0 END
 AND vector_exchanges=CASE WHEN $2 THEN '[{"pending":true}]'::jsonb ELSE '[]'::jsonb END
 FROM topic_maintenance_batches WHERE batch_id=$3`, expected, mode == "expired", claim.ID).Row().Scan(&valid))
			require.True(t, valid)
		})
	}
}

func TestTopicEmbeddingBackfillRevisionAndScopeFences(t *testing.T) {
	t.Run("deleted team usage", checkDeletedVectorUsage)
	t.Run("vector accounting", checkVectorAccounting)
	t.Run("full vector reservation with a competing team", checkVectorReservation)
	t.Run("publication timeout does not replay successful HTTP", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		revalidationPublish(t, f, topic.Change{Record: testTopic("publication-timeout")})
		settings := maintenanceSettings(t, f)
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1,0]}],"usage":{"prompt_tokens":33,"total_tokens":33}}`)
		}))
		defer server.Close()
		service, _ := maintenanceServiceFixture(t, f, settings, nil)
		provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "fixture", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5}, server.Client())
		service.WithTopicEmbeddings(expiredVectorPublication{f.store}, provider, 5*time.Second)
		for range 8 {
			_, err = service.RunTurn(ctx)
			if calls.Load() > 0 {
				break
			}
			require.NoError(t, err)
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		page, err := service.Work(ctx, "topic_embedding", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Nil(t, page.Items[0].NextAt)
		require.Equal(t, "publication_unconfirmed", page.Items[0].Reason)
		drainMaintenance(t, service)
		require.EqualValues(t, 1, calls.Load())
	})
	t.Run("held first page cannot starve a later vector", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := topic.WithTopicEmbeddingStage(t.Context())
		_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		for start := 0; start < 257; start += topic.MaxChanges {
			var changes []topic.Change
			for i := start; i < min(257, start+topic.MaxChanges); i++ {
				rec := testTopic(fmt.Sprintf("vector-%d", i))
				rec.ID = fmt.Sprintf("10000000-0000-4000-8000-%012d", i)
				changes = append(changes, topic.Change{Record: rec})
			}
			revalidationPublish(t, f, changes...)
		}
		window := maintenanceWindow(t, f, maintenanceSettings(t, f))
		now := time.Now()
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, now, 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
		require.NoError(t, err)
		require.Len(t, batch.Topics, 256)
		admitted, err := f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, now, batch)
		require.NoError(t, err)
		require.True(t, admitted)
		for _, item := range batch.Topics {
			batch.Claim.Participants = append(batch.Claim.Participants, item.ID)
		}
		require.NoError(t, f.store.AdmitVectorExchange(ctx, *batch.Claim))
		batch.Claim.Failures = map[string]topic.WorkFailure{"": {Reason: "provider_server_error", Transient: true, RetryAfter: 5 * time.Minute}}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, "provider_server_error", now))
		turn, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		next, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
		require.NoError(t, err)
		require.Len(t, next.Topics, 1)
		require.Equal(t, "10000000-0000-4000-8000-000000000256", next.Topics[0].ID)
	})

	for _, recoverThird := range []bool{false, true} {
		t.Run(fmt.Sprintf("HTTP outages with restart recover=%t", recoverThird), func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := t.Context()
			_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
			require.NoError(t, err)
			revalidationPublish(t, f, topic.Change{Record: testTopic("retry-http")})
			settings := maintenanceSettings(t, f)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 3 && recoverThird {
					fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1,0]}],"usage":{"prompt_tokens":33,"total_tokens":33}}`)
					return
				}
				if recoverThird && calls.Load() == 1 {
					w.Header().Set("Retry-After", "180")
				}
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error":{"code":"service_unavailable"}}`)
			}))
			defer server.Close()
			for attempt := 1; attempt <= 3; attempt++ {
				var trace bytes.Buffer
				root := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("fixture-provider-token"), &trace)
				sink := &dispositionLogSink{}
				require.NoError(t, root.AttachSink(sink))
				service, _ := loggedMaintenanceFixture(t, f, settings, nil, root.Slog())
				provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "fixture", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5}, server.Client())
				if recoverThird && attempt == 1 {
					// The production wrapper waits on Retry-After beyond its own deadline.
					service.WithTopicEmbeddings(f.store, embedding.NewRetryEmbeddingProviderWithKey(provider, nil, "fixture"), time.Second)
				} else {
					service.WithTopicEmbeddings(f.store, provider, 5*time.Second)
				}
				for range 8 {
					_, err = service.RunTurn(ctx)
					if int(calls.Load()) >= attempt {
						break
					}
					require.NoError(t, err)
				}
				require.EqualValues(t, attempt, calls.Load())
				page, pageErr := service.Work(ctx, "topic_embedding", "", "failed", 0, 10)
				require.NoError(t, pageErr)
				if attempt == 3 && recoverThird {
					require.NoError(t, err)
					require.Empty(t, page.Items)
					break
				}
				require.Error(t, err)
				require.Len(t, page.Items, 1)
				item := page.Items[0]
				require.Equal(t, attempt, *item.Attempts)
				require.Equal(t, "provider_server_error", item.Reason)
				severity := "WARN"
				if attempt == 3 {
					severity = "ERROR"
				}
				var levels []string
				for _, line := range bytes.Split(bytes.TrimSpace(trace.Bytes()), []byte("\n")) {
					var event map[string]any
					require.NoError(t, json.Unmarshal(line, &event))
					if event["msg"] == "topic_maintenance.item_disposition" {
						levels = append(levels, fmt.Sprint(event["level"]))
					}
				}
				require.Equal(t, []string{severity}, levels)
				levels = nil
				sink.mu.Lock()
				for _, record := range sink.records {
					if record.Message == "topic_maintenance.item_disposition" {
						levels = append(levels, record.Severity)
					}
				}
				sink.mu.Unlock()
				require.Equal(t, []string{severity}, levels)
				// Runnable covers every stage. Let unrelated work finish first.
				drainMaintenance(t, service)
				status, statusErr := service.Status(ctx)
				require.NoError(t, statusErr)
				require.False(t, status.Runnable)
				require.False(t, status.CoverageComplete)
				require.EqualValues(t, attempt, calls.Load())
				restarted, _ := maintenanceServiceFixture(t, f, settings, nil)
				fresh := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "fixture", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5}, server.Client())
				restarted.WithTopicEmbeddings(f.store, fresh, 5*time.Second)
				drainMaintenance(t, restarted)
				require.EqualValues(t, attempt, calls.Load(), "restart must respect both future deadlines and exhausted retries")
				if attempt < 3 {
					delay := time.Minute
					if recoverThird {
						delay = 3 * time.Minute
					}
					if attempt == 2 {
						delay = 4 * time.Minute
					}
					require.NotNil(t, item.NextAt)
					require.Equal(t, delay, item.NextAt.Sub(*item.UpdatedAt))
					require.NotNil(t, item.Embedding)
					require.Equal(t, 3, item.Embedding.Dimensions)
					require.Equal(t, "fixture-embedding", item.Embedding.Model)
					var early, due bool
					require.NoError(t, f.admin.Raw("SELECT "+workDueBy+"?::timestamptz),"+workDueBy+"?::timestamptz) FROM topic_maintenance_work w WHERE batch_id=?::uuid", item.NextAt.Add(-time.Microsecond), *item.NextAt, item.BatchID).Row().Scan(&early, &due))
					require.False(t, early)
					require.True(t, due)
					require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_work SET next_at=statement_timestamp() WHERE batch_id=?::uuid", item.BatchID).Error)
				} else {
					require.Nil(t, item.NextAt)
				}
			}
		})
	}
	t.Run("a sibling failure does not discard an admitted vector", func(t *testing.T) {
		f := newOrganizationFixture(t)
		other := maintenanceOtherTeam(t, f)
		ctx := topic.WithTopicEmbeddingStage(t.Context())
		_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		revalidationPublish(t, f, topic.Change{Record: testTopic("first-team")})
		revalidationPublish(t, other, topic.Change{Record: testTopic("second-team")})
		window := maintenanceWindow(t, f, concurrencyConfig(t, f, 2, 1))
		admit := func() (*topic.MaintenanceTurn, *topic.TopicEmbeddingBatch) {
			t.Helper()
			turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
			require.NoError(t, err)
			require.NotNil(t, batch)
			require.Len(t, batch.Topics, 1)
			ok, err := f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, time.Now(), batch)
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, f.store.AdmitVectorExchange(ctx, *batch.Claim))
			return turn, batch
		}
		turn, batch := admit()
		sibling, failed := admit()
		require.Equal(t, turn.RunID, sibling.RunID)
		require.NotEqual(t, turn.TeamID, sibling.TeamID)
		failed.Claim.Failures = map[string]topic.WorkFailure{"": {Reason: "embedding_input_rejected"}}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *failed.Claim, topic.OrganizationResult{}, "embedding_input_rejected", time.Now()))
		require.NoError(t, f.store.RecordMaintenanceFailure(ctx, sibling.RunID, "topic_embedding_failed", time.Now()))
		item := batch.Topics[0]
		result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model, Embeddings: []semantic.Embedding{{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{1, 0, 0}}}}
		count, err := f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, "", time.Now()))
		var persisted int
		require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid AND topic_id=?::uuid AND topic_version=? AND embedding_contract_id=?::uuid", turn.TeamID, item.ID, item.Version, batch.Fence.EmbeddingContractID).Row().Scan(&persisted))
		require.Equal(t, 1, persisted)
		var status, code string
		require.NoError(t, f.admin.Raw("SELECT status,failure_code FROM topic_maintenance_runs WHERE run_id=?::uuid", turn.RunID).Row().Scan(&status, &code))
		require.Equal(t, "incomplete", status)
		require.Equal(t, "topic_embedding_failed", code)
		page, err := f.store.ListTopicWork(ctx, "topic_embedding", turn.RunID, "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, failed.Topics[0].ID, page.Items[0].ID)
		next, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		if next != nil {
			pending, err := f.store.ReadTopicEmbeddingBatch(ctx, *next)
			require.NoError(t, err)
			require.Nil(t, pending)
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *next))
		}
	})
	for _, reason := range []string{"embedding_input_rejected", "provider_response_invalid", "provider_contract_rejected"} {
		t.Run("only the failing vector chunk reports "+reason, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := t.Context()
			_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
			require.NoError(t, err)
			var ids []string
			var changes []topic.Change
			for i := range 3 {
				rec := testTopic(fmt.Sprintf("chunk-%d", i))
				rec.ID = fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1)
				ids = append(ids, rec.ID)
				changes = append(changes, topic.Change{Record: rec})
			}
			revalidationPublish(t, f, changes...)
			var calls atomic.Int32
			hashes := make(chan string, 10)
			retry := reason == "provider_contract_rejected"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
					return
				}
				hashes <- fmt.Sprintf("%x", sha256.Sum256(body))
				n := calls.Add(1)
				if n == 1 && retry {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if n == 1 || (n == 2 && retry) {
					fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1,0]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`)
					return
				}
				if reason == "provider_response_invalid" {
					fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,1]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`)
					return
				}
				if retry {
					w.WriteHeader(http.StatusUnprocessableEntity)
					return
				}
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				fmt.Fprint(w, `{"error":{"code":"input_too_large"}}`)
			}))
			defer server.Close()
			provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: "fixture", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingMaxBatchItems: 1, AIEmbeddingTimeoutSeconds: 5}, server.Client())
			service, _ := maintenanceServiceFixture(t, f, maintenanceSettings(t, f), nil)
			service.WithTopicEmbeddings(f.store, embedding.NewRetryEmbeddingProviderWithKey(provider, nil, "fixture"), 5*time.Second)
			for range 8 {
				_, err = service.RunTurn(ctx)
				if calls.Load() > 0 {
					break
				}
				require.NoError(t, err)
			}
			require.Error(t, err)
			firstCalls := 1
			if retry {
				firstCalls++
			}
			require.EqualValues(t, firstCalls+1, calls.Load())
			page, err := service.Work(ctx, "topic_embedding", "", "failed", 0, 10)
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			var stored pq.StringArray
			require.NoError(t, f.admin.Raw(`SELECT ARRAY(SELECT e->'request_identity'->>'request_hash' FROM jsonb_array_elements(vector_exchanges) WITH ORDINALITY AS x(e,n)
 WHERE e->'request_identity'->>'provider'='openai' AND e->'request_identity'->>'model'='fixture-embedding' ORDER BY n)
 FROM topic_maintenance_batches WHERE batch_id=?::uuid`, page.Items[0].BatchID).Row().Scan(&stored))
			require.Len(t, stored, firstCalls+1)
			for _, hash := range stored {
				require.Equal(t, <-hashes, hash)
			}
			require.NotEqual(t, stored[0], stored[firstCalls])
			if retry {
				require.Equal(t, stored[0], stored[1])
			}
			reasons := map[string]string{}
			for _, item := range page.Items {
				reasons[item.ID] = item.Reason
				require.Equal(t, 1, *item.Attempts)
				require.Nil(t, item.NextAt)
				if item.ID == ids[0] {
					require.Contains(t, item.Remedy, "blocked publication")
				} else {
					require.NotEmpty(t, item.Remedy)
					if retry {
						require.Equal(t, "attempted", item.Dispatch)
						require.Contains(t, item.Remedy, "model, dimensions and request contract")
					}
				}
			}
			require.Equal(t, map[string]string{ids[0]: "embedding_batch_blocked", ids[1]: reason}, reasons)
			items := []topic.WorkDisposition{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}
			require.NoError(t, f.store.readMaintenanceSystem(ctx, func(tx *gorm.DB) error {
				return readDispositionCalls(tx, topic.MaintenanceClaim{Kind: "topic_embedding", ID: page.Items[0].BatchID, Dispositions: &items})
			}))
			require.Equal(t, firstCalls, items[0].Calls)
			require.Equal(t, !retry, items[0].UsageAvailable, "the 503 exchange reported no usage")
			require.Equal(t, 1, items[1].Calls)
			require.Equal(t, reason == "provider_response_invalid", items[1].UsageAvailable)
			require.Zero(t, items[2].Calls)
			require.False(t, items[2].UsageAvailable)
			pending, err := service.Work(ctx, "topic_embedding", "", "pending", 0, 10)
			require.NoError(t, err)
			require.Len(t, pending.Items, 1)
			require.Equal(t, ids[2], pending.Items[0].ID)
			require.Nil(t, pending.Items[0].Attempts)
		})
	}
	t.Run("only dispatched chunks consume the allowance", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := topic.WithTopicEmbeddingStage(t.Context())
		_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		revalidationPublish(t, f, topic.Change{Record: testTopic("first-chunk")}, topic.Change{Record: testTopic("second-chunk")})
		window := maintenanceWindow(t, f, maintenanceSettings(t, f))
		now := time.Now().UTC()
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, now, 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
		require.NoError(t, err)
		require.Len(t, batch.Topics, 2)
		admitted, err := f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, now, batch)
		require.NoError(t, err)
		require.True(t, admitted)
		// A capacity timeout before the first exchange must not create a hold.
		batch.Claim.Failures = map[string]topic.WorkFailure{"": {Reason: "provider_timeout", Transient: true}}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, "provider_timeout", now))
		var calls, holds int
		require.NoError(t, f.admin.Raw(`SELECT vector_calls,(SELECT count(*) FROM topic_maintenance_work WHERE batch_id=?::uuid) FROM topic_maintenance_batches WHERE batch_id=?::uuid`, batch.Claim.ID, batch.Claim.ID).Row().Scan(&calls, &holds))
		require.Zero(t, calls)
		require.Zero(t, holds)
		now = time.Now().UTC()
		turn, err = f.store.ClaimMaintenanceTurn(ctx, window.ID, now, 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		batch, err = f.store.ReadTopicEmbeddingBatch(ctx, *turn)
		require.NoError(t, err)
		require.NotNil(t, batch)
		require.Len(t, batch.Topics, 2)
		admitted, err = f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, now, batch)
		require.NoError(t, err)
		require.True(t, admitted)
		status, err := f.store.MaintenanceStatus(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 2, status.Work.MissingVectors)
		active, err := f.store.ListTopicWork(ctx, "topic_embedding", "", "pending", 0, 10)
		require.NoError(t, err)
		require.Len(t, active.Items, 2)
		for _, item := range active.Items {
			require.Equal(t, "active", item.State)
			require.Equal(t, batch.Claim.ID, item.BatchID)
		}
		require.False(t, status.CoverageComplete)
		teamStatus, err := f.store.TeamTopicStatus(f.actor(0, "manager"), f.team)
		require.NoError(t, err)
		require.EqualValues(t, 2, teamStatus.Work.MissingVectors)
		require.False(t, teamStatus.CoverageComplete)
		batch.Claim.Participants = []string{batch.Topics[0].ID}
		require.NoError(t, f.store.AdmitVectorExchange(ctx, *batch.Claim))
		batch.Claim.Failures = map[string]topic.WorkFailure{"": {Reason: "provider_server_error", Transient: true}}
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, "provider_server_error", now))
		page, err := f.store.ListTopicWork(ctx, "topic_embedding", "", "pending", 0, 25)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, batch.Topics[1].ID, page.Items[0].ID)
		_, err = f.store.ListTopicWork(f.actor(0, "manager"), "topic_embedding", "", "failed", 0, 10)
		require.ErrorIs(t, err, topic.ErrUnauthorized)
		require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_work SET next_at=now()-interval '1 second' WHERE batch_id=?::uuid", batch.Claim.ID).Error)
		for _, sent := range []bool{false, true} {
			next, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, next)
			retry, err := f.store.ReadTopicEmbeddingBatch(ctx, *next)
			require.NoError(t, err)
			require.Len(t, retry.Topics, 2)
			ok, err := f.store.ClaimTopicEmbeddings(ctx, *next, window.ID, time.Now(), retry)
			require.NoError(t, err)
			require.True(t, ok)
			if sent {
				retry.Claim.Participants = []string{retry.Topics[0].ID}
				require.NoError(t, f.store.AdmitVectorExchange(ctx, *retry.Claim))
				require.NoError(t, f.store.RecordVectorUsage(ctx, *retry.Claim, 17))
				nextChunk := *retry.Claim
				nextChunk.Participants = []string{retry.Topics[1].ID}
				interruptAdmissionCommit(t, f, func(store *Store, ctx context.Context) error {
					return store.AdmitVectorExchange(ctx, nextChunk)
				}, func(c *assert.CollectT) {
					var calls int
					assert.NoError(c, f.admin.Raw("SELECT vector_calls FROM topic_maintenance_batches WHERE batch_id=?::uuid", nextChunk.ID).Row().Scan(&calls))
					assert.Equal(c, 2, calls)
				})
				var calls, tokens int
				require.NoError(t, f.admin.Raw("SELECT vector_calls,vector_input FROM topic_maintenance_batches WHERE batch_id=?::uuid", nextChunk.ID).Row().Scan(&calls, &tokens))
				require.Equal(t, 1, calls)
				require.Equal(t, 17, tokens)
			}
			var captured bytes.Buffer
			root := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("fixture-private-token"), &captured)
			sink := &dispositionLogSink{}
			require.NoError(t, root.AttachSink(sink))
			recovery := topic.WithRecoveryLogger(ctx, root.Slog())
			require.NoError(t, f.store.expireOverdueMaintenanceBatches(recovery, time.Now().Add(5*time.Minute)))
			for _, byWindow := range []bool{false, true} {
				id := retry.Claim.RunID
				if byWindow {
					id = window.ID
				}
				usage, err := stageUsage(f.admin, []string{id}, byWindow)
				require.NoError(t, err)
				require.Len(t, usage[id], 1)
				stage := usage[id][0]
				require.Equal(t, "topic_embedding", stage.Stage)
				require.NotNil(t, stage.Logical)
				require.NotNil(t, stage.Skipped)
				require.NotNil(t, stage.Held)
				require.NotNil(t, stage.Failed)
				require.Zero(t, *stage.Held)
				require.Equal(t, stage.VectorCalls, *stage.Logical)
				require.Equal(t, *stage.Logical, *stage.Failed)
				require.GreaterOrEqual(t, *stage.Skipped, int64(1))
				if sent {
					require.EqualValues(t, 17, stage.Input)
					require.Positive(t, *stage.Logical)
				}
				if byWindow {
					logical, skipped := int64(1), int64(5)
					if sent {
						logical, skipped = 2, 6
					}
					require.Equal(t, logical, *stage.Logical)
					require.Equal(t, skipped, *stage.Skipped)
				}
			}
			events := map[string]map[string]any{}
			decoder := json.NewDecoder(&captured)
			for decoder.More() {
				var event map[string]any
				require.NoError(t, decoder.Decode(&event))
				require.Equal(t, "topic_maintenance.item_disposition", event["msg"])
				require.Equal(t, retry.Claim.ID, event["batch_id"])
				require.Equal(t, "lease_lost", event["batch_outcome"])
				events[event["item_id"].(string)] = event
			}
			require.Len(t, events, 2)
			sink.mu.Lock()
			records := append([]observability.LogRecord(nil), sink.records...)
			sink.mu.Unlock()
			require.Len(t, records, 2)
			for _, r := range records {
				require.Equal(t, "topic_maintenance.item_disposition", r.Message)
				event := events[fmt.Sprint(r.Attrs["item_id"])]
				for _, key := range []string{"batch_id", "dispatch", "next_action", "charged", "resulting_state", "batch_outcome", "usage_available"} {
					require.Equal(t, event[key], r.Attrs[key])
				}
			}
			fresh := events[retry.Topics[1].ID]
			require.Equal(t, "pending", fresh["resulting_state"])
			require.Equal(t, false, fresh["charged"])
			recovered := events[retry.Topics[0].ID]
			require.Equal(t, sent, recovered["charged"])
			require.Equal(t, sent, recovered["usage_available"])
			require.Equal(t, false, fresh["usage_available"])
			require.Equal(t, "failed", recovered["resulting_state"])
			if sent {
				require.Equal(t, "uncertain", recovered["dispatch"])
				require.Equal(t, "inspect_failed_run", recovered["next_action"])
				require.EqualValues(t, 2, recovered["logical_attempt"])
				require.Nil(t, recovered["next_at"])
			} else {
				require.Equal(t, "none", recovered["dispatch"])
				require.Equal(t, "restore_hold", recovered["next_action"])
				require.Equal(t, batch.Claim.RunID, recovered["prior_run_id"])
				require.EqualValues(t, 1, recovered["logical_attempt"])
				require.NotNil(t, recovered["next_at"])
			}
			held, err := f.store.ListTopicWork(ctx, "topic_embedding", "", "failed", 0, 10)
			require.NoError(t, err)
			require.Len(t, held.Items, 1)
			item := held.Items[0]
			if sent {
				require.Equal(t, "uncertain", item.Dispatch)
				require.Equal(t, 2, *item.Attempts)
				require.Nil(t, item.NextAt)
			} else {
				require.Equal(t, batch.Claim.ID, item.BatchID)
				require.Equal(t, 1, *item.Attempts)
				require.NotNil(t, item.NextAt)
				require.Equal(t, item.NextAt.UTC().Format(time.RFC3339Nano), recovered["next_at"])
			}
		}
		other := maintenanceOtherTeam(t, f)
		var count int
		require.NoError(t, f.rls.WithTeamTx(t.Context(), f.app, other.team, func(tx *gorm.DB) error {
			return tx.Raw("SELECT count(*) FROM topic_maintenance_work WHERE team_id=?::uuid", f.team).Row().Scan(&count)
		}))
		require.Zero(t, count)
		before, err := f.store.ListTopicWork(ctx, "topic_embedding", "", "failed", 0, 10)
		require.NoError(t, err)
		require.Len(t, before.Items, 1)
		run := before.Items[0].RunID
		retryable, err := f.store.MaintenanceRunRetryable(ctx, run)
		require.NoError(t, err)
		require.True(t, retryable)
		require.NoError(t, f.admin.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE id=?::uuid", f.space).Error)
		require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
			return tx.Raw("SELECT count(*) FROM topic_maintenance_work WHERE team_id=?::uuid", f.team).Row().Scan(&count)
		}))
		require.Zero(t, count)
		after, err := f.store.ListTopicWork(ctx, "topic_embedding", run, "failed", 0, 10)
		require.NoError(t, err)
		require.Empty(t, after.Items)
		retryable, err = f.store.MaintenanceRunRetryable(ctx, run)
		require.NoError(t, err)
		require.False(t, retryable)
		_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: run, MaxBatches: 1}, time.Now(), nil)
		require.ErrorIs(t, err, topic.ErrInvalid)
		status, err = f.store.MaintenanceStatus(ctx, time.Now())
		require.NoError(t, err)
		require.Zero(t, status.Work.FailedVectors)
		actor, ok := requestctx.ActorFromContext(f.actor(0, "manager"))
		require.True(t, ok)
		for i, space := range actor.AllowedSpaces {
			if space.ID.String() == f.space {
				actor.AllowedSpaces[i].Generation++
			}
		}
		teamStatus, err = f.store.TeamTopicStatus(requestctx.WithActor(ctx, actor), f.team)
		require.NoError(t, err)
		require.Zero(t, teamStatus.Work.FailedVectors)
	})
	t.Run("durable transient ceiling", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := topic.WithTopicEmbeddingStage(t.Context())
		_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		target := testTopic("failed-vector")
		revalidationPublish(t, f, topic.Change{Record: target})
		window := maintenanceWindow(t, f, maintenanceSettings(t, f))
		for attempt := 1; attempt <= 3; attempt++ {
			now := time.Now().UTC().Truncate(time.Microsecond)
			turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, now, 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
			require.NoError(t, err)
			require.NotNil(t, batch)
			admitted, err := f.store.ClaimTopicEmbeddings(ctx, *turn, window.ID, now, batch)
			require.NoError(t, err)
			require.True(t, admitted)
			require.NoError(t, f.store.AdmitVectorExchange(ctx, *batch.Claim))
			require.NoError(t, f.store.RecordVectorUsage(ctx, *batch.Claim, 0))
			// An internal retry is a separate call within one logical assessment.
			require.NoError(t, f.store.AdmitVectorExchange(ctx, *batch.Claim))
			require.NoError(t, f.store.RecordVectorUsage(ctx, *batch.Claim, 17))
			failure := topic.WorkFailure{Reason: "provider_server_error", Transient: true}
			batch.Claim.Failures = map[string]topic.WorkFailure{"": failure}
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, failure.Reason, now))
			page, err := f.store.ListTopicWork(ctx, "topic_embedding", batch.Claim.RunID, "", 0, 50)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			item := page.Items[0]
			require.Equal(t, attempt, *item.Attempts)
			require.Equal(t, "attempted", item.Dispatch)
			require.Equal(t, 2, *item.BatchAttempts)
			require.Equal(t, 1, item.RetryScope["topic_embedding"])
			blocked, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
			require.ErrorIs(t, err, topic.ErrLeaseLost)
			require.Nil(t, blocked)
			if attempt == 3 {
				retry, err := f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: item.RunID, MaxBatches: 1}, time.Now(), nil)
				require.NoError(t, err)
				next, err := f.store.ClaimMaintenanceTurn(ctx, retry.WindowID, time.Now(), time.Minute)
				require.NoError(t, err)
				require.NotNil(t, next)
				require.Equal(t, retry.ID, next.RunID)
				stale, err := f.store.ReadTopicEmbeddingBatch(ctx, *next)
				require.NoError(t, err)
				require.NotNil(t, stale)
				target.Definition.Description = "Definition replaced after retry selection"
				revalidationPublish(t, f, topic.Change{Record: target, ExpectedVersion: 1})
				ok, err := f.store.ClaimTopicEmbeddings(ctx, *next, retry.WindowID, time.Now(), stale)
				require.ErrorIs(t, err, topic.ErrSourceStale)
				require.False(t, ok)
				var batches int
				require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_batches WHERE run_id=?::uuid`, retry.ID).Row().Scan(&batches))
				require.Zero(t, batches)
				require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *next))
			}
			if attempt < 3 {
				require.True(t, item.NextAt.Equal(*failure.Next("topic_embedding", attempt, now)))
				require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_work SET next_at=statement_timestamp() WHERE batch_id=?::uuid`, batch.Claim.ID).Error)
			} else {
				require.Nil(t, item.NextAt)
			}
		}
	})
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	first, second := testTopic("first-vector-topic"), testTopic("second-vector-topic")
	revalidationPublish(t, f, topic.Change{Record: first}, topic.Change{Record: second})
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	defer func() { require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn)) }()
	batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.Len(t, batch.Topics, 2)
	result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, item := range batch.Topics {
		result.Embeddings = append(result.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{1, 0, 0}})
	}
	invalid := result
	invalid.Embeddings = append([]semantic.Embedding(nil), result.Embeddings...)
	invalid.Embeddings[0].Vector = []float32{1}
	_, err = f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, invalid)
	require.ErrorIs(t, err, topic.ErrInvalid)
	// Supersede the active generation while a correctly sized result is in flight.
	require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE search_index_generations SET activation_state='deprecated' WHERE search_index_generation_id=?::uuid`, batch.Fence.SearchGenerationID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO search_index_generations(generation,embedding_contract_id,embedding_dimensions,activation_state,activated_at)
 SELECT generation+1,embedding_contract_id,embedding_dimensions,'active',clock_timestamp() FROM search_index_generations WHERE search_index_generation_id=?::uuid`, batch.Fence.SearchGenerationID).Error
	}))
	written, err := f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
	require.ErrorIs(t, err, topic.ErrSourceStale)
	require.Zero(t, written)
	var stored int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid AND embedding_contract_id=?::uuid`, f.team, batch.Fence.EmbeddingContractID).Row().Scan(&stored))
	require.Zero(t, stored)
	batch, err = f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.Len(t, batch.Topics, 2)
	require.NotEqual(t, result.Fence.SearchGenerationID, batch.Fence.SearchGenerationID)
	result.Fence = batch.Fence
	first.Definition.Description = "Changed while embedding was in flight."
	revalidationPublish(t, f, topic.Change{Record: first, ExpectedVersion: 1})
	count, err := f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	retry, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.Len(t, retry.Topics, 1)
	require.Equal(t, first.ID, retry.Topics[0].ID)
	require.EqualValues(t, 2, retry.Topics[0].Version)
	result = semantic.Result{Fence: retry.Fence, Model: retry.Fence.Model,
		Embeddings: []semantic.Embedding{{DocumentHash: fmt.Sprintf("%s@%d", first.ID, retry.Topics[0].Version), Vector: []float32{0, 1, 0}}}}
	count, err = f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *retry, result)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	remaining, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.Nil(t, remaining)

	other := maintenanceOtherTeam(t, f)
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, other.team, func(tx *gorm.DB) error {
		var visible int
		if err := tx.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid`, f.team).Row().Scan(&visible); err != nil {
			return err
		}
		require.Zero(t, visible)
		return nil
	}))
}

func TestTopicHybridSearchSkipsStaleCandidates(t *testing.T) {
	f := newOrganizationFixture(t)
	current := seedStaleVocabulary(t, f, 20, 1)[0]
	inputScope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
	input := assignment.Slice{Text: "PostgreSQL relational storage"}
	result, err := f.store.ReadAssignmentCandidates(t.Context(), inputScope, input)
	require.NoError(t, err)
	require.Len(t, result.Topics, 1)
	require.Equal(t, current.ID, result.Topics[0].ID)
	require.NoError(t, f.store.withScope(t.Context(), f.team, true, func(tx *gorm.DB, fence scope) error {
		cache := make(map[string]topic.RecordView)
		ids, _, err := f.store.assignmentLexicalCandidates(tx, fence, "", input.Text, cache)
		require.NoError(t, err)
		require.Equal(t, []string{current.ID}, ids)
		require.Len(t, cache, 21)
		require.True(t, cache[current.ID].Current)
		for id, view := range cache {
			if id != current.ID {
				require.Equal(t, topic.RecordView{}, view)
			}
		}
		return nil
	}))

	t.Run("vector shortlist refills after stale results", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := context.Background()
		active, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
		require.NoError(t, err)
		current := seedStaleVocabulary(t, f, 20, 1)[0]
		err = f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,embedding_contract_id,embedding_dimensions,embedding)
				SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,?::uuid,3,
				CASE WHEN topic_id=?::uuid THEN '[0.98,0.2,0]'::vector ELSE '[1,0,0]'::vector END
				FROM topics WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=?`,
				active.Contract.EmbeddingContractID, current.ID, f.team, f.space, f.generation).Error
		})
		require.NoError(t, err)
		scope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
		result, err := f.store.ReadAssignmentCandidates(ctx, scope, assignment.Slice{Text: "A nebula observation.", Embedding: []float32{1, 0, 0},
			EmbeddingContractID: active.Contract.EmbeddingContractID, SearchIndexGenerationID: active.Contract.SearchIndexGenerationID})
		require.NoError(t, err)
		require.Zero(t, result.FullTextCount)
		require.Len(t, result.Topics, 1)
		require.Equal(t, current.ID, result.Topics[0].ID)
	})
}

func TestTopicHybridSearchIndexTiersAndIsolation(t *testing.T) {
	for _, tier := range []struct {
		name, strategy, operator string
		dimensions               int
	}{
		{"vector", string(domain.VectorIndexVectorHNSW), "vector_cosine_ops", 3},
		{"halfvec", string(domain.VectorIndexHalfvecHNSW), "halfvec_cosine_ops", 2001},
		{"binary", string(domain.VectorIndexBinaryHNSW), "bit_hamming_ops", 4001},
	} {
		t.Run(tier.name, func(t *testing.T) {
			f := newOrganizationFixture(t)
			ctx := context.Background()
			search := searchpostgres.NewStore(f.admin, f.rls)
			config := searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: tier.dimensions}
			active, err := search.EnsureActiveSearchContract(ctx, config)
			require.NoError(t, err)
			require.Equal(t, tier.strategy, active.Contract.IndexStrategy)
			semanticTopic := testTopic("aqueduct")
			revalidationPublish(t, f, topic.Change{Record: semanticTopic})
			window := maintenanceWindow(t, f, maintenanceSettings(t, f))
			turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now(), 3*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn)
			batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
			require.NoError(t, err)
			require.Len(t, batch.Topics, 1)
			vector := make([]float32, tier.dimensions)
			vector[0] = 1
			result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model,
				Embeddings: []semantic.Embedding{{DocumentHash: fmt.Sprintf("%s@%d", semanticTopic.ID, 1), Vector: vector}}}
			written, err := f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
			require.NoError(t, err)
			require.Equal(t, 1, written)
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
			lexicalTopic := testTopic("sapphire")
			revalidationPublish(t, f, topic.Change{Record: lexicalTopic})
			other := maintenanceOtherTeam(t, f)
			foreignTopic := testTopic("sapphire-foreign")
			revalidationPublish(t, other, topic.Change{Record: foreignTopic})
			require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
				return tx.Exec(`INSERT INTO topic_embeddings(team_id,shared_space_id,space_generation,topic_id,topic_version,embedding_contract_id,embedding_dimensions,embedding)
					VALUES(?::uuid,?::uuid,?,?::uuid,1,?::uuid,?,(?::real[])::vector)`, other.team, other.space, other.generation,
					foreignTopic.ID, active.Contract.EmbeddingContractID, tier.dimensions, pq.Array(vector)).Error
			}))
			scope := assignment.Scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation, OperationID: uuid.NewString()}
			input := assignment.Slice{Text: "A sapphire observation.", Embedding: vector,
				EmbeddingContractID: active.Contract.EmbeddingContractID, SearchIndexGenerationID: active.Contract.SearchIndexGenerationID}
			candidates, err := f.store.ReadAssignmentCandidates(ctx, scope, input)
			require.NoError(t, err)
			require.Positive(t, candidates.VectorCount)
			require.Positive(t, candidates.FullTextCount)
			require.Positive(t, candidates.UnembeddedTopicCount)
			require.True(t, slices.ContainsFunc(candidates.Topics, func(item assignment.Topic) bool { return item.ID == semanticTopic.ID }))
			require.True(t, slices.ContainsFunc(candidates.Topics, func(item assignment.Topic) bool { return item.ID == lexicalTopic.ID }))
			require.False(t, slices.ContainsFunc(candidates.Topics, func(item assignment.Topic) bool { return item.ID == foreignTopic.ID }))
			input.Embedding = nil
			lexical, err := f.store.ReadAssignmentCandidates(ctx, scope, input)
			require.NoError(t, err)
			require.True(t, lexical.VectorUnavailable)
			require.True(t, slices.ContainsFunc(lexical.Topics, func(item assignment.Topic) bool { return item.ID == lexicalTopic.ID }))
			foreignScope := assignment.Scope{TeamID: other.team, SpaceID: other.space, Generation: other.generation, OperationID: uuid.NewString()}
			input.Embedding = vector
			foreign, err := other.store.ReadAssignmentCandidates(ctx, foreignScope, input)
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(foreign.Topics, func(item assignment.Topic) bool { return item.ID == foreignTopic.ID }))
			require.False(t, slices.ContainsFunc(foreign.Topics, func(item assignment.Topic) bool { return item.ID == semanticTopic.ID || item.ID == lexicalTopic.ID }))
			semanticTopic.Definition.Description = "A materially revised aqueduct topic."
			revalidationPublish(t, f, topic.Change{Record: semanticTopic, ExpectedVersion: 1})
			current, err := f.store.ReadAssignmentCandidates(ctx, scope, input)
			require.NoError(t, err)
			require.False(t, slices.ContainsFunc(current.Topics, func(item assignment.Topic) bool { return item.ID == semanticTopic.ID }), "an old vector must not retrieve a newer Topic revision")
			var definition string
			require.NoError(t, f.admin.Raw(`SELECT indexdef FROM pg_indexes WHERE tablename='topic_embeddings' AND indexname=?`, strings.Replace(active.Contract.PhysicalIndexName, "search_", "topic_", 1)).Row().Scan(&definition))
			require.Contains(t, definition, tier.operator)
			if tier.name == "vector" {
				index := strings.Replace(active.Contract.PhysicalIndexName, "search_", "topic_", 1)
				require.NoError(t, f.admin.Exec("DROP INDEX CONCURRENTLY "+pq.QuoteIdentifier(index)).Error)
				err := f.admin.Exec("CREATE INDEX CONCURRENTLY " + pq.QuoteIdentifier(index) +
					" ON topic_embeddings USING hnsw ((embedding::vector(2)) vector_cosine_ops)").Error
				require.Error(t, err, "the fixture must leave an invalid HNSW build")
				var valid bool
				require.NoError(t, f.admin.Raw(`SELECT indisvalid FROM pg_index WHERE indexrelid=?::regclass`, index).Row().Scan(&valid))
				require.False(t, valid)
				_, err = search.EnsureActiveSearchContract(ctx, config)
				require.NoError(t, err)
				require.NoError(t, f.admin.Raw(`SELECT indisvalid FROM pg_index WHERE indexrelid=?::regclass`, index).Row().Scan(&valid))
				require.True(t, valid)
				require.NoError(t, f.admin.Raw(`SELECT pg_get_indexdef(?::regclass)`, index).Row().Scan(&definition))
				require.Contains(t, definition, "vector_cosine_ops")
				require.Contains(t, definition, "vector(3)")
			}
		})
	}
}
