//go:build integration

package redis

import (
	"context"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/testfixture/redistest"
	"github.com/stretchr/testify/require"
)

func TestRedisHealth_Ping(t *testing.T) {
	for _, testCase := range []struct {
		addr string
		want bool
	}{
		{addr: "localhost:6379", want: true},
		{addr: "redis:6379", want: false},
		{addr: "127.0.0.1:6379", want: true},
		{addr: "cache.example.com:6379", want: false},
	} {
		require.Equal(t, testCase.want, redistest.Loopback(testCase.addr), testCase.addr)
	}
	cfg := redistest.Contract(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := NewClient(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	defer client.Close()
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("ping Redis: %v", err)
	}
}
