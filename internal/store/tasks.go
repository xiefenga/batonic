package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

// A project already uniquely identifies a host and repository. Keep the
// Coder binding in the claim and never deduplicate by issue number alone.
const taskSchema = `
CREATE TABLE tasks (
 id INTEGER PRIMARY KEY,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 issue INTEGER NOT NULL CHECK(issue > 0),
 coder_id INTEGER NOT NULL,
 version INTEGER NOT NULL DEFAULT 1,
 phase TEXT NOT NULL DEFAULT 'Pending' CHECK(phase IN ('Pending','Coding','Reviewing','Blocked')),
 paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),
 cancelled INTEGER NOT NULL DEFAULT 0 CHECK(cancelled IN (0,1)),
 workspace TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 branch TEXT NOT NULL DEFAULT '',
 head_sha TEXT NOT NULL DEFAULT '',
 pull_request INTEGER NOT NULL DEFAULT 0 CHECK(pull_request >= 0),
 reason TEXT NOT NULL DEFAULT '',
 UNIQUE(project_id,issue),
 FOREIGN KEY(project_id,coder_id) REFERENCES project_apps(project_id,bot_id)
) STRICT;
CREATE TABLE pending_actions (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
 kind TEXT NOT NULL CHECK(kind='implement')
) STRICT;
CREATE TABLE runs (
 id INTEGER PRIMARY KEY,
 task_id INTEGER NOT NULL REFERENCES tasks(id),
 writer TEXT NOT NULL,
 role TEXT NOT NULL,
 purpose TEXT NOT NULL,
 agent TEXT NOT NULL,
 baseline_sha TEXT NOT NULL,
 session_id TEXT NOT NULL DEFAULT '',
 options TEXT NOT NULL DEFAULT '{}',
 turns INTEGER NOT NULL DEFAULT 0 CHECK(turns >= 0),
 started_at INTEGER NOT NULL DEFAULT (unixepoch()),
 ended_at INTEGER,
 status TEXT NOT NULL DEFAULT 'running' CHECK(status IN ('running','verified','blocked','cancelled')),
 reason TEXT NOT NULL DEFAULT '',
 head_sha TEXT NOT NULL DEFAULT '',
 pull_request INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX task_runs ON runs(task_id,id);
CREATE UNIQUE INDEX coding_writer ON runs(task_id) WHERE role='Coder' AND ended_at IS NULL;
PRAGMA user_version=2;`

// Task is one durable task snapshot, including its most recent run.
// Use the newly returned version after each successful operation.
type Task struct {
	FetchProviderUntil                           int64 // Provider lower bound in Unix nanoseconds.
	RetryStep                                    string
	RetryLimit                                   int
	RepairOffer, Grant                           string
	InitialSHA                                   string // Original implementation baseline, even after fetch retries.
	FetchCategory                                string
	FetchAttempt                                 int
	FetchDue                                     int64 // Unix milliseconds, zero when no automatic retry is scheduled.
	IssueDigest                                  string
	SettingsDigest                               string
	ID, ProjectID, Issue, CoderID                int64
	Version, RunID, PullRequest                  int64
	Phase, Agent, Workspace, SessionID           string
	BaselineSHA, Target, Branch, HeadSHA, Reason string
	Options                                      map[string]string
	Turns, RepairRounds                          int
	CIStarted                                    int64
	CIState, ReviewSHA, IssueState, RunWorkspace string
	Reviewed                                     bool
	Pending, Paused, Cancelled, Revoked          bool
	SyncTarget                                   string
	SyncCombined                                 bool
	writer                                       string
}

// Outcome records a verified pull request or a fixed blocking reason.
// Never pass agent responses, command output or diagnostic text.
type Outcome struct {
	FetchProviderUntil      int64
	FetchDeferred           bool // A dependency stopped a reserved fetch before launch.
	FetchCategory           string
	FetchDue                int64
	BeforeLaunch            bool // The owner confirmed no ACP process or remote mutation started.
	PullRequest             int64
	Branch, HeadSHA, Reason string
}

// ErrStale indicates another transition won or this store cannot dispatch the action.
var ErrStale = errors.New("task changed or no longer dispatchable; check its current state")

// Claim creates an implementation action once for a registered project and
// issue. Replays return the current task without mutating it.
func (s *Store) Claim(ctx context.Context, projectID, issue int64) (Task, bool, error) {
	return s.claim(ctx, projectID, issue, "")
}

// ClaimConfigured pins the nonsecret settings digest in the claim transaction.
func (s *Store) ClaimConfigured(ctx context.Context, projectID, issue int64, digest string) (Task, bool, error) {
	if len(digest) != 64 || !fullSHA(digest) {
		return Task{}, false, ErrStale
	}
	return s.claim(ctx, projectID, issue, digest)
}

