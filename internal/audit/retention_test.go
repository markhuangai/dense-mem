package audit

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/stretchr/testify/require"
)

type timedStore struct {
	storeStub
	calls []contract.RetentionCursor
	batch func(int) (contract.RetentionBatch, error)
}

func (s *timedStore) PruneAuditBatch(_ context.Context, after contract.RetentionCursor) (contract.RetentionBatch, error) {
	s.calls = append(s.calls, after)
	if s.batch != nil {
		return s.batch(len(s.calls))
	}
	if len(s.calls) == 1 {
		return contract.RetentionBatch{Next: contract.RetentionCursor{ID: "held"}}, nil
	}
	return contract.RetentionBatch{}, nil
}

func TestAuditRetentionSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := &timedStore{}
		go New(store).RunRetention(ctx, nil)
		synctest.Wait()
		require.Len(t, store.calls, 1)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, []contract.RetentionCursor{{}, {ID: "held"}}, store.calls)
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Len(t, store.calls, 3)
		require.Empty(t, store.calls[2])
		cancel()
		synctest.Wait()
		time.Sleep(2 * time.Hour)
		require.Len(t, store.calls, 3)
	})
}

func TestAuditRetentionTimeoutReducesPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		until := time.Now()
		next := contract.RetentionCursor{ID: "last", Timestamp: until.Add(-time.Hour), Until: until, Limit: 2}
		store := &timedStore{batch: func(call int) (contract.RetentionBatch, error) {
			switch call {
			case 1:
				return contract.RetentionBatch{Stage: "delete", Scanned: 4, Cutoff: until}, &pq.Error{Code: "57014"}
			case 2:
				return contract.RetentionBatch{Next: next}, nil
			case 3:
				return contract.RetentionBatch{Stage: "delete", Scanned: 2, Cutoff: time.Now(), Next: contract.RetentionCursor{ID: "skipped"}}, &pq.Error{Code: "57014"}
			default:
				return contract.RetentionBatch{}, nil
			}
		}}
		go New(store).RunRetention(ctx, nil)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, []contract.RetentionCursor{{}, {Until: until, Limit: 2}}, store.calls)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, next, store.calls[2])
		time.Sleep(time.Minute)
		synctest.Wait()
		next.Limit = 1
		require.Len(t, store.calls, 4)
		require.Equal(t, next, store.calls[3])
	})
}

func TestAuditRetentionFailedTailWrapsAfterCompletedScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		next := contract.RetentionCursor{ID: "last", Timestamp: time.Now().Add(-time.Hour), Until: time.Now()}
		store := &timedStore{batch: func(call int) (contract.RetentionBatch, error) {
			switch call {
			case 1:
				return contract.RetentionBatch{Scanned: 128, Next: next}, nil
			case 2:
				return contract.RetentionBatch{Stage: "delete", Scanned: 1}, &pq.Error{Code: "57014"}
			case 3:
				return contract.RetentionBatch{Scanned: 128, Next: next}, nil
			case 4:
				return contract.RetentionBatch{Stage: "scan"}, &pq.Error{Code: "57014"}
			default:
				return contract.RetentionBatch{}, nil
			}
		}}
		go New(store).RunRetention(ctx, nil)
		synctest.Wait()
		for _, delay := range []time.Duration{time.Second, time.Minute, time.Second, time.Minute} {
			time.Sleep(delay)
			synctest.Wait()
		}
		require.Equal(t, []contract.RetentionCursor{{}, next, {}, next, next}, store.calls)
	})
}
