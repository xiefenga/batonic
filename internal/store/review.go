package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"time"
)

// Replace the v2 phase constraint in place so all task IDs and foreign
// keys survive. Every v2 run used the coding workspace. CI timing starts
// only when the new dispatcher first observes this particular revision.
const reviewSchema = `
ALTER TABLE tasks ADD COLUMN next_phase TEXT NOT NULL DEFAULT 'Pending'
 CHECK(next_phase IN ('Pending','Coding','Reviewing','Blocked','RunningReview','Repairing','AwaitingMerge','Done'));
UPDATE tasks SET next_phase=phase;
ALTER TABLE tasks DROP COLUMN phase;
ALTER TABLE tasks RENAME COLUMN next_phase TO phase;
ALTER TABLE tasks ADD COLUMN repair_rounds INTEGER NOT NULL DEFAULT 0 CHECK(repair_rounds >= 0);
ALTER TABLE tasks ADD COLUMN ci_started INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN ci_state TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN review_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN issue_state TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN workspace TEXT NOT NULL DEFAULT '';
UPDATE runs SET workspace=(SELECT workspace FROM tasks WHERE tasks.id=runs.task_id);
CREATE UNIQUE INDEX active_run ON runs(task_id) WHERE ended_at IS NULL;
DROP INDEX coding_writer;
CREATE UNIQUE INDEX revision_run ON runs(task_id,role,baseline_sha) WHERE purpose IN ('review','repair');
ALTER TABLE pending_actions RENAME TO initial_actions;
CREATE TABLE pending_actions (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
 kind TEXT NOT NULL CHECK(kind IN ('implement','observe'))
) STRICT;
INSERT INTO pending_actions SELECT * FROM initial_actions;
DROP TABLE initial_actions;
INSERT INTO pending_actions SELECT id,'observe' FROM tasks WHERE phase='Reviewing' AND pull_request>0 AND cancelled=0;
PRAGMA user_version=3;`

func (t Task) running() bool {
	return t.Phase == "Coding" || t.Phase == "RunningReview" || t.Phase == "Repairing"
}

func (t Task) waiting() bool {
	return t.PullRequest > 0 && (t.Phase == "Reviewing" || t.Phase == "AwaitingMerge")
}

// The next poll observes platform state before deciding which role to start.
// Never enqueue a second writer on replay, including while a run is active.
func track(ctx context.Context, tx *sql.Tx, t Task) error {
	if t.waiting() && !t.Cancelled {
		_, err := tx.ExecContext(ctx, `INSERT INTO pending_actions(task_id,kind) VALUES(?,'observe') ON CONFLICT(task_id) DO NOTHING`, t.ID)
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM pending_actions WHERE task_id=? AND kind='observe'`, t.ID)
	return err
}

// ListTracked returns one snapshot per PR awaiting observation, including
// blocked tasks so the dispatcher can still recognize a human merge.
func (s *Store) ListTracked(ctx context.Context, projectID int64) ([]Task, error) {
	return s.listTasks(ctx, projectID, "t.pull_request>0 AND (a.kind='observe' OR t.phase='Blocked')")
}

// ListPoll includes claims and runs even when the issue disappeared from the feed.
func (s *Store) ListPoll(ctx context.Context, projectID int64) ([]Task, error) {
	return s.listTasks(ctx, projectID, `t.phase!='Done' AND (
 a.kind IS NOT NULL OR r.status='running' OR t.pull_request>0 OR
 (t.phase='Blocked' AND (t.reason='termination_unconfirmed' OR (t.reason='startup_fetch' AND f.version=t.version AND f.due>0) OR
 EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=r.id AND x.writer=r.writer
 AND (x.observed=1 OR (x.exited AND r.purpose='resume_coding' AND r.turns=0 AND r.status='blocked'
 AND r.pull_request=0 AND r.reason IN ('ambiguous','uncertain','rate_limit','retry_exhausted')) OR `+uncertainRun+`)))))`)
}

func (s *Store) listTasks(ctx context.Context, projectID int64, filter string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskQuery+`
 WHERE t.project_id=? AND t.cancelled=0 AND t.paused=0 AND (`+filter+`) ORDER BY t.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// Session is the latest saved ACP binding for one role.
type Session struct {
	Agent, Workspace, ID string
	Options              map[string]string
}

// Session returns a zero value for a role with no saved conversation.
func (s *Store) Session(ctx context.Context, t Task, role string) (Session, error) {
	return session(ctx, s.db, t, role)
}

func session(ctx context.Context, r reader, t Task, role string) (Session, error) {
	switch strings.ToLower(role) {
	case "coder":
		role = "Coder"
	case "reviewer":
		role = "Reviewer"
	default:
		return Session{}, errors.New("unknown agent role")
	}
	var ref Session
	var options string
	err := r.QueryRowContext(ctx, `SELECT coalesce(r.agent,''),coalesce(r.workspace,''),coalesce(r.session_id,''),coalesce(r.options,'null')
 FROM tasks t LEFT JOIN runs r ON r.id=(SELECT max(id) FROM runs WHERE task_id=t.id AND role=? AND (turns>0 OR session_id!=''))
 WHERE t.id=? AND t.project_id=? AND t.issue=? AND t.version=? AND t.head_sha=?`, role, t.ID, t.ProjectID, t.Issue, t.Version, t.HeadSHA).Scan(&ref.Agent, &ref.Workspace, &ref.ID, &options)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrStale
	}
	if err != nil {
		return Session{}, err
	}
	if json.Unmarshal([]byte(options), &ref.Options) != nil {
		return Session{}, errors.New("invalid stored session settings")
	}
	return ref, nil
}