func (s *Store) claim(ctx context.Context, projectID, issue int64, digest string) (Task, bool, error) {
	if projectID <= 0 || issue <= 0 {
		return Task{}, false, errors.New("expected a registered project and positive issue number")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO tasks(project_id,issue,coder_id,gitlab)
 SELECT project_id,?1,bot_id,0 FROM project_apps WHERE project_id=?2 AND role='Coder'
 UNION ALL SELECT project_id,?1,coder_id,1 FROM gitlab_bots WHERE project_id=?2
 ON CONFLICT(project_id,issue) DO NOTHING RETURNING id`, issue, projectID).Scan(&id)
	created := err == nil
	if created {
		if digest != "" {
			if _, err = tx.ExecContext(ctx, `INSERT INTO task_settings(task_id,digest) VALUES(?,?)`, id, digest); err != nil {
				return Task{}, false, err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO pending_actions(task_id,kind) VALUES(?,'implement')`, id); err != nil {
			return Task{}, false, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, err
	}
	task, err := readTask(ctx, tx, projectID, issue)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, ErrNotFound
	}
	if err != nil {
		return Task{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, false, err
	}
	return task, created, nil
}

// Task loads the issue's task and latest run in one consistent read.
// It returns sql.ErrNoRows if no claim exists.
func (s *Store) Task(ctx context.Context, projectID, issue int64) (Task, error) {
	return readTask(ctx, s.db, projectID, issue)
}

const taskQuery = `SELECT coalesce((SELECT snapshot FROM repair_offers WHERE task_id=t.id),''),coalesce((SELECT snapshot FROM repair_grants WHERE task_id=t.id AND retired=0 AND used_by IS NULL),''),t.id,t.project_id,t.issue,t.coder_id,t.version,t.phase,t.paused,t.cancelled,
 t.workspace,t.target,t.branch,t.head_sha,t.pull_request,t.reason,coalesce(a.kind='implement',0),
 t.repair_rounds,t.ci_started,t.ci_state,t.review_sha,t.issue_state,coalesce(r.workspace,''),
 coalesce(r.id,0),coalesce(r.writer,''),coalesce(r.agent,''),coalesce((SELECT baseline_sha FROM runs WHERE task_id=t.id AND purpose IN ('implementation','retry_coding') ORDER BY id DESC LIMIT 1),''),
 coalesce(r.session_id,''),coalesce(r.options,'{}'),coalesce(r.turns,0),coalesce(r.status='running' AND r.reason='authorization',0)
, coalesce((SELECT digest FROM task_settings WHERE task_id=t.id),'')
 ,coalesce(f.category,''),coalesce(f.attempt,(SELECT coalesce(max(past.attempt+1),0) FROM fetch_failures past JOIN runs old ON old.id=past.run_id WHERE old.task_id=t.id AND past.category='transport')),
 CASE WHEN f.version=t.version THEN f.due ELSE 0 END,coalesce(f.provider_until,0),
 coalesce((SELECT baseline_sha FROM runs WHERE task_id=t.id AND purpose='implementation' ORDER BY id LIMIT 1),'')
, coalesce((SELECT digest FROM coding_issues WHERE task_id=t.id),'')
,coalesce(q.step,''),coalesce(q.budget,0),coalesce(sy.target,''),coalesce(sy.combined,0)
 FROM tasks t LEFT JOIN retry_requests q ON q.task_id=t.id AND q.version=t.version LEFT JOIN pending_actions a ON a.task_id=t.id
 LEFT JOIN runs r ON r.id=(SELECT max(id) FROM runs WHERE task_id=t.id)
 LEFT JOIN target_syncs sy ON sy.run_id=r.id
 LEFT JOIN fetch_failures f ON f.run_id=r.id
`

func readTask(ctx context.Context, r reader, projectID, issue int64) (Task, error) {
	return scanTask(r.QueryRowContext(ctx, taskQuery+" WHERE t.project_id=? AND t.issue=?", projectID, issue))
}

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var task Task
	var options string
	err := row.Scan(
		&task.RepairOffer, &task.Grant, &task.ID, &task.ProjectID, &task.Issue, &task.CoderID, &task.Version, &task.Phase, &task.Paused, &task.Cancelled,
		&task.Workspace, &task.Target, &task.Branch, &task.HeadSHA, &task.PullRequest, &task.Reason, &task.Pending,
		&task.RepairRounds, &task.CIStarted, &task.CIState, &task.ReviewSHA, &task.IssueState, &task.RunWorkspace,
		&task.RunID, &task.writer, &task.Agent, &task.BaselineSHA, &task.SessionID, &options, &task.Turns, &task.Revoked, &task.SettingsDigest, &task.FetchCategory, &task.FetchAttempt, &task.FetchDue, &task.FetchProviderUntil, &task.InitialSHA, &task.IssueDigest, &task.RetryStep, &task.RetryLimit, &task.SyncTarget, &task.SyncCombined)
	if err != nil {
		return Task{}, err
	}
	task.Reviewed = task.ReviewSHA != "" && task.ReviewSHA == task.HeadSHA
	if json.Unmarshal([]byte(options), &task.Options) != nil {
		return Task{}, errors.New("invalid stored session settings")
	}
	return task, nil
}

