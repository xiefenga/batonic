package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
)

// Startup reasons are recorded only after a failed launch or session open
// with confirmed shutdown. Legacy agent/interrupted blocks lack that proof.
const (
	StartupFetch         = "startup_fetch"
	StartupLaunch        = "startup_launch"
	StartupSession       = "startup_session"
	StartupResumeLaunch  = "startup_resume_launch"
	StartupResumeSession = "startup_resume_session"
)

// StartupFailure reports whether the reason identifies a stopped pre-prompt failure.
func StartupFailure(reason string) bool {
	switch reason {
	case StartupFetch, StartupLaunch, StartupSession, StartupResumeLaunch, StartupResumeSession:
		return true
	}
	return false
}

// RetryStartup reserves a replacement for an ended, sessionless run.
// The failed run remains intact. The unique active_run index also excludes
// writers from other store handles. A restored review must keep its binding.
func (s *Store) RetryStartup(ctx context.Context, t Task, coding bool, prior Session) (Task, error) {
	return s.retryStartup(ctx, t, coding, false, prior, "")
}

// RetryRepair reserves only the exact original Coder after failed initialization or session open.
func (s *Store) RetryRepair(ctx context.Context, t Task, prior Session) (Task, error) {
	return s.retryStartup(ctx, t, false, true, prior, "")
}

// RetryFetch reserves an initial Coder using the provider-verified target tip.
func (s *Store) RetryFetch(ctx context.Context, t Task, tip string) (Task, error) {
	if t.Reason != StartupFetch || !fullSHA(tip) {
		return Task{}, ErrStale
	}
	return s.retryStartup(ctx, t, true, false, Session{}, tip)
}

func (s *Store) retryStartup(ctx context.Context, t Task, coding, repair bool, prior Session, tip string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Paused || c.Pending || c.Turns != 0 || c.SessionID != "" || (!StartupFailure(c.Reason) && (!repair || c.Reason != "session")) ||
			c.Reason != t.Reason || c.Agent != t.Agent || c.RunWorkspace != t.RunWorkspace || c.PullRequest != t.PullRequest || c.CoderID != t.CoderID || c.Target != t.Target || c.Branch != t.Branch {
			return ErrStale
		}
		role, phase, original, purpose, sha := "Reviewer", "RunningReview", "review", "retry_review", c.HeadSHA
		restore := c.Reason == StartupResumeLaunch || c.Reason == StartupResumeSession
		if repair {
			proof, err := readRecovery(ctx, tx, *c)
			if err != nil || !proof.Exited || proof.Observed || proof.Uncertain || !restore && c.Reason != "session" ||
				c.PullRequest <= 0 || c.RunWorkspace != c.Workspace || !branchName(c.Branch) || c.Branch == c.Target {
				return ErrStale
			}
			role, phase, original, purpose = "Coder", "Repairing", "repair", "retry_repair"
			restore = true
		} else if coding {
			if restore || c.PullRequest != 0 || c.HeadSHA != "" || c.Branch != "" || c.RunWorkspace != c.Workspace {
				return ErrStale
			}
			role, phase, original, purpose, sha = "Coder", "Coding", "implementation", "retry_coding", c.BaselineSHA
		} else if c.Reason == StartupFetch || c.PullRequest <= 0 || c.Reviewed || c.RunWorkspace == c.Workspace {
			return ErrStale
		}
		if !fullSHA(sha) || restore != (prior.ID != "") {
			return ErrStale
		}
		if !coding && !restore {
			purpose = "retry_fresh_review"
		}
		if restore {
			saved, err := session(ctx, tx, *c, role)
			if err != nil {
				return err
			}
			// Never fall back to an older conversation if the previous
			// prompted run has lost its session binding.
			var exact bool
			if repair {
				err = tx.QueryRowContext(ctx, `SELECT session_id=? AND agent=? AND workspace=? AND head_sha=? AND pull_request=?
 AND status='verified' AND ended_at IS NOT NULL AND reason='' AND turns>0
 FROM runs WHERE task_id=? AND role='Coder' AND id<? AND (turns>0 OR session_id<>'')
 ORDER BY id DESC LIMIT 1`, prior.ID, c.Agent, c.Workspace, c.HeadSHA, c.PullRequest, c.ID, c.RunID).Scan(&exact)
			} else {
				err = tx.QueryRowContext(ctx, `SELECT baseline_sha=? AND session_id=? FROM runs
 WHERE task_id=? AND role='Reviewer' AND turns>0 ORDER BY id DESC LIMIT 1`, c.ReviewSHA, prior.ID, c.ID).Scan(&exact)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if !exact || prior.Agent != c.Agent || prior.Workspace != c.RunWorkspace || saved.ID != prior.ID || saved.Agent != c.Agent || saved.Workspace != c.RunWorkspace || !maps.Equal(saved.Options, prior.Options) {
				return ErrStale
			}
		}
		if c.Reason == StartupFetch {
			proof, err := readRecovery(ctx, tx, *c)
			if err != nil || !proof.Exited || proof.Observed || proof.Uncertain || proof.Verdict != "" || c.FetchCategory == "" || c.RepairRounds != 0 || c.ReviewSHA != "" || tip == "" {
				return ErrStale
			}
			var unsafe bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND
 (role!='Coder' OR purpose NOT IN ('implementation','retry_coding','unstarted_implementation') OR turns!=0 OR session_id!='' OR head_sha!='' OR pull_request!=0
 OR status!='blocked' OR ended_at IS NULL OR (reason NOT IN ('startup_fetch','startup_launch','startup_session') AND NOT (purpose='unstarted_implementation' AND reason='not_launched'))))`, c.ID).Scan(&unsafe)
			if err != nil {
				return err
			}
			if unsafe {
				return ErrStale
			}
		} else {
			tip = sha
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace,pull_request)
 SELECT task_id,?,role,?,agent,?,workspace,pull_request FROM runs
 WHERE id=? AND task_id=? AND role=? AND purpose IN (?,?)
 AND status='blocked' AND reason=? AND ended_at IS NOT NULL AND turns=0 AND session_id=''
 AND baseline_sha=? AND pull_request=? AND head_sha=?
 AND NOT EXISTS(SELECT 1 FROM runs old WHERE old.task_id=? AND old.role=? AND old.baseline_sha=? AND old.turns>0)
 ON CONFLICT DO NOTHING RETURNING id`, s.writer, purpose, tip, c.RunID, c.ID, role, original, purpose, c.Reason, sha, c.PullRequest, c.HeadSHA, c.ID, role, sha).Scan(&c.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		if coding {
			if err := bindCodingIssue(ctx, tx, c, t.IssueDigest); err != nil {
				return err
			}
			c.BaselineSHA = tip
			if c.FetchCategory == "transport" {
				c.FetchAttempt++
			}
			c.FetchCategory, c.FetchDue, c.FetchProviderUntil = "", 0, 0
		}
		c.Phase, c.Reason, c.writer = phase, "", s.writer
		return nil
	})
}

