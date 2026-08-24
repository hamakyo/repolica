// Package daemon provides a signal-friendly interval runner for Repolica's
// one-shot synchronization service.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Job is one complete synchronization attempt.
type Job func(context.Context) error

// Scheduler runs a job immediately and then at the configured interval. One
// scheduler serializes runs, and RunOnce also serializes callers that invoke
// it directly, so a slow run can never overlap a later run.
type Scheduler struct {
	Interval time.Duration
	Job      Job
	OnError  func(error)

	mu sync.Mutex
}

// RunOnce executes one job while holding the scheduler's overlap gate.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("daemon run requires a non-nil context")
	}
	if s == nil || s.Job == nil {
		return fmt.Errorf("daemon job is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Job(ctx)
}

// Run starts the immediate-plus-interval loop. Context cancellation is a
// clean shutdown and returns nil; job failures are reported through OnError
// and do not terminate future scheduled attempts.
func (s *Scheduler) Run(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("daemon requires a non-nil context")
	}
	if s == nil || s.Job == nil {
		return fmt.Errorf("daemon job is required")
	}
	if s.Interval <= 0 {
		return fmt.Errorf("daemon interval must be greater than zero")
	}

	// The first run is attempted before the ticker starts, just like all later
	// runs; errors are intentionally non-fatal for daemon mode.
	_ = s.runAndReport(ctx)
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = s.runAndReport(ctx)
		}
	}
}

func (s *Scheduler) runAndReport(ctx context.Context) error {
	err := s.RunOnce(ctx)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && s.OnError != nil {
		s.OnError(err)
	}
	return err
}