// change uses the store's immediate SQLite transaction to compare and update
// the task, its action and run as a unit. All callbacks perform local SQL only.
func (s *Store) change(ctx context.Context, expected Task, apply func(*sql.Tx, *Task) error) (Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer func() { _ = tx.Rollback() }()
	task, err := readTask(ctx, tx, expected.ProjectID, expected.Issue)
	if err != nil {
		return Task{}, err
	}
	if task.ID != expected.ID || task.Version != expected.Version || task.RunID != expected.RunID ||
		task.HeadSHA != expected.HeadSHA || task.BaselineSHA != expected.BaselineSHA || task.Cancelled {
		return Task{}, ErrStale
	}
	if err := apply(tx, &task); err != nil {
		// Recovery may refresh display-only CI progress on an otherwise identical poll.
		if errors.Is(err, errUnchanged) {
			return expected, tx.Commit()
		}
		return Task{}, err
	}
	if err := updateGrant(ctx, tx, &task); err != nil {
		return Task{}, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE tasks SET version=version+1,phase=?,paused=?,cancelled=?,workspace=?,target=?,branch=?,head_sha=?,pull_request=?,reason=?,
 repair_rounds=?,ci_started=?,ci_state=?,review_sha=?,issue_state=? WHERE id=? AND version=? RETURNING version`,
		task.Phase, task.Paused, task.Cancelled, task.Workspace, task.Target, task.Branch, task.HeadSHA, task.PullRequest, task.Reason,
		task.RepairRounds, task.CIStarted, task.CIState, task.ReviewSHA, task.IssueState, task.ID, task.Version).Scan(&task.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrStale
	}
	if err != nil {
		return Task{}, err
	}
	task.RetryStep = ""
	task.RetryLimit = 0
	if task.PullRequest > 0 {
		if err := track(ctx, tx, task); err != nil {
			return Task{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return task, nil
}

func consume(ctx context.Context, tx *sql.Tx, t *Task) error {
	if !t.Pending || t.Phase != "Pending" {
		return ErrStale
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM pending_actions WHERE task_id=? AND kind='implement'`, t.ID)
	t.Pending = false
	t.Reason = ""
	return err
}

func fullSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

// The platform verifies refs. Also reject credential-bearing URLs and raw
// diagnostics accidentally passed as ref metadata at the storage boundary.
func branchName(s string) bool {
	return s != "" && !strings.ContainsAny(s, " :\\~^?*[\t\r\n\x00") && !strings.Contains(s, "..")
}

