package daemon

import (
	"context"
	"time"

	"github.com/xiefenga/batonic/internal/store"
)

// reconcileSubmission never converts a timeout into absence. Polling can
// confirm a verdict, but only a local transport rejection permits another
// prompt. Two complete observations are required even on the last turn.
func (d dispatcher) reconcileSubmission(ctx context.Context, t store.Task, f followup, sub store.Submission) (bool, string) {
	limit := min(2, d.cfg.Execution.MaxRetries)
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, "interrupted"
			case <-time.After(retryDelay(d.cfg.Execution.RetryInterval, attempt-1)):
			}
		}
		received, reason := d.checkTurn(ctx, t, &f, true)
		if received || reason != "" && reason != "uncertain" {
			return received, reason
		}
		if reason == "" && !sub.Possible {
			if sub.Retries >= limit || sub.Turns >= d.cfg.Execution.MaxTurns {
				return false, "review_submission_limit"
			}
			// beforeTurn takes the second snapshot immediately before reservation.
			return false, ""
		}
		if attempt >= limit {
			if d.lab != nil && reason == "uncertain" {
				return false, "uncertain"
			}
			return false, "review_submission_uncertain"
		}
	}
}
