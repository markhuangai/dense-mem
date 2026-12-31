package topics

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/service/generation"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func seedDispatch(t *testing.T, p *seedGenerationPacer) uint64 {
	t.Helper()
	stop, err := p.acquire(t.Context())
	require.NoError(t, err)
	defer p.release()
	generation, err := p.ready(t.Context(), stop, true)
	require.NoError(t, err)
	return generation
}

func TestSeedGenerationRampAndBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		s := NewMaintenanceService(MaintenanceDependencies{Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
		s.WithSeedGeneration("local-pilot-hotpotqa", 64)
		p := s.seed
		_, err := p.acquire(t.Context())
		require.ErrorIs(t, err, contract.ErrMaintenancePaused)
		p.setPaused(false)
		dispatch := func() uint64 { return seedDispatch(t, p) }
		success := func() { p.observe(dispatch(), nil) }
		success()
		time.Sleep(6 * time.Minute)
		success()
		require.Equal(t, 200, p.rpm, "idle time cannot qualify a rate")
		for range 4 {
			time.Sleep(time.Minute)
			success()
		}
		p.observe(dispatch(), &modelprovider.ProviderFailureMetadata{Class: modelprovider.ProviderFailureClassTimeout})
		success()
		for _, target := range []int{400, 600, 800, 800} {
			for minute := range 5 {
				before := p.rpm
				time.Sleep(time.Minute)
				success()
				if minute < 4 {
					require.Equal(t, before, p.rpm)
				}
			}
			require.Equal(t, target, p.rpm)
		}
		for _, target := range []int{600, 400, 200, 100, 50, 50} {
			first, second := dispatch(), dispatch()
			p.observe(first, &modelprovider.ProviderFailureMetadata{StatusCode: 429})
			p.observe(second, &modelprovider.ProviderFailureMetadata{StatusCode: 429, RetryAfter: 8 * time.Second})
			require.Equal(t, target, p.rpm)
			start := time.Now()
			success()
			require.Equal(t, 8*time.Second, time.Since(start))
		}
		for range 5 {
			time.Sleep(time.Minute)
			success()
		}
		require.Equal(t, 100, p.rpm)
		require.Contains(t, logs.String(), `"reason":"rate_limited"`)
		require.Contains(t, logs.String(), `"target_rpm":800`)
	})
}

func TestSeedGenerationQueueHonorsPauseAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewMaintenanceService(MaintenanceDependencies{})
		s.WithSeedGeneration("local-test-musique", 16)
		p := s.seed
		p.setPaused(false)
		seedDispatch(t, p)
		start := time.Now()
		id := seedDispatch(t, p)
		require.Equal(t, 1200*time.Millisecond, time.Since(start))
		p.observe(id, &modelprovider.ProviderFailureMetadata{StatusCode: 429, RetryAfter: 5 * time.Minute})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 2)
		wait := func(ctx context.Context) { _, err := p.acquire(ctx); done <- err }
		go wait(ctx)
		synctest.Wait()
		go wait(t.Context())
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		p.setPaused(true)
		require.ErrorIs(t, <-done, contract.ErrMaintenancePaused)
		require.Equal(t, 1200*time.Millisecond, time.Since(start))
	})
}

type seedGenerationHTTP func(*http.Request) (*http.Response, error)