// The dispatcher verifies the old content hash before requesting an upgrade.
// Commit the identity with the reservation, never with a later ACP callback.
// An existing identity cannot be replaced by a new identity or a legacy hash.
func bindCodingIssue(ctx context.Context, tx *sql.Tx, c *Task, digest string) error {
	if c.IssueDigest == digest {
		return nil
	}
	if c.IssueDigest != "" && (!fullSHA(c.IssueDigest) || !strings.HasPrefix(digest, "id:")) {
		return ErrStale
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO coding_issues(task_id,digest) VALUES(?,?)
 ON CONFLICT(task_id) DO UPDATE SET digest=excluded.digest`, c.ID, digest); err != nil {
		return err
	}
	c.IssueDigest = digest
	return nil
}

// Begin consumes the pending action and reserves the writer before preparing
// the workspace. Opening the database again never transfers a running writer.
func (s *Store) Begin(ctx context.Context, t Task, agent, workspace, baselineSHA, target string) (Task, error) {
	if strings.TrimSpace(agent) == "" || !filepath.IsAbs(workspace) || !fullSHA(baselineSHA) || !branchName(target) {
		return Task{}, errors.New("expected an agent, absolute workspace, baseline commit and target branch")
	}
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		// Only an unused legacy claim can acquire its initial settings.
		if current.SettingsDigest == "" && t.SettingsDigest != "" {
			if current.RunID != 0 || len(t.SettingsDigest) != 64 || !fullSHA(t.SettingsDigest) {
				return ErrStale
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_settings(task_id,digest) VALUES(?,?)`, current.ID, t.SettingsDigest); err != nil {
				return err
			}
			current.SettingsDigest = t.SettingsDigest
		}
		if current.SettingsDigest != t.SettingsDigest {
			return ErrStale
		}
		if current.Paused || current.Target != "" && current.Target != target {
			return ErrStale
		}
		if err := consume(ctx, tx, current); err != nil {
			return err
		}
		if err := bindCodingIssue(ctx, tx, current, t.IssueDigest); err != nil {
			return err
		}
		current.Phase, current.Agent, current.Workspace, current.RunWorkspace = "Coding", agent, workspace, workspace
		current.InitialSHA, current.BaselineSHA, current.Target, current.writer = baselineSHA, baselineSHA, target, s.writer
		return tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace)
 VALUES(?,?,'Coder','implementation',?,?,?) RETURNING id`, current.ID, s.writer, agent, baselineSHA, workspace).Scan(&current.RunID)
	})
}

func (s *Store) owns(t *Task) bool {
	return t.running() && !t.Paused && t.writer == s.writer
}

// SaveSession binds the exact opaque ACP ID and effective options once,
// before a prompt can be reserved.
func (s *Store) SaveSession(ctx context.Context, t Task, sessionID string, options map[string]string) (Task, error) {
	if strings.TrimSpace(sessionID) == "" {
		return Task{}, errors.New("expected a nonempty session ID")
	}
	data, err := json.Marshal(options)
	if err != nil {
		return Task{}, err
	}
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if !s.owns(current) || current.SessionID != "" {
			return ErrStale
		}
		if err := verifySession(ctx, tx, *current, sessionID, options); err != nil {
			return err
		}
		current.SessionID, current.Options = sessionID, maps.Clone(options)
		_, err := tx.ExecContext(ctx, `UPDATE runs SET session_id=?,options=? WHERE id=?`, sessionID, string(data), current.RunID)
		return err
	})
}

// RevokeRun denies further prompts and credentials without ending a running
// process or invalidating the supervisor's version for exit certification.
func (s *Store) RevokeRun(ctx context.Context, t Task) error {
	var id int64
	return s.db.QueryRowContext(ctx, `UPDATE runs SET reason='authorization'
 WHERE id=? AND task_id=? AND writer=? AND status='running' AND ended_at IS NULL
 AND reason IN ('','authorization') RETURNING id`, t.RunID, t.ID, s.writer).Scan(&id)
}

// StartTurn counts a single authorized prompt before dispatch.
func (s *Store) StartTurn(ctx context.Context, t Task) (Task, error) {
	next, _, err := s.ReserveTurn(ctx, t)
	return next, err
}

// ReserveTurn consumes queued context in the same transaction as the turn.
func (s *Store) ReserveTurn(ctx context.Context, t Task) (Task, Instruction, error) {
	return s.reserveTurn(ctx, t, nil, nil)
}

// ReserveReviewTurn records review inputs in the same reservation as private context.
func (s *Store) ReserveReviewTurn(ctx context.Context, t Task, inputs platform.ReviewInputs) (Task, Instruction, error) {
	return s.reserveTurn(ctx, t, &inputs, nil)
}

func (s *Store) reserveTurn(ctx context.Context, t Task, inputs *platform.ReviewInputs, reserve func(*sql.Tx, Task) error) (Task, Instruction, error) {
	var instruction Instruction
	next, err := s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if reserve != nil {
			if err := reserve(tx, *current); err != nil {
				return err
			}
		} else if current.Phase == "RunningReview" {
			if err := checkReviewSubmission(ctx, tx, *current, false); err != nil {
				return err
			}
		}
		if inputs != nil {
			if current.Phase != "RunningReview" {
				return ErrStale
			}
			if err := saveReviewInputs(ctx, tx, *current, *inputs); err != nil {
				return err
			}
		}
		if !s.owns(current) || current.Revoked || current.SessionID == "" {
			return ErrStale
		}
		if current.SyncTarget != "" && current.Turns != 0 {
			return ErrStale
		}
		if current.Turns > 0 {
			var err error
			instruction, err = s.takeMessage(ctx, tx, *current)
			if err != nil {
				return err
			}
		}
		if current.Turns == 0 {
			switch current.Phase {
			case "Repairing":
				var resumed bool
				if err := tx.QueryRowContext(ctx, "SELECT purpose='resume_repair' FROM runs WHERE id=?", current.RunID).Scan(&resumed); err != nil {
					return err
				}
				if resumed {
					var moved bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_owners o
 WHERE o.run_id=? AND o.target<>coalesce((SELECT tip FROM github_targets WHERE task_id=?),?))`,
						current.RunID, current.ID, current.BaselineSHA).Scan(&moved); err != nil {
						return err
					}
					if moved {
						return ErrStale
					}
				} else {
					// The verified target may advance while ACP opens. Pin it
					// when charging the round, never on a continuation.
					if _, err := tx.ExecContext(ctx, `UPDATE run_owners SET target=coalesce(
 (SELECT tip FROM github_targets WHERE task_id=?),?) WHERE run_id=? AND writer=?`,
						current.ID, current.BaselineSHA, current.RunID, s.writer); err != nil {
						return err
					}
					if current.SyncTarget == "" || current.SyncCombined {
						current.RepairRounds++
					}
				}
				if current.Grant != "" {
					var id int64
					if err := tx.QueryRowContext(ctx, `UPDATE repair_grants SET used_by=? WHERE task_id=? AND snapshot=? AND head=? AND round=?
 AND retired=0 AND used_by IS NULL RETURNING task_id`, current.RunID, current.ID, current.Grant, current.HeadSHA, current.RepairRounds).Scan(&id); err != nil {
						return err
					}
					current.Grant = ""
				}
			case "RunningReview":
				current.ReviewSHA, current.Reviewed = current.HeadSHA, true
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE run_owners SET activity=unixepoch() WHERE run_id=? AND writer=?", current.RunID, s.writer); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `UPDATE runs SET turns=turns+1 WHERE id=? RETURNING turns`, current.RunID).Scan(&current.Turns)
	})
	if err != nil {
		return Task{}, Instruction{}, err
	}
	return next, instruction, nil
}

