package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOAuthGrantActivityWriterCoalescesAndFlushesOnClose(t *testing.T) {
	store := newFakeOAuthASStore()
	writer := NewOAuthGrantActivityWriter(store, nil, time.Millisecond)
	require.Equal(t, time.Minute, writer.interval, "activity is coalesced for at least one minute")

	grantA, grantB := uuid.New(), uuid.New()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	writer.RecordGrantUsed(grantA, base)
	writer.RecordGrantUsed(grantA, base.Add(2*time.Second))
	writer.RecordGrantUsed(grantA, base.Add(time.Second))
	writer.RecordGrantUsed(grantB, base)
	writer.RecordGrantUsed(uuid.Nil, base)
	writer.RecordGrantUsed(grantB, time.Time{})

	writer.Start(t.Context())
	require.NoError(t, writer.Close(t.Context()))
	require.Len(t, store.touched, 2)
	latest := map[uuid.UUID]time.Time{}
	for _, update := range store.touched {
		latest[update.GrantID] = update.At
	}
	require.Equal(t, base.Add(2*time.Second), latest[grantA])
	require.Equal(t, base, latest[grantB])
}

func TestOAuthGrantActivityWriterRequeuesFailedFlushAndBoundsQueue(t *testing.T) {
	store := newFakeOAuthASStore()
	store.touchErr = errors.New("database unavailable")
	writer := NewOAuthGrantActivityWriter(store, nil, time.Minute)
	grant := uuid.New()
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	writer.RecordGrantUsed(grant, at)

	_, err := writer.flush(context.Background())
	require.Error(t, err)
	require.Contains(t, writer.pending, grant, "a failed flush is retried")

	store.touchErr = nil
	require.NoError(t, writer.Close(context.Background()), "close without Start flushes inline")
	require.Len(t, store.touched, 1)

	full := NewOAuthGrantActivityWriter(store, nil, time.Minute)
	for i := 0; i < oauthGrantActivityMaxPending; i++ {
		full.RecordGrantUsed(uuid.New(), at)
	}
	full.RecordGrantUsed(uuid.New(), at)
	require.Len(t, full.pending, oauthGrantActivityMaxPending)
	require.Equal(t, 1, full.dropped)
}
