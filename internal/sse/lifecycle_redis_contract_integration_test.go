//go:build integration

package sse_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/sse"
	"github.com/markhuangai/dense-mem/internal/storage/redis"
	"github.com/markhuangai/dense-mem/internal/testfixture/redistest"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type redisConcurrencyLimiterForTest struct {
	client *redis.RedisClient
}

func (r *redisConcurrencyLimiterForTest) Acquire(ctx context.Context, teamID string) (func(), error) {
	return sse.NewConcurrencyLimiterWithConfig(r.client, 3, 60).Acquire(ctx, teamID)
}

func TestConcurrencyLimiter_Contract_Redis(t *testing.T) {
	redisClient := openRedisContractClient(t)

	runConcurrencyLimiterContract(t, "Redis", func(t *testing.T) sse.ConcurrencyLimiter {
		t.Helper()
		return &redisConcurrencyLimiterForTest{client: redisClient}
	})
}

func TestStreamLifecycle_Contract_Redis(t *testing.T) {
	client := openRedisContractClient(t)
	teamID := "lifecycle-contract-" + uuid.NewString() + "-" + strings.ReplaceAll(t.Name(), "/", "-")
	keyBuilder, ok := client.KeyBuilder().(redis.KeyBuilderInterface)
	require.True(t, ok)
	key, err := keyBuilder.Stream(teamID, sse.StreamCounterKey)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.GetClient().Del(context.Background(), key).Err() })

	limiter := sse.NewConcurrencyLimiterWithConfig(client, 2, 60)
	lifecycle := sse.NewStreamLifecycleWithConfig(limiter, redisContractHeartbeat{}, time.Second)
	writer := &redisContractWriter{}

	firstStarted := make(chan struct{})
	firstRelease := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- lifecycle.Start(context.Background(), teamID, writer, func(context.Context) error {
			close(firstStarted)
			<-firstRelease
			return nil
		})
	}()
	<-firstStarted

	cancelCtx, cancel := context.WithCancel(context.Background())
	secondStarted := make(chan struct{})
	secondRelease := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- lifecycle.Start(cancelCtx, teamID, writer, func(workCtx context.Context) error {
			close(secondStarted)
			<-workCtx.Done()
			<-secondRelease
			return nil
		})
	}()
	<-secondStarted

	thirdRelease, err := limiter.Acquire(context.Background(), teamID)
	require.ErrorIs(t, err, sse.ErrTooManyStreams)
	require.Nil(t, thirdRelease)
	cancel()
	require.Eventually(t, func() bool { return redisContractCounter(t, client, key) == 1 }, time.Second, 10*time.Millisecond, "disconnect must release its reservation before work returns")
	close(secondRelease)
	select {
	case err := <-secondDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Redis stream cancellation did not finish after work returned")
	}
	require.Equal(t, int64(1), redisContractCounter(t, client, key), "disconnect must preserve the other active reservation")
	close(firstRelease)
	require.NoError(t, <-firstDone)
	require.Eventually(t, func() bool { return redisContractCounter(t, client, key) == 0 }, time.Second, 10*time.Millisecond)

	maxRelease := make(chan struct{})
	maxCanceled := make(chan struct{})
	maxLifecycle := sse.NewStreamLifecycleWithConfig(limiter, redisContractHeartbeat{}, 20*time.Millisecond)
	started := make(chan struct{})
	maxDone := make(chan error, 1)
	go func() {
		maxDone <- maxLifecycle.Start(context.Background(), teamID, writer, func(workCtx context.Context) error {
			close(started)
			<-workCtx.Done()
			close(maxCanceled)
			<-maxRelease
			return nil
		})
	}()
	<-started
	select {
	case <-maxCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Redis stream max-duration path did not cancel work")
	}
	require.Eventually(t, func() bool { return redisContractCounter(t, client, key) == 0 }, time.Second, 10*time.Millisecond)
	select {
	case err := <-maxDone:
		t.Fatalf("Redis stream max-duration path returned before work finished: %v", err)
	default:
	}
	close(maxRelease)
	require.ErrorIs(t, <-maxDone, sse.ErrStreamTerminated)

	workErr := errors.New("redis lifecycle work failed")
	err = maxLifecycle.Start(context.Background(), teamID, writer, func(context.Context) error { return workErr })
	require.ErrorIs(t, err, workErr)
	require.Eventually(t, func() bool { return redisContractCounter(t, client, key) == 0 }, time.Second, 10*time.Millisecond)
}

type redisContractHeartbeat struct{}

func (redisContractHeartbeat) Run(ctx context.Context, _ sse.SSEWriter) { <-ctx.Done() }

type redisContractWriter struct{}

func (*redisContractWriter) WriteTimeout() error       { return nil }
func (*redisContractWriter) WriteComment(string) error { return nil }
func (*redisContractWriter) Close() error              { return nil }

func openRedisContractClient(t *testing.T) *redis.RedisClient {
	t.Helper()
	client, err := redis.NewClient(t.Context(), redistest.Contract(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client
}

func redisContractCounter(t *testing.T, client *redis.RedisClient, key string) int64 {
	t.Helper()
	value, err := client.GetClient().Get(t.Context(), key).Int64()
	if err != nil {
		require.ErrorIs(t, err, goredis.Nil)
		return 0
	}
	return value
}