// ResumeSession reserves the first prompt in a saved, unprompted session.
// Copy the binding from the certified run, never from caller-provided options.
func (s *Store) ResumeSession(ctx context.Context, t Task) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "interrupted" || c.Paused || c.Pending || c.Turns != 0 || c.SessionID == "" || c.SessionID != t.SessionID || !maps.Equal(c.Options, t.Options) || c.Agent != t.Agent || c.RunWorkspace != t.RunWorkspace {
			return ErrStale
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil || !proof.Exited || proof.Observed || proof.PullRequest != c.PullRequest {
			return ErrStale
		}
		phase, purpose := "", ""
		switch {
		case proof.Role == "Coder" && c.PullRequest == 0 && proof.Baseline == c.BaselineSHA && c.Workspace == c.RunWorkspace && (proof.Purpose == "implementation" || proof.Purpose == "retry_coding"):
			if err := bindCodingIssue(ctx, tx, c, t.IssueDigest); err != nil {
				return err
			}
			phase, purpose = "Coding", "retry_coding"
		case proof.Role == "Coder" && c.PullRequest > 0 && proof.Baseline == c.HeadSHA && c.Workspace == c.RunWorkspace && proof.IsRepair():
			phase, purpose = "Repairing", "retry_repair"
		case proof.Role == "Reviewer" && c.PullRequest > 0 && proof.Baseline == c.HeadSHA && !c.Reviewed && c.Workspace != c.RunWorkspace && (proof.Purpose == "review" || proof.Purpose == "retry_review" || proof.Purpose == "retry_fresh_review"):
			phase, purpose = "RunningReview", "retry_review"
		default:
			return ErrStale
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace,pull_request,session_id,options)
 SELECT task_id,?,role,?,agent,baseline_sha,workspace,pull_request,session_id,options FROM runs
 WHERE id=? AND status='blocked' AND reason='interrupted' AND ended_at IS NOT NULL AND head_sha=?
 AND NOT EXISTS(SELECT 1 FROM runs old WHERE old.task_id=runs.task_id AND old.role=runs.role AND old.baseline_sha=runs.baseline_sha AND old.turns>0)
 ON CONFLICT DO NOTHING RETURNING id`, s.writer, purpose, c.RunID, c.HeadSHA).Scan(&c.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		c.Phase, c.Reason, c.writer = phase, "", s.writer
		return err
	})
}

// UpdateFetchRetry charges a transient provider read to the same budget as
// Git failures. A zero due time disarms the wakeup.
func (s *Store) UpdateFetchRetry(ctx context.Context, t Task, attempt int, due, providerUntil int64) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if current.Phase != "Blocked" || current.Reason != StartupFetch || current.FetchCategory != "transport" || current.FetchDue == 0 || current.Paused ||
			(attempt != current.FetchAttempt+1 && (attempt != current.FetchAttempt || due != 0)) {
			return ErrStale
		}
		current.FetchAttempt, current.FetchDue, current.FetchProviderUntil = attempt, due, providerUntil
		_, err := tx.ExecContext(ctx, `UPDATE fetch_failures SET attempt=?,due=?,provider_until=?,version=? WHERE run_id=? AND version=?`, attempt, due, providerUntil, t.Version+1, t.RunID, t.Version)
		return err
	})
}