func verifySession(ctx context.Context, tx *sql.Tx, t Task, id string, options map[string]string) error {
	if t.Phase == "Coding" {
		return nil
	}
	coder, err := session(ctx, tx, t, "Coder")
	if err != nil {
		return err
	}
	if t.Phase == "Repairing" {
		if coder.ID != id || !maps.Equal(coder.Options, options) {
			return ErrStale
		}
		return nil
	}
	if coder.Agent == t.Agent && coder.ID == id {
		return ErrStale
	}
	prior, err := session(ctx, tx, t, "Reviewer")
	if err != nil {
		return err
	}
	var reused, restore bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs old JOIN runs active ON old.task_id=active.task_id
 WHERE active.id=? AND active.purpose IN ('fresh_review','retry_fresh_review') AND old.role='Reviewer' AND old.session_id=?),
 (SELECT purpose='retry_review' FROM runs WHERE id=?)`, t.RunID, id, t.RunID).Scan(&reused, &restore); err != nil {
		return err
	}
	if reused || restore && prior.ID != id {
		return ErrStale
	}
	if prior.ID != "" && (prior.Agent != t.Agent || !maps.Equal(prior.Options, options)) {
		return ErrStale
	}
	return nil
}

// BeginRun reserves a review or repair on the expected head. The workspace
// and baseline of the original implementation remain on the task.
func (s *Store) BeginRun(ctx context.Context, t Task, purpose, agent, workspace string) (Task, error) {
	return s.beginRun(ctx, t, purpose, agent, workspace, "")
}

// ReviewStalled identifies completed turns without a verdict or further progress.
const ReviewStalled = "review_stalled"

// MissingReview identifies a review without a current verdict. Only a completed
// Reviewer run with this reason is eligible for legacy recovery.
const MissingReview = "review_missing"

// StalledInputs returns consumed fingerprints. For reviews without recorded inputs the first
// guarded observation establishes a baseline without authorizing a prompt.
func (s *Store) StalledInputs(ctx context.Context, t Task, observed string) (string, bool, error) {
	if t.Reason == MissingReview {
		res, err := s.db.ExecContext(ctx, `INSERT INTO review_inputs(run_id,fingerprints)
 SELECT r.id,? FROM runs r JOIN tasks t ON t.id=r.task_id
 JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE r.id=? AND t.id=? AND t.version=? AND t.phase='Blocked' AND t.reason=r.reason
 AND t.paused=0 AND t.cancelled=0 AND t.review_sha=t.head_sha AND t.head_sha=?
 AND r.role='Reviewer' AND r.status='blocked' AND r.reason='review_missing'
 AND r.ended_at IS NOT NULL AND r.turns>0 AND x.exited=1 AND r.session_id<>'' AND r.session_id=?
 AND r.baseline_sha=t.head_sha AND r.head_sha=t.head_sha AND r.pull_request=t.pull_request
 ON CONFLICT DO NOTHING`, observed, t.RunID, t.ID, t.Version, t.HeadSHA, t.SessionID)
		if err != nil {
			return "", false, err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 1 {
			return observed, true, err
		}
	}
	var inputs string
	err := s.db.QueryRowContext(ctx, `SELECT i.fingerprints FROM review_inputs i
 JOIN runs r ON r.id=i.run_id JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer
 WHERE r.id=? AND r.task_id=? AND r.baseline_sha=? AND r.reason=? AND x.exited=1`, t.RunID, t.ID, t.HeadSHA, t.Reason).Scan(&inputs)
	return inputs, false, err
}

// ResumeStalledReview reserves a continuation after the dispatcher verifies new evidence.
func (s *Store) ResumeStalledReview(ctx context.Context, t Task) (Task, error) {
	if t.Reason != ReviewStalled && t.Reason != MissingReview {
		return Task{}, ErrStale
	}
	return s.beginRun(ctx, t, "review", t.Agent, t.RunWorkspace, t.Reason)
}

// ResumeReview reserves a new run for the last interrupted Reviewer session.
// Keep the old run and review SHA intact for audit and cleanup.
func (s *Store) ResumeReview(ctx context.Context, t Task) (Task, error) {
	return s.beginRun(ctx, t, "review", t.Agent, t.RunWorkspace, "interrupted")
}

// FreshGitLabReview reserves an independent review after a completed uncertain turn.
func (s *Store) FreshGitLabReview(ctx context.Context, t Task) (Task, error) {
	return s.beginRun(ctx, t, "review", t.Agent, t.RunWorkspace, "uncertain")
}

func (s *Store) beginRun(ctx context.Context, t Task, purpose, agent, workspace string, recovery string) (Task, error) {
	resume := recovery != ""
	if strings.TrimSpace(agent) == "" || !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace {
		return Task{}, errors.New("expected an agent and absolute workspace")
	}
	role, phase := "Reviewer", "RunningReview"
	switch purpose {
	case "review":
		// The original review keeps its unique revision reservation. Each
		// interrupted run can authorize one audited continuation.
		if recovery == "uncertain" {
			purpose = "fresh_review"
		} else if resume {
			purpose = "resume_review"
		}
	case "repair":
		role, phase = "Coder", "Repairing"
	default:
		return Task{}, errors.New("expected review or repair")
	}
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if resume {
			if current.Phase != "Blocked" || current.Reason != recovery || !current.Reviewed || current.SessionID == "" || current.Agent != agent || current.RunWorkspace != workspace {
				return ErrStale
			}
			var ok bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id=? AND task_id=? AND purpose IN ('review','retry_review','retry_fresh_review','resume_review','fresh_review')
 AND role='Reviewer' AND status='blocked' AND reason=? AND ended_at IS NOT NULL AND baseline_sha=? AND pull_request=? AND turns>0
 AND (reason='interrupted' OR (reason IN ('review_stalled','review_missing') AND head_sha=baseline_sha AND EXISTS(
 SELECT 1 FROM run_recovery x JOIN review_inputs i ON i.run_id=x.run_id
 WHERE x.run_id=runs.id AND x.writer=runs.writer AND x.exited=1))
 OR (reason='uncertain' AND head_sha=baseline_sha AND EXISTS(SELECT 1 FROM gitlab_bots WHERE project_id=?))))`, current.RunID, current.ID, recovery, current.HeadSHA, current.PullRequest, current.ProjectID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return ErrStale
			}
		} else if current.Phase != "Reviewing" {
			return ErrStale
		}
		if current.Paused || current.PullRequest <= 0 || !fullSHA(current.HeadSHA) {
			return ErrStale
		}
		prior, err := session(ctx, tx, *current, role)
		if err != nil {
			return err
		}
		if (recovery == MissingReview || recovery == ReviewStalled) && (prior.ID != current.SessionID || prior.Agent != current.Agent || !maps.Equal(prior.Options, current.Options)) {
			return ErrStale
		}
		if prior.ID != "" && prior.Workspace != workspace {
			return ErrStale
		}
		if role == "Coder" {
			if prior.ID == "" || prior.Agent != agent || current.Workspace != workspace {
				return ErrStale
			}
		} else if strings.EqualFold(current.Workspace, workspace) || current.Reviewed && !resume {
			return ErrStale
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,workspace,baseline_sha,pull_request)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id`, current.ID, s.writer, role, purpose, agent, workspace, current.HeadSHA, current.PullRequest).Scan(&current.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		current.Phase, current.Agent, current.RunWorkspace, current.writer = phase, agent, workspace, s.writer
		current.SessionID, current.Options, current.Turns, current.Reason = "", map[string]string{}, 0, ""
		return nil
	})
}

func safeReason(reason string) bool {
	switch reason {
	case StartupFetch, StartupLaunch, StartupSession, StartupResumeLaunch, StartupResumeSession, "authorization", "workspace", "ambiguous", "agent", "turn_limit", "uncertain", "interrupted", "termination_unconfirmed", "configuration",
		ReviewStalled, "review_missing", "review_dismissed", "review_conflict", "ci_timeout", "ci_infrastructure", "repair_limit",
		"rate_limit", "retry_exhausted", "merge_conflict", "head_changed", "closed_unmerged", "session", "permission", "base_changed", "repair_unverified", "authentication", "issue_closed":
		return true
	}
	return false
}

// ObserveLateReview closes only an unused continuation after a native verdict
// on the original head. Keep the previous run and its session intact.
func (s *Store) ObserveLateReview(ctx context.Context, t Task, previous int64, beforeLaunch bool) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if !s.owns(c) || c.Revoked || c.Phase != "RunningReview" || !c.Reviewed || c.Turns != 0 {
			return ErrStale
		}
		if !beforeLaunch {
			proof, err := readRecovery(ctx, tx, *c)
			if err != nil {
				return err
			}
			if !proof.Exited {
				return ErrStale
			}
		}
		var id int64
		err := tx.QueryRowContext(ctx, `UPDATE runs SET ended_at=unixepoch(),status='verified',head_sha=baseline_sha
 WHERE id=? AND purpose='resume_review' AND status='running' AND turns=0 AND baseline_sha=?
 AND EXISTS (SELECT 1 FROM runs old JOIN run_recovery x ON x.run_id=old.id AND x.writer=old.writer
 WHERE old.id=? AND old.task_id=runs.task_id AND old.role='Reviewer' AND old.turns>0 AND x.exited=1
 AND old.status='blocked' AND old.baseline_sha=runs.baseline_sha AND old.pull_request=runs.pull_request
 AND old.agent=runs.agent AND old.workspace=runs.workspace AND old.session_id<>''
 AND (runs.session_id='' OR runs.session_id=old.session_id)) RETURNING id`, c.RunID, c.HeadSHA, previous).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		c.Phase = "Reviewing"
		return nil
	})
}

// EndRun records the verified result or a fixed blocking reason. A repair
// advances only to a new head and resets observations for that revision.
func (s *Store) EndRun(ctx context.Context, t Task, newHead, reason string) (Task, error) {
	if reason == ReviewStalled {
		return Task{}, ErrStale
	}
	return s.endRun(ctx, t, newHead, reason, "")
}

// StallReview seals the evidence and blocked run in the same transaction.
func (s *Store) StallReview(ctx context.Context, t Task, inputs string) (Task, error) {
	return s.endRun(ctx, t, "", ReviewStalled, inputs)
}

func (s *Store) endRun(ctx context.Context, t Task, newHead, reason, inputs string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if !s.owns(current) || current.Phase == "Coding" {
			return ErrStale
		}
		if current.Revoked && reason != "termination_unconfirmed" {
			reason = "authorization"
		}
		if reason == ReviewStalled {
			r, err := readRecovery(ctx, tx, *current)
			if err != nil {
				return err
			}
			if !r.Exited || current.Phase != "RunningReview" || !current.Reviewed || current.Turns == 0 {
				return ErrStale
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO review_inputs(run_id,fingerprints) VALUES(?,?)`, current.RunID, inputs); err != nil {
				return err
			}
		}
		status, phase := "verified", "Reviewing"
		switch {
		case reason != "":
			if !safeReason(reason) {
				return errors.New("unsupported blocking reason")
			}
			status, phase = "blocked", "Blocked"
		case current.Turns == 0:
			return ErrStale
		case current.Phase == "RunningReview":
			if newHead != "" && newHead != current.HeadSHA {
				return ErrStale
			}
		case current.Phase == "Repairing":
			if !fullSHA(newHead) || strings.EqualFold(current.HeadSHA, newHead) {
				return ErrStale
			}
			var replay bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND baseline_sha=? COLLATE NOCASE)`, current.ID, newHead).Scan(&replay); err != nil {
				return err
			}
			if replay {
				return ErrStale
			}
			current.HeadSHA = newHead
			current.CIState, current.CIStarted, current.Reviewed = "", 0, false
		}
		current.Reason, current.Phase = reason, phase
		_, err := tx.ExecContext(ctx, `UPDATE runs SET ended_at=unixepoch(),status=?,reason=?,head_sha=? WHERE id=?`, status, reason, current.HeadSHA, current.RunID)
		return err
	})
}

// ObserveCI persists the discovery clock once per revision. A previously
// observed check disappearing cannot establish an absence of configured CI.
func (s *Store) ObserveCI(ctx context.Context, t Task, state string) (Task, error) {
	return s.change(ctx, t, func(_ *sql.Tx, current *Task) error {
		if !current.waiting() || current.Paused {
			return ErrStale
		}
		return current.observeCI(state)
	})
}

func (t *Task) observeCI(state string) error {
	switch state {
	case "pending", "empty", "passed", "failed", "infrastructure", "absent":
	default:
		return errors.New("unsupported CI state")
	}
	if t.CIStarted == 0 {
		t.CIStarted = time.Now().Unix()
	}
	if state == "absent" && t.CIState != "" && t.CIState != "absent" {
		state = "empty"
	}
	t.CIState = state
	return nil
}

// Transition persists a waiting state, an intervention or a confirmed merge.
// Issue closure is independent of PR completion.
func (s *Store) Transition(ctx context.Context, t Task, phase, reason, issueState string) (Task, error) {
	issueState = strings.ToLower(issueState)
	switch issueState {
	case "", "open", "closed", "unknown":
	default:
		return Task{}, errors.New("unsupported issue state")
	}
	switch phase {
	case "Done":
		if reason != "" && reason != "merged" {
			return Task{}, ErrStale
		}
	case "Blocked":
		if !safeReason(reason) {
			return Task{}, errors.New("unsupported blocking reason")
		}
	case "Reviewing", "AwaitingMerge":
		if reason != "" {
			return Task{}, ErrStale
		}
	default:
		return Task{}, ErrStale
	}
	return s.change(ctx, t, func(_ *sql.Tx, current *Task) error {
		mergedWhileBlocked := current.Phase == "Blocked" && current.PullRequest > 0 && phase == "Done"
		revoked := current.Phase == "Blocked" && current.Reason == "uncertain" && current.PullRequest > 0 && phase == "Blocked" && reason == "authorization"
		if current.Paused || !current.waiting() && !mergedWhileBlocked && !revoked {
			return ErrStale
		}
		current.Phase, current.Reason = phase, reason
		if issueState != "" {
			current.IssueState = issueState
		}
		return nil
	})
}
