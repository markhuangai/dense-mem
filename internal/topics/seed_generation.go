package topics

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
)

// Each local server owns one fixed share. Neither completion nor failure of
// another dataset transfers any of its capacity to this process.
type seedGenerationPacer struct {
	workers, shares int
	logger          *slog.Logger
	turn            chan struct{}

	mu                              sync.Mutex
	stopped                         chan struct{}
	paused                          bool
	generation                      uint64
	rpm                             int
	next, healthySince, lastSuccess time.Time
	since                           time.Time
	requests, throttled             int
}

// WithSeedGeneration is configured once, on a disposable local Topic server.
// The runner must still verify the restore and issue the native resume command.
func (s *MaintenanceService) WithSeedGeneration(run string, workers int) {
	shares := 4
	if strings.HasSuffix(run, "-hotpotqa") {
		shares = 1
	}
	s.seed = &seedGenerationPacer{
		workers: workers, shares: shares, logger: s.deps.Logger, rpm: 200, generation: 1,
		turn: make(chan struct{}, 1), stopped: make(chan struct{}),
	}
	s.seed.setPaused(true)
}

func generationWorkers(accounting assessment.AttemptAccounting) int {
	if a, ok := accounting.(*maintenanceAttemptAccounting); ok && a.seed != nil {
		// Four scheduler turns can run together. The shared transport gate
		// bounds the process even when the division does not come out evenly.
		return (a.seed.workers + 3) / 4
	}
	return 4
}

func (p *seedGenerationPacer) setPaused(paused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused == paused {
		return
	}
	p.paused = paused
	p.healthySince = time.Time{}
	if paused {
		close(p.stopped)
	} else {
		p.stopped = make(chan struct{})
	}
}

// Only one caller can enter durable admission at a time. Retain the pause
// signal across the database call, even if another resume follows quickly.
func (p *seedGenerationPacer) acquire(ctx context.Context) (<-chan struct{}, error) {
	p.mu.Lock()
	stop := p.stopped
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-stop:
		return nil, contract.ErrMaintenancePaused
	case p.turn <- struct{}{}:
	}
	if _, err := p.ready(ctx, stop, false); err != nil {
		p.release()
		return nil, err
	}
	return stop, nil
}

// A concurrent 429 can extend the cooldown during PostgreSQL admission.
// Check it again and assign the rate generation in the same critical section.
func (p *seedGenerationPacer) ready(ctx context.Context, stop <-chan struct{}, dispatch bool) (uint64, error) {
	for {
		p.mu.Lock()
		if p.paused || stop != p.stopped {
			p.mu.Unlock()
			return 0, contract.ErrMaintenancePaused
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return 0, err
		}
		now := time.Now()
		delay := p.next.Sub(now)
		if delay <= 0 {
			if dispatch {
				p.recordDispatch(now)
			}
			generation := p.generation
			p.mu.Unlock()
			return generation, nil
		}
		p.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
		case <-stop:
		}
		timer.Stop()
	}
}

func (p *seedGenerationPacer) release() { <-p.turn }

func (p *seedGenerationPacer) interval() time.Duration {
	return time.Minute * time.Duration(p.shares) / time.Duration(p.rpm)
}

func (p *seedGenerationPacer) recordDispatch(now time.Time) {
	p.next = now.Add(p.interval())
	if p.since.IsZero() {
		p.since = now
		p.report(now, "start")
	} else if now.Sub(p.since) >= time.Minute {
		p.report(now, "progress")
	}
	p.requests++
}

func (p *seedGenerationPacer) report(now time.Time, reason string) {
	if p.logger != nil {
		p.logger.Info("topic_seed_generation_rate", "reason", reason, "workers", p.workers,
			"target_rpm", float64(p.rpm)/float64(p.shares), "elapsed_ms", now.Sub(p.since).Milliseconds(),
			"requests", p.requests, "http_429", p.throttled)
	}
	p.since, p.requests, p.throttled = now, 0, 0
}

// Track transport health independently of semantic validation. Native retries
// still go through admission, and a terminal failure is never retried here.
func (p *seedGenerationPacer) observe(generation uint64, failure *modelprovider.ProviderFailureMetadata) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if failure != nil {
		p.healthySince = time.Time{}
		if failure.StatusCode != 429 {
			return
		}
		p.throttled++
		// Concurrent responses to the old rate may extend the cooldown but
		// must not push through multiple steps before trying the lower rate.
		if until := now.Add(failure.RetryAfter); until.After(p.next) {
			p.next = until
		}
		if generation == p.generation {
			p.generation++
			if p.rpm > 200 {
				p.rpm -= 200
			} else {
				p.rpm = max(50, p.rpm/2)
			}
			if until := now.Add(p.interval()); until.After(p.next) {
				p.next = until
			}
			p.report(now, "rate_limited")
		}
		return
	}
	if generation != p.generation || p.paused {
		return
	}
	// A quiet server supplies no evidence of sustained provider capacity.
	if p.healthySince.IsZero() || now.Sub(p.lastSuccess) > time.Minute {
		p.healthySince = now
	}
	p.lastSuccess = now
	if p.rpm < 800 && now.Sub(p.healthySince) >= 5*time.Minute {
		p.rpm = min(p.rpm*2, p.rpm+200)
		p.healthySince = now
		p.report(now, "healthy")
	}
}