// SetControls persists independent pause and cancellation flags and
// invalidates earlier snapshots. A cancellation cannot be undone.
func (s *Store) SetControls(ctx context.Context, t Task, paused, cancelled bool) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if current.Phase == "Done" || paused && cancelled || !cancelled && (current.Paused == paused || !paused && (current.running() || current.Reason == "termination_unconfirmed")) {
			return ErrStale
		}
		// Pause invalidates the grant now. Remember the reservation across
		// restart until the supervisor certifies that the writer exited.
		if paused && current.Phase == "Repairing" && current.Grant != "" && current.Turns == 0 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO paused_grant_runs VALUES(?)", current.RunID); err != nil {
				return err
			}
		}
		if paused && current.Phase == "Blocked" && current.Grant != "" {
			proof, err := readRecovery(ctx, tx, *current)
			if err != nil {
				return err
			}
			if proof.Exited && proof.IsRepair() && !proof.Observed && !proof.Uncertain && current.Turns == 0 {
				if err = retireReservation(ctx, tx, *current); err != nil {
					return err
				}
				current.Phase, current.Reason = "Reviewing", ""
			}
		}
		if paused || cancelled {
			if _, err := tx.ExecContext(ctx, markWithdrawal+" AND task_id=?", current.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id=? AND auto_revision IS NOT NULL", current.ID); err != nil {
				return err
			}
		}
		current.Paused, current.Cancelled = paused, cancelled
		current.FetchDue = 0
		if cancelled && current.Pending {
			return consume(ctx, tx, current)
		}
		if current.running() {
			// Keep the writer reservation until its supervisor proves exit.
			current.Reason = "termination_unconfirmed"
		}
		return nil
	})
}

// Finish records only a verified revision or a redacted blocking outcome.
// Pending work may block before there is a run or workspace.
func (s *Store) Finish(ctx context.Context, t Task, result Outcome) (Task, error) {
	if result.Branch != "" && !branchName(result.Branch) {
		return Task{}, errors.New("invalid branch name")
	}
	if result.BeforeLaunch && dependencyReason.MatchString(result.Reason) {
		return s.deferImplementation(ctx, t, result.Reason)
	}
	switch result.Reason {
	case "":
		if result.PullRequest <= 0 || result.Branch == "" || !fullSHA(result.HeadSHA) {
			return Task{}, errors.New("expected a verified pull request, branch and head SHA")
		}
	case "base_changed", "rate_limit", "retry_exhausted", StartupFetch, StartupLaunch, StartupSession, "permission", "authentication", "authorization", "workspace", "ambiguous", "agent", "turn_limit", "uncertain", "interrupted", "termination_unconfirmed", "configuration":
		if result.PullRequest != 0 || result.HeadSHA != "" && !fullSHA(result.HeadSHA) {
			return Task{}, errors.New("invalid blocked outcome")
		}
	default:
		return Task{}, errors.New("unsupported blocking reason")
	}
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if current.Paused {
			return ErrStale
		}
		pending := current.Pending
		if pending {
			if err := consume(ctx, tx, current); err != nil {
				return err
			}
		} else if current.Phase != "Coding" || !s.owns(current) {
			return ErrStale
		}
		if current.Revoked && result.Reason != "termination_unconfirmed" {
			result = Outcome{Reason: "authorization"}
		}
		if result.Reason == "" && current.Turns == 0 {
			if current.HeadSHA != result.HeadSHA || current.Branch != result.Branch || current.PullRequest != 0 {
				return ErrStale
			}
			if err := verifyLatePublication(ctx, tx, *current, "running"); err != nil {
				return err
			}
		}
		// An interrupted continuation has no final observation. Retain its
		// reservation so the next inspection cannot switch branches or discard work.
		if current.HeadSHA != "" && (result.Reason == "interrupted" || result.HeadSHA == "") {
			result.Branch, result.HeadSHA = current.Branch, current.HeadSHA
		}
		current.Phase, current.Reason = "Blocked", result.Reason
		current.PullRequest, current.Branch, current.HeadSHA = result.PullRequest, result.Branch, result.HeadSHA
		status := "blocked"
		if result.Reason == "" {
			if strings.EqualFold(current.BaselineSHA, result.HeadSHA) {
				return ErrStale
			}
			current.Phase, status = "Reviewing", "verified"
		}
		if pending {
			return nil
		}
		if result.Reason == StartupFetch {
			if result.FetchDeferred {
				if !result.BeforeLaunch {
					return ErrStale
				}
				// A dependency wait spends no retry. Carry forward the previous
				// failure, respecting any control that invalidated its deadline.
				err := tx.QueryRowContext(ctx, `SELECT category,attempt,CASE WHEN version=? THEN due ELSE 0 END,provider_until
 FROM fetch_failures WHERE run_id=(SELECT max(id) FROM runs WHERE task_id=? AND id<?)`,
					current.Version-1, current.ID, current.RunID).Scan(&result.FetchCategory, &current.FetchAttempt, &result.FetchDue, &result.FetchProviderUntil)
				if err != nil {
					return err
				}
			}
			if current.Turns != 0 || current.SessionID != "" || result.FetchCategory == "" {
				return ErrStale
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_recovery(run_id,writer,exited) VALUES(?,?,1)`, current.RunID, s.writer); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO fetch_failures(run_id,version,category,attempt,due,provider_until) VALUES(?,?,?,?,?,?)`, current.RunID, current.Version+1, result.FetchCategory, current.FetchAttempt, result.FetchDue, result.FetchProviderUntil); err != nil {
				return err
			}
			current.FetchCategory, current.FetchDue, current.FetchProviderUntil = result.FetchCategory, result.FetchDue, result.FetchProviderUntil
		}
		if current.Turns > 0 && (result.Reason == "agent" || result.Reason == "ambiguous" || result.Reason == "retry_exhausted" || result.Reason == "rate_limit") {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO publication_effects VALUES(?)`, current.RunID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE runs SET status=?,reason=?,head_sha=?,pull_request=?,ended_at=unixepoch() WHERE id=?`, status, result.Reason, result.HeadSHA, result.PullRequest, current.RunID)
		return err
	})
}

