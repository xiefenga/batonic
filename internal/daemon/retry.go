package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

// Only read sites can request another admission. Never infer replay safety
// from a network error returned by an arbitrary job.
type retryRead struct {
	stage string
	cause error
}

func (r retryRead) Error() string { return "retry platform observation" }
func (r retryRead) Unwrap() error { return r.cause }

func taskRetry(t store.Task) store.Retry {
	return store.Retry{ProjectID: t.ProjectID, Issue: t.Issue, TaskID: t.ID, Version: t.Version, Head: t.HeadSHA}
}

func workerRetry(t store.Task) store.Retry {
	key := taskRetry(t)
	key.Worker = true
	return key
}

func providerUntil(cause error) int64 {
	if hint := platform.RetryAt(cause); !hint.IsZero() {
		return hint.UnixNano()
	}
	return 0
}

func (d dispatcher) readDelay(now time.Time, attempt int, cause error) time.Duration {
	return max(retryDelay(d.cfg.Execution.RetryInterval, attempt), platform.RetryAt(cause).Sub(now))
}

func (s *scheduler) plan(ctx context.Context, d dispatcher, key store.Retry, attempt int, read retryRead) (store.Retry, time.Duration, error) {
	now := s.now()
	delay := d.readDelay(now, attempt, read.cause)
	key.Limit = d.cfg.Execution.MaxRetries
	key.Attempt = attempt + 1
	key.Due = now.Add(delay)
	key.ProviderUntil = providerUntil(read.cause)
	key.Stage = read.stage
	key.Reason = "temporary"
	switch {
	case errors.Is(read.cause, platform.ErrRateLimit):
		key.Reason = "rate_limit"
	case read.stage == "ci" && read.cause == nil:
		key.Reason = "ci_infrastructure"
	case read.stage == "mergeability":
		key.Reason = "mergeability_pending"
	}
	return key, delay, d.db.SaveRetry(ctx, key)
}

func (s *scheduler) runJob(j *job) {
	// Only an explicit, version-bound startup request may resume its
	// dependency lookup. Saving the read never schedules a replacement writer.
	if j.resume.Version != 0 && j.tracked == nil {
		t, err := j.d.db.Task(j.ctx, j.d.p.ID, j.issue.Number)
		if err != nil || t.Version != j.resume.Version {
			j.err = store.ErrStale
			return
		}
		j.tracked = &t
	}
	if j.tracked != nil && j.attempt == 0 {
		saved, err := j.d.db.ReadRetry(j.ctx, taskRetry(*j.tracked))
		if err != nil {
			j.err = err
			return
		}
		j.saved = saved
		if saved.Limit > 0 {
			j.d.cfg.Execution.MaxRetries = min(j.d.cfg.Execution.MaxRetries, saved.Limit)
		}
		j.attempt = saved.Attempt
		if delay := saved.Due.Sub(s.now()); delay > 0 {
			j.delay = delay
			return
		}
	}
	if j.attempt > 0 && !j.d.registered(j.ctx) {
		j.err = store.ErrStale
		return
	}
	j.result, j.err = j.d.process(j.ctx, &j.candidate, j.attempt)
	var read retryRead
	if errors.As(j.err, &read) {
		j.saved, j.delay, j.err = s.plan(j.ctx, j.d, workerRetry(*j.tracked), j.attempt, read)
		j.attempt++
	} else if j.err == nil {
		j.err = j.d.finishObservation(j.ctx, j.saved)
	}
}

// An unchanged dependency wait or pending mergeability can complete a poll
// without a version change. Only retire the timer consumed by this read.
// A queued run still needs the same budget for its dispatch checks.
func (d dispatcher) finishObservation(ctx context.Context, saved store.Retry) error {
	if saved.Attempt > 0 {
		return d.db.FinishRead(ctx, saved)
	}
	return nil
}

// A failed discovery has no task to block. Keep its spent budget until
// discovery succeeds, allowing just one probe per subsequent poll.
func (s *scheduler) discover(ctx context.Context, d dispatcher, number int64, onWait func()) ([]platform.Issue, error) {
	key := store.Retry{ProjectID: d.p.ID, Issue: number}
	saved, err := d.db.ReadRetry(ctx, key)
	if err != nil {
		return nil, err
	}
	if d.live != nil {
		d.live.discoveryDue = time.Time{}
	}
	delay := saved.Due.Sub(s.now())
	for attempt := saved.Attempt; ; attempt++ {
		if delay > 0 {
			// The live loop can keep observing known issues while discovery
			// waits. A manual poll owns its timers until the pass completes.
			if d.live != nil {
				d.live.discoveryDue = saved.Due
				return nil, nil
			}
			if onWait != nil {
				onWait()
				onWait = nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-d.observations.done():
				return nil, errors.Join(store.ErrStale, d.db.ClearRetry(ctx, saved))
			case <-s.after(delay):
			}
		}
		if d.observations.stale() || attempt > 0 && !d.registered(ctx) {
			return nil, store.ErrStale
		}
		issues, err := d.issues(ctx, number)
		if !platform.Retryable(err) {
			if saved.Stage != "" {
				err = errors.Join(err, d.db.ClearRetry(ctx, saved))
			}
			return issues, err
		}
		if attempt >= d.cfg.Execution.MaxRetries {
			key.Stage, key.Attempt, key.Reason = "discovery", attempt, "temporary"
			if errors.Is(err, platform.ErrRateLimit) {
				key.Reason = "rate_limit"
			}
			key.Due = platform.RetryAt(err)
			if key.Due.IsZero() {
				key.Due = s.now()
			}
			return nil, errors.Join(err, d.db.SaveRetry(ctx, key))
		}
		saved, delay, err = s.plan(ctx, d, key, attempt, retryRead{"discovery", err})
		if err != nil {
			return nil, err
		}
	}
}
