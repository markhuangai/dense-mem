package audit

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/stretchr/testify/require"
)

type timedStore struct {
	storeStub
	calls []contract.RetentionCursor
}

func (s *timedStore) PruneAuditBatch(_ context.Context, after contract.RetentionCursor) (contract.RetentionBatch, error) {
	s.calls = append(s.calls, after)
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