// A zero-turn continuation can only confirm its immediately preceding
// prompted run. Both supervisors must have certified process-tree exit.
func verifyLatePublication(ctx context.Context, tx *sql.Tx, t Task, status string) error {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM runs r JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer AND x.exited
 JOIN runs p ON p.id=(SELECT max(id) FROM runs WHERE task_id=r.task_id AND id<r.id)
 JOIN run_recovery y ON y.run_id=p.id AND y.writer=p.writer AND y.exited
 WHERE r.id=? AND r.task_id=? AND r.role='Coder' AND r.purpose='resume_coding' AND r.status=? AND r.pull_request=0
 AND (r.status='running' OR (r.ended_at IS NOT NULL AND r.head_sha=? AND r.reason=?))
 AND r.turns=0 AND r.session_id!='' AND r.workspace=? AND r.baseline_sha=?
 AND p.role='Coder' AND p.status='blocked' AND p.ended_at IS NOT NULL AND p.turns>0 AND p.pull_request=0
 AND p.purpose IN ('implementation','retry_coding','resume_coding')
 AND p.agent=r.agent AND p.workspace=r.workspace AND p.baseline_sha=r.baseline_sha
 AND p.session_id=r.session_id AND p.options=r.options AND (p.head_sha='' OR p.head_sha=?))`,
		t.RunID, t.ID, status, t.HeadSHA, t.Reason, t.Workspace, t.BaselineSHA, t.HeadSHA).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrStale
	}
	return nil
}

// CanConfirmPublication identifies blocks eligible for observation without a new prompt.
func (t Task) CanConfirmPublication() bool {
	// A claim blocked during dependency or baseline reads has no run
	// whose remote effects could be confirmed.
	if t.RunID == 0 {
		return false
	}
	switch t.Reason {
	case "ambiguous", "uncertain":
		return true
	case "rate_limit", "retry_exhausted":
		return t.Turns == 0
	}
	return false
}

// Confirm records fresh platform evidence for a stopped run without reopening
// the writer or reserving another turn. The original end time is preserved.
func (s *Store) Confirm(ctx context.Context, t Task, pr int64, branch, sha string) (Task, error) {
	if pr <= 0 || !branchName(branch) || !fullSHA(sha) {
		return Task{}, ErrStale
	}
	return s.change(ctx, t, func(tx *sql.Tx, current *Task) error {
		if current.Phase != "Blocked" || current.PullRequest != 0 || current.Paused || current.Pending || current.SessionID == "" ||
			!current.CanConfirmPublication() || current.Target == branch || current.BaselineSHA == sha ||
			current.Branch != branch || current.HeadSHA != sha {
			return ErrStale
		}
		if current.Turns == 0 {
			if err := verifyLatePublication(ctx, tx, *current, "blocked"); err != nil {
				return err
			}
		}
		current.PullRequest, current.Branch, current.HeadSHA = pr, branch, sha
		current.Phase, current.Reason = "Reviewing", ""
		var id int64
		return tx.QueryRowContext(ctx, `UPDATE runs SET status='verified',reason='',head_sha=?,pull_request=? WHERE id=? AND status='blocked' RETURNING id`, sha, pr, current.RunID).Scan(&id)
	})
}

// ResumeCoding reserves one continuation of an interrupted implementation.
// Copy the exact session binding and retain the prior run as immutable history.
func (s *Store) ResumeCoding(ctx context.Context, t Task) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "interrupted" || c.Paused || c.Pending || c.PullRequest != 0 || c.HeadSHA != "" || c.Branch != "" || c.SessionID == "" || c.SessionID != t.SessionID || c.Workspace != c.RunWorkspace || !fullSHA(c.BaselineSHA) {
			return ErrStale
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace,session_id,options)
 SELECT task_id,?,role,'resume_coding',agent,baseline_sha,workspace,session_id,options FROM runs
 WHERE id=? AND task_id=? AND role='Coder' AND purpose IN ('implementation','retry_coding','resume_coding')
 AND status='blocked' AND reason='interrupted' AND ended_at IS NOT NULL AND turns>0
 AND EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=runs.id AND x.writer=runs.writer AND x.exited)
 AND NOT EXISTS(SELECT 1 FROM run_owners o WHERE o.run_id=runs.id AND o.orphan AND o.write_access)
 AND baseline_sha=? AND pull_request=0 ON CONFLICT DO NOTHING RETURNING id`, s.writer, c.RunID, c.ID, c.BaselineSHA).Scan(&c.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		if err := bindCodingIssue(ctx, tx, c, t.IssueDigest); err != nil {
			return err
		}
		c.Phase, c.Reason, c.Turns, c.writer = "Coding", "", 0, s.writer
		return nil
	})
}

