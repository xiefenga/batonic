package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"runtime"
	"strings"
	"unicode/utf8"
)

const messageSchema = `
CREATE TABLE IF NOT EXISTS instructions (
 id TEXT PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES runs(id), version INTEGER NOT NULL,
 role TEXT NOT NULL, session TEXT NOT NULL, revision TEXT NOT NULL,
 body TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','expired','uncertain','delivered')),
 UNIQUE(run_id,version)
) STRICT;
CREATE TRIGGER IF NOT EXISTS expire_instruction AFTER UPDATE OF ended_at,reason ON runs
 WHEN new.ended_at IS NOT NULL OR new.reason='authorization' BEGIN
 UPDATE instructions SET body='',state='expired' WHERE run_id=new.id AND state='queued';
END;
CREATE TRIGGER IF NOT EXISTS cancel_instruction AFTER UPDATE ON tasks
 WHEN new.cancelled OR new.head_sha<>old.head_sha OR new.phase<>old.phase BEGIN
 UPDATE instructions SET body='',state='expired' WHERE run_id IN
 (SELECT id FROM runs WHERE task_id=new.id) AND state='queued';
END;
PRAGMA user_version=16;`

// MessageTarget identifies a single live prompt without disclosing the session ID.
type MessageTarget struct {
	Project, Issue, Task, Run, Version int64
	Activity, Role, Revision           string
}

// Recipient binds a task to its current continuation context.
func (t Task) Recipient() MessageTarget {
	role, rev := "", t.HeadSHA
	switch t.Phase {
	case "Coding":
		if t.HeadSHA == "" {
			role, rev = "Coder", t.BaselineSHA
		}
	case "RunningReview":
		role = "Reviewer"
	}
	return MessageTarget{t.ProjectID, t.Issue, t.ID, t.RunID, t.Version, t.ActivityID(), role, rev}
}

// ReadRecipient resolves only an exact registered checkout in this home.
func ReadRecipient(ctx context.Context, home, path string, issue int64) (MessageTarget, error) {
	var target MessageTarget
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		if version != currentSchemaVersion {
			return ErrStale
		}
		var project int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM projects JOIN enabled_projects ON project_id=id WHERE path=?", path).Scan(&project); err != nil {
			return err
		}
		t, err := readTask(ctx, tx, project, issue)
		if err != nil {
			return err
		}
		if t.Cancelled || t.Paused || t.Revoked || t.SessionID == "" || t.Turns == 0 {
			return ErrStale
		}
		target = t.Recipient()
		return nil
	})
	if err == nil && target.Role == "" {
		err = ErrStale
	}
	return target, err
}

// MessageLimit bounds the UTF-8 payload before IPC and at admission.
const MessageLimit = 4096

// ValidMessage rejects invalid or empty text without including it in errors.
func ValidMessage(body string) bool {
	return len(body) <= MessageLimit && utf8.ValidString(body) && !strings.ContainsRune(body, 0) && strings.TrimSpace(body) != ""
}

// QueueMessage records at most one instruction per prompt. Never advance
// the task version behind the supervisor's back.
func (s *Store) QueueMessage(ctx context.Context, target MessageTarget, id, body string) error {
	if !ValidMessage(body) || len(id) != 26 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" || target.Role == "" {
		return ErrStale
	}
	// Existing homes may predate the private database creation mode.
	info, err := os.Lstat(s.path)
	if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return ErrStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	t, err := readTask(ctx, tx, target.Project, target.Issue)
	if err != nil || t.Recipient() != target || !s.owns(&t) || t.Cancelled || t.Revoked || t.SessionID == "" || t.Turns == 0 {
		return ErrStale
	}
	var saved string
	err = tx.QueryRowContext(ctx, `INSERT INTO instructions(id,run_id,version,role,session,revision,body,state)
 SELECT ?,id,?,role,session_id,?,?,'queued' FROM runs WHERE id=? AND role=? AND ended_at IS NULL AND status='running'
 RETURNING id`, id, t.Version, target.Revision, body, t.RunID, target.Role).Scan(&saved)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// TakeMessage consumes only the immediately preceding prompt's instruction.
// Commit uncertainty and erase the payload before crossing the ACP boundary.
func (s *Store) TakeMessage(ctx context.Context, t Task) (id, body string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readTask(ctx, tx, t.ProjectID, t.Issue)
	if err != nil || current.Recipient() != t.Recipient() || !s.owns(&current) || current.Cancelled || current.Revoked || current.SessionID != t.SessionID {
		return "", "", ErrStale
	}
	target := current.Recipient()
	err = tx.QueryRowContext(ctx, `SELECT id,body FROM instructions WHERE run_id=? AND version=? AND role=? AND session=? AND revision=? AND state='queued'`, t.RunID, t.Version-1, target.Role, t.SessionID, target.Revision).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if !ValidMessage(body) {
		return "", "", ErrStale
	}
	if _, err = tx.ExecContext(ctx, "UPDATE instructions SET body='',state='uncertain' WHERE id=?", id); err != nil {
		return "", "", err
	}
	return id, body, tx.Commit()
}

// ConfirmMessage records a successful ACP response, never a workflow outcome.
func (s *Store) ConfirmMessage(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE instructions SET state='delivered' WHERE id=? AND state='uncertain'", id)
	return err
}

// MessageStatus looks up a receipt even after the run has ended.
func MessageStatus(ctx context.Context, home, path string, issue int64, id string) (string, error) {
	var state string
	err := readSnapshot(ctx, home, func(tx *sql.Tx, _ int) error {
		return tx.QueryRowContext(ctx, `SELECT i.state FROM instructions i JOIN runs r ON r.id=i.run_id
 JOIN tasks t ON t.id=r.task_id JOIN projects p ON p.id=t.project_id WHERE p.path=? AND t.issue=? AND i.id=?`, path, issue, id).Scan(&state)
	})
	if err == nil && state == "" {
		err = ErrStale
	}
	return state, err
}

// ExpireMessages retires orphaned queues under the exclusive polling lock.
// A new daemon cannot own any previous live ACP prompt.
func (s *Store) ExpireMessages(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE instructions SET body='',state='expired' WHERE state='queued'")
	return err
}
