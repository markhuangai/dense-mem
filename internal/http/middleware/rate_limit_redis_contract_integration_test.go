//go:build integration

package middleware

import (
	"testing"

	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/redis"
	"github.com/markhuangai/dense-mem/internal/testfixture/redistest"
)

func TestRateLimitMiddleware_Contract_Redis(t *testing.T) {
	redisClient, err := redis.NewClient(t.Context(), redistest.Contract(t))
	if err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	defer redisClient.Close()
	runRateLimitMiddlewareContract(t, "Redis", accessservice.NewRateLimitService(redisClient))
}