// FinishStopped seals only a controlled run owned by this process. A stale
// worker may record its exit, never apply its superseded workflow decision.
func (s *Store) FinishStopped(ctx context.Context, t Task, reason string, beforeLaunch bool) (Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := readTask(ctx, tx, t.ProjectID, t.Issue)
	if err != nil {
		return Task{}, err
	}
	if c.ID != t.ID || c.RunID != t.RunID || c.writer != s.writer || !c.running() || !c.Paused && !c.Cancelled || c.Reason != "termination_unconfirmed" {
		return Task{}, ErrStale
	}
	proof, err := readRecovery(ctx, tx, c)
	if err != nil {
		return Task{}, err
	}
	// Only the reserving dispatcher can attest that it never started an
	// ACP process or remote mutation. Zero turns alone cannot prove exit.
	if beforeLaunch {
		if t.writer != s.writer || c.Turns != 0 || c.SessionID != t.SessionID || proof.Exited || proof.Observed {
			return Task{}, ErrStale
		}
		if c.Paused && c.Phase == "Coding" && c.SessionID == "" && reason == "interrupted" {
			// Explicit retry will recheck the baseline, issue and absence of a PR.
			reason = StartupLaunch
		}
	}
	if !beforeLaunch && !proof.Exited || reason == "termination_unconfirmed" {
		return c, nil
	}
	final, err := sealControlled(ctx, tx, c, proof, reason, beforeLaunch)
	if err != nil {
		return Task{}, err
	}
	return final, tx.Commit()
}

