package testfixture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestStartupPolicy(t *testing.T) {
	rootless := errors.New("start container: failed to set up container networking: error while calling RootlessKit PortManager.AddPort(): listen tcp4 0.0.0.0:33014: bind: address already in use")
	for _, tc := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"rootless collision", rootless, true},
		{"Docker allocation", errors.New("driver failed programming external connectivity on endpoint fixture: Bind for 0.0.0.0:33014 failed: port is already allocated"), true},
		{"host port bind", errors.New("failed to bind host port for 0.0.0.0:33014: address already in use"), true},
		{"plain initialization error", errors.New("startup-init-failure: address already in use"), false},
		{"initialization exit", errors.New("container exited with code 17"), false},
		{"network permission", errors.New("failed programming external connectivity: operation not permitted"), false},
		{"registry denied", errors.New("pull image: unauthorized"), false},
		{"readiness deadline", context.DeadlineExceeded, false},
		{"cancelled collision", errors.Join(rootless, context.Canceled), false},
		{"expired collision", errors.Join(rootless, context.DeadlineExceeded), false},
		{"no error", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PublishedPortCollision(tc.err); got != tc.retry {
				t.Fatalf("PublishedPortCollision(%v) = %t, want %t", tc.err, got, tc.retry)
			}
		})
	}
	if !PublishedPortCollision(fmt.Errorf("run postgres: %w", rootless)) {
		t.Fatal("wrapped Docker startup collision must remain retryable")
	}
}

func TestCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	container, err := Run(ctx, "invalid-image-must-not-be-acquired")
	if container != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Run with cancelled context = (%v, %v), want no container and cancellation", container, err)
	}
}

func TestInvalidLogLevel(t *testing.T) {
	t.Setenv("LOG_LEVEL", "invalid")
	container, err := Run(context.Background(), "invalid-image-must-not-be-acquired")
	if container != nil || err == nil {
		t.Fatalf("Run with invalid log level = (%v, %v), want configuration failure", container, err)
	}
}

func TestFixtureDiagnostic(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("DENSE_MEM_CI_PRECHECK_RUN_ID", "5821")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	original := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = original }()
	FixtureDiagnostic(t.Context(), "clone", "fixture_a", time.Now(), nil)
	FixtureDiagnostic(observability.WithAuthenticationSecrets(t.Context(), "synthetic-password"), "teardown", "fixture_a", time.Now(), errors.New("database busy synthetic-password"))
	w.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"INFO", "ERROR", "clone", "teardown", "fixture_a", "5821", "action", "database busy"} {
		if !strings.Contains(string(data), word) {
			t.Fatalf("missing %s in %s", word, data)
		}
	}
	if strings.Contains(string(data), "synthetic-password") {
		t.Fatal("unsafe error detail")
	}
}

func TestHostedCoverageOwnership(t *testing.T) {
	for _, key := range []string{"CONTRACT", "REPOSITORY", "IMAGE_DIGEST"} {
		t.Setenv("DENSE_MEM_CI_PRECHECK_"+key, "")
	}
	t.Setenv("DENSE_MEM_CI_PRECHECK_PROJECT", "dm-cover-37-1-postgres-2")
	t.Setenv("DENSE_MEM_CI_PRECHECK_RUN_ID", "37")
	t.Setenv("DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT", "1")
	labels := PrecheckLabels()
	if labels["com.docker.compose.project"] != "dm-cover-37-1-postgres-2" ||
		labels["io.dense-mem.ci.run-id"] != "37" || labels["io.dense-mem.ci.run-attempt"] != "1" {
		t.Fatal("coverage cleanup cannot identify the service")
	}
	if _, ok := labels["io.dense-mem.ci.image-digest"]; ok {
		t.Fatal("hosted coverage should not claim a controller image")
	}
	for _, key := range []string{"PROJECT", "RUN_ID", "RUN_ATTEMPT"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("DENSE_MEM_CI_PRECHECK_"+key, " ")
			if len(PrecheckLabels()) != 0 {
				t.Fatal("partial cleanup identity")
			}
		})
	}
}
