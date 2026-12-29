package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

const CleanupBatchSize = 100

var errSelectTrials = errors.New("select expired trials")

type Trial struct {
	ID       uuid.UUID
	Revoked  bool
	Legacy   bool
	Attempts int
}

type ExpiredTeamRepository interface {
	DueTrials(context.Context, int) ([]Trial, error)
	Reschedule(context.Context, Trial, string, string, time.Duration) (bool, error)
}

type TrialEraser interface {
	EraseTrial(context.Context, uuid.UUID) error
}

type Cleaner struct {
	repo     ExpiredTeamRepository
	teams    accessservice.TeamService
	privacy  TrialEraser
	logger   observability.LogProvider
	interval time.Duration
}

func NewCleaner(repo ExpiredTeamRepository, teams accessservice.TeamService, eraser TrialEraser, logger observability.LogProvider, interval time.Duration) *Cleaner {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	return &Cleaner{repo: repo, teams: teams, privacy: eraser, logger: logger, interval: interval}
}

func (c *Cleaner) ready() bool {
	return c != nil && c.repo != nil && c.teams != nil && c.privacy != nil && c.logger != nil
}

func (c *Cleaner) PurgeExpired(ctx context.Context) error {
	if !c.ready() {
		return errors.New("demo cleaner unavailable")
	}
	list, cancel := context.WithTimeout(ctx, 10*time.Second)
	trials, err := c.repo.DueTrials(list, CleanupBatchSize)
	cancel()
	if err != nil {
		return fmt.Errorf("%w: %w", errSelectTrials, err)
	}
	var joined error
	for _, trial := range trials {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := c.process(ctx, trial); err != nil {
			joined = errors.Join(joined, fmt.Errorf("expired trial %s: %w", trial.ID, err))
		}
	}
	return joined
}

func (c *Cleaner) process(ctx context.Context, trial Trial) error {
	started := time.Now()
	work, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var err error
	stage := "revoke"
	if !trial.Revoked {
		err = c.teams.Delete(work, trial.ID, nil, "demo_cleanup", "", "demo-cleanup")
		var apiErr *httperr.APIError
		// A competing cleaner may already have revoked this trial. Privacy
		// independently locks and verifies the tombstone before removing data.
		if errors.As(err, &apiErr) && apiErr.Code == httperr.NOT_FOUND {
			err = nil
		}
	}
	state, reason, next := "completed", "", "none"
	if trial.Legacy {
		state, next = "revoked", "separate_authorization"
	} else if err == nil {
		stage = "erase"
		err = c.privacy.EraseTrial(work, trial.ID)
	}
	var delay time.Duration
	if err != nil {
		state, reason, next = "failed", stage+"_failed", "retry"
		if trial.Legacy {
			delay = c.interval
		} else {
			delay = privacy.RetryDelay(trial.Attempts + 1)
		}
		switch {
		case errors.Is(err, privacy.ErrPrivateMemoryLegalHold):
			state, reason, next = "held", "legal_hold", "recheck_hold"
		case errors.Is(err, privacy.ErrPrivateMemoryOperationConflict):
			state, reason, next = "pending", "privacy_in_progress", "recheck_privacy"
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, privacy.ErrPrivateMemoryLockTimeout):
			reason = "timeout"
		}
		if !trial.Legacy && ctx.Err() == nil {
			record, stop := context.WithTimeout(ctx, 5*time.Second)
			completed, saveErr := c.repo.Reschedule(record, trial, state, reason, delay)
			stop()
			switch {
			case saveErr != nil:
				state, reason, next = "failed", "status_unconfirmed", "check_database"
				err = errors.Join(err, saveErr)
			case completed:
				state, reason, next, err = "completed", "", "none", nil
				delay = 0
			case state == "held" || state == "pending":
				err = nil
			}
		}
	}
	attrs := []observability.LogAttr{
		observability.String("team_id", trial.ID.String()), observability.String("stage", stage),
		observability.String("outcome", state), observability.String("reason_code", reason),
		observability.String("next_action", next), observability.Int("attempt", trial.Attempts+1),
		observability.Int("retry_after_seconds", int(delay.Seconds())), observability.Int("duration_ms", int(time.Since(started).Milliseconds())),
	}
	if err != nil {
		c.logger.Warn("demo_trial_cleanup", attrs...)
	} else {
		c.logger.Info("demo_trial_cleanup", attrs...)
	}
	return err
}

// Run returns an error only for a broken composition. A failed pass must
// remain visible without taking unrelated trials offline.
func (c *Cleaner) Run(ctx context.Context) error {
	if !c.ready() {
		return errors.New("demo cleaner unavailable")
	}
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	failures := 0
	for ctx.Err() == nil {
		started := time.Now()
		if err := c.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
			failures++
			stage, reason := "sweep", "trial_failed"
			if errors.Is(err, errSelectTrials) {
				stage, reason = "select", "database_error"
				if errors.Is(err, context.DeadlineExceeded) {
					reason = "timeout"
				}
			}
			c.logger.Warn("demo_cleanup_sweep_failed",
				observability.String("stage", stage), observability.String("reason_code", reason),
				observability.Int("attempt", failures), observability.Int("duration_ms", int(time.Since(started).Milliseconds())),
				observability.String("next_action", "retry"), observability.Int("interval_seconds", int(c.interval.Seconds())))
		} else {
			failures = 0
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (c *Cleaner) Name() string { return "demo cleanup" }