func (f seedGenerationHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failedSeedReconciliation struct{ equivalenceMaintenanceRepo }

func (*failedSeedReconciliation) ReconcileMaintenanceAttempt(context.Context, contract.MaintenanceClaim, string, contract.AssessmentAttempt) error {
	return contract.ErrAccounting
}

type delayedSeedAdmission struct {
	equivalenceMaintenanceRepo
	entered, release chan struct{}
	canceled         int
}

func (r *delayedSeedAdmission) AdmitMaintenanceAttempt(context.Context, contract.MaintenanceClaim, string, int, int, int, time.Time) error {
	close(r.entered)
	<-r.release
	return nil
}

func (r *delayedSeedAdmission) CancelMaintenanceAdmission(context.Context, contract.MaintenanceClaim, string, int, time.Time) error {
	r.canceled++
	return nil
}

func TestSeedGenerationCooldownDuringAdmission(t *testing.T) {
	for _, action := range []string{"send", "pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo := &delayedSeedAdmission{entered: make(chan struct{}), release: make(chan struct{})}
				s := NewMaintenanceService(MaintenanceDependencies{Repository: repo})
				s.WithSeedGeneration("local-pilot-hotpotqa", 64)
				s.seed.setPaused(false)
				first := seedDispatch(t, s.seed)
				ctx, cancel, accounting := s.maintenanceAdmission(t.Context(), contract.MaintenanceClaim{LeaseUntil: time.Now().Add(time.Hour)}, false)
				defer cancel()
				call, err := accounting.BeforeAttempt(ctx, "second", 1, 20, 10)
				require.NoError(t, err)
				sent := make(chan time.Time, 1)
				provider := structured.NewOpenAI(&config.Config{AIVerifierAPIURL: "https://fixture.invalid", AIVerifierModel: "fixture"}, &http.Client{Transport: seedGenerationHTTP(func(*http.Request) (*http.Response, error) {
					sent <- time.Now()
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"{}"}}]}`))}, nil
				})})
				done := make(chan error, 1)
				go func() {
					_, err := provider.Complete(call, modelprovider.StructuredRequest{Model: "fixture", SchemaName: "fixture", Schema: map[string]any{"type": "object"}})
					done <- err
				}()
				<-repo.entered
				start := time.Now()
				s.seed.observe(first, &modelprovider.ProviderFailureMetadata{StatusCode: 429, RetryAfter: 7 * time.Second})
				close(repo.release)
				synctest.Wait()
				require.Empty(t, sent)
				switch action {
				case "send":
					require.NoError(t, <-done)
					require.Equal(t, 7*time.Second, (<-sent).Sub(start))
					require.Zero(t, repo.canceled)
					return
				case "pause":
					s.seed.setPaused(true)
				case "cancel":
					cancel()
				}
				require.Error(t, <-done)
				require.Empty(t, sent)
				require.Equal(t, 1, repo.canceled)
				require.Empty(t, accounting.admitted)
			})
		})
	}
}

func TestSeedGenerationPacesRealTransportAndRegeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewMaintenanceService(MaintenanceDependencies{Repository: &equivalenceMaintenanceRepo{}})
		s.WithSeedGeneration("local-pilot-hotpotqa", 64)
		s.seed.setPaused(false)
		ctx, cancel, accounting := s.maintenanceAdmission(t.Context(), contract.MaintenanceClaim{LeaseUntil: time.Now().Add(time.Hour)}, false)
		defer cancel()
		require.Equal(t, 16, generationWorkers(accounting))
		require.Equal(t, 4, generationWorkers(nil))
		var starts []time.Time
		var bodies []string
		client := &http.Client{Transport: seedGenerationHTTP(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			bodies = append(bodies, string(body))
			starts = append(starts, time.Now())
			if len(starts) == 2 {
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"7"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"{}"}}]}`))}, nil
		})}
		gen := generation.Service[bool]{Transport: structured.NewOpenAI(&config.Config{AIVerifierAPIURL: "https://fixture.invalid", AIVerifierModel: "fixture", AIVerifierMaxConcurrency: 64}, client)}
		run := func(id string) error {
			task := generation.Task[bool]{ID: id, Capability: "topic_assignment", Tokenizer: "o200k_base",
				Request: modelprovider.StructuredRequest{Model: "fixture", SchemaName: "fixture", Schema: map[string]any{"type": "object"},
					Messages: []modelprovider.Message{{Role: "user", Content: "Return an empty object."}}, MaxInputTokens: 16000, MaxOutputTokens: 64},
				Correction: "Return an empty object.",
				Validate: func(context.Context, []byte) (bool, error) {
					if len(starts) == 1 {
						return false, invalid("quote", "copy the exact quote")
					}
					return true, nil
				}}
			assessment.AccountGeneration(&task, accounting, id, 64)
			_, err := gen.Run(ctx, task)
			return err
		}
		require.NoError(t, run("first"))
		require.Equal(t, 100, s.seed.rpm)
		require.Len(t, starts, 3)
		require.NotEqual(t, bodies[0], bodies[1])
		require.Equal(t, bodies[1], bodies[2])
		require.Len(t, accounting.admitted, 3)
		require.True(t, accounting.rateRetries[maintenanceAttemptKey{"first", 3}])
		require.Equal(t, 300*time.Millisecond, starts[1].Sub(starts[0]))
		require.Equal(t, 7*time.Second, starts[2].Sub(starts[1]))
		var count int
		credit := false
		client.Transport = seedGenerationHTTP(func(*http.Request) (*http.Response, error) {
			count++
			body := "{}"
			if credit {
				body = `{"error":{"code":"insufficient_quota"}}`
			}
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		require.ErrorIs(t, run("limited"), modelprovider.ErrVerifierRateLimit)
		require.Equal(t, 3, count)
		credit = true
		require.ErrorIs(t, run("credit"), modelprovider.ErrCreditBalanceExhausted)
		require.Equal(t, 4, count)
		credit = false
		accounting.seed = nil
		require.ErrorIs(t, run("ordinary"), modelprovider.ErrVerifierRateLimit)
		require.Equal(t, 5, count)
		accounting.seed = s.seed
		accounting.repository = &failedSeedReconciliation{}
		require.ErrorIs(t, run("unreconciled"), contract.ErrAccounting)
		require.Equal(t, 6, count)
	})
}