func sealControlled(ctx context.Context, tx *sql.Tx, c Task, proof Recovery, reason string, beforeLaunch bool) (Task, error) {
	var err error
	status := "blocked"
	if c.Cancelled {
		status = "cancelled"
	}
	if c.Revoked {
		reason = "authorization"
	}
	if reason == "" || !safeReason(reason) {
		reason = "interrupted"
	}
	purpose := proof.Purpose
	c.Phase, c.Reason = "Blocked", reason
	// Retire only unused ordinary reservations from the revision_run index.
	// Explicit retries and continuations must never become automatic work.
	if beforeLaunch && c.Paused && reason == "interrupted" && c.SessionID == "" && (purpose == "review" || purpose == "repair") {
		purpose = "unstarted_" + purpose
		reason = "not_launched"
		c.Phase, c.Reason = "Reviewing", ""
		if err := track(ctx, tx, c); err != nil {
			return Task{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE runs SET purpose=?,status=?,reason=?,ended_at=unixepoch(),head_sha=? WHERE id=? AND status='running'`, purpose, status, reason, c.HeadSHA, c.RunID); err != nil {
		return Task{}, err
	}
	if c.Paused && !c.Revoked && c.Turns == 0 && proof.IsRepair() && proof.Exited && !proof.Observed && proof.Baseline == c.HeadSHA && (StartupFailure(reason) || reason == "interrupted") {
		var granted bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM paused_grant_runs WHERE run_id=?)", c.RunID).Scan(&granted); err != nil {
			return Task{}, err
		}
		if granted {
			if err = retireReservation(ctx, tx, c); err != nil {
				return Task{}, err
			}
			c.Phase, c.Reason = "Reviewing", ""
			if err = track(ctx, tx, c); err != nil {
				return Task{}, err
			}
		}
	}
	if err = tx.QueryRowContext(ctx, `UPDATE tasks SET phase=?,reason=?,version=version+1 WHERE id=? RETURNING version`, c.Phase, c.Reason, c.ID).Scan(&c.Version); err != nil {
		return Task{}, err
	}
	return c, nil
}

// RecordPublicationEffect prevents a later branch deletion or a changed
// diagnostic from turning a possible write into permission to repeat it.
func (s *Store) RecordPublicationEffect(ctx context.Context, t Task) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO publication_effects
 SELECT id FROM runs WHERE id=? AND task_id=? AND writer=? AND role='Coder' AND turns>0`, t.RunID, t.ID, t.writer)
	return err
}

// RecoverPublication adopts a late change or reserves one continuation on
// the original Coder session. Never infer writer exit from a blocked status.
func (s *Store) RecoverPublication(ctx context.Context, t Task, branch, head, digest, tip string, pr int64) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Paused || c.Pending || c.PullRequest != 0 || c.Turns == 0 || c.SessionID == "" || c.SessionID != t.SessionID || c.Agent != t.Agent || c.Workspace != c.RunWorkspace || c.Workspace != t.Workspace ||
			!branchName(branch) || branch == c.Target || !fullSHA(head) || head == c.BaselineSHA || c.Branch != "" && c.Branch != branch || pr < 0 {
			return ErrStale
		}
		switch c.Reason {
		case "interrupted", "uncertain":
		case "agent", "ambiguous", "retry_exhausted", "rate_limit":
			if pr == 0 {
				return ErrStale
			}
		default:
			return ErrStale
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil || !proof.Exited || proof.Role != "Coder" || proof.Baseline != c.BaselineSHA || proof.PullRequest != 0 {
			return ErrStale
		}
		// The dispatcher has verified ancestry on both workspace inspections.
		// Bind the previous run to that observed head before copying its session.
		if c.HeadSHA != "" && c.HeadSHA != head {
			if proof.Purpose != "resume_coding" || c.Reason != "interrupted" || c.Branch != branch {
				return ErrStale
			}
			var id int64
			err := tx.QueryRowContext(ctx, `UPDATE runs SET head_sha=? WHERE id=? AND head_sha=? RETURNING id`, head, c.RunID, c.HeadSHA).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrStale
			}
			if err != nil {
				return err
			}
		}
		var ok bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id=? AND task_id=? AND status='blocked' AND ended_at IS NOT NULL
 AND purpose IN ('implementation','retry_coding','resume_coding') AND reason=? AND (head_sha='' OR head_sha=?)
 AND coalesce((SELECT tip FROM github_targets WHERE task_id=?),?)=?
 AND (? > 0 OR (NOT EXISTS(SELECT 1 FROM publication_effects WHERE run_id=?)
 AND NOT EXISTS(SELECT 1 FROM run_owners o WHERE o.run_id=runs.id AND o.orphan AND o.write_access)))
 AND NOT EXISTS(SELECT 1 FROM runs WHERE task_id=? AND ended_at IS NULL))`, c.RunID, c.ID, c.Reason, head, c.ID, c.BaselineSHA, tip, pr, c.RunID, c.ID).Scan(&ok)
		if err != nil || !ok {
			return ErrStale
		}
		if c.IssueDigest != t.IssueDigest {
			return ErrStale
		}
		if err := bindCodingIssue(ctx, tx, c, digest); err != nil {
			return err
		}
		c.Branch, c.HeadSHA, c.Reason = branch, head, ""
		if pr > 0 {
			c.PullRequest, c.Phase = pr, "Reviewing"
			_, err = tx.ExecContext(ctx, `UPDATE runs SET status='verified',reason='',head_sha=?,pull_request=? WHERE id=?`, head, pr, c.RunID)
			return err
		}
		c.Phase, c.Turns, c.writer = "Coding", 0, s.writer
		return tx.QueryRowContext(ctx, `INSERT INTO runs(task_id,writer,role,purpose,agent,baseline_sha,workspace,session_id,options)
 SELECT task_id,?,role,'resume_coding',agent,baseline_sha,workspace,session_id,options FROM runs WHERE id=? RETURNING id`, s.writer, c.RunID).Scan(&c.RunID)
	})
}

// ReauthorizeChange binds an already published change without rewriting the
// original authorization block. change queues observation in this transaction.
func (s *Store) ReauthorizeChange(ctx context.Context, t Task, pr platform.PullRequest, previous, tip, identity string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "authorization" || c.Pending || c.Paused || c.PullRequest != 0 || c.ReviewSHA != "" ||
			c.Turns <= 0 || c.SessionID == "" || c.Workspace == "" || c.RunWorkspace != c.Workspace || c.SessionID != t.SessionID ||
			c.Agent != t.Agent || !maps.Equal(c.Options, t.Options) || c.Workspace != t.Workspace || c.CoderID != t.CoderID ||
			c.IssueDigest != t.IssueDigest || strings.HasPrefix(c.IssueDigest, "id:") || !strings.HasPrefix(identity, "id:") ||
			pr.Number <= 0 || !branchName(pr.Branch) || pr.Target != c.Target || pr.Branch == c.Target || c.Branch != "" && c.Branch != pr.Branch ||
			!fullSHA(pr.HeadSHA) || pr.HeadSHA == c.BaselineSHA || c.HeadSHA != "" && c.HeadSHA != pr.HeadSHA || !fullSHA(previous) || !fullSHA(tip) {
			return ErrStale
		}
		var ok bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r
 JOIN run_recovery x ON x.run_id=r.id AND x.writer=r.writer AND x.exited
 WHERE r.id=? AND r.task_id=? AND r.role='Coder' AND r.status='blocked' AND r.reason='authorization'
 AND r.purpose IN ('implementation','retry_coding','resume_coding') AND r.ended_at IS NOT NULL
 AND r.pull_request=0 AND r.head_sha=? AND r.baseline_sha=?
 AND coalesce((SELECT tip FROM github_targets WHERE task_id=r.task_id),?)=?
 AND NOT EXISTS(SELECT 1 FROM runs WHERE task_id=r.task_id AND (role='Reviewer' OR ended_at IS NULL)))`, c.RunID, c.ID, c.HeadSHA, c.BaselineSHA, c.BaselineSHA, previous).Scan(&ok)
		if err != nil || !ok {
			return ErrStale
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO github_targets(task_id,tip) VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET tip=excluded.tip`, c.ID, tip); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO coding_issues(task_id,digest) VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET digest=excluded.digest`, c.ID, identity); err != nil {
			return err
		}
		c.IssueDigest, c.Branch, c.HeadSHA, c.PullRequest = identity, pr.Branch, pr.HeadSHA, pr.Number
		c.Phase, c.Reason = "Reviewing", ""
		return nil
	})
}
