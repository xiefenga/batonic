package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const messageSchema = `
CREATE TABLE IF NOT EXISTS task_messages (
 id TEXT PRIMARY KEY,
 run_id INTEGER NOT NULL REFERENCES runs(id),
 version INTEGER NOT NULL,
 binding TEXT NOT NULL,
 body BLOB,
 state TEXT NOT NULL CHECK(state IN ('queued','uncertain','delivered','expired')),
 UNIQUE(run_id,version)
) STRICT;
CREATE TRIGGER IF NOT EXISTS expire_run_messages AFTER UPDATE ON runs
WHEN NEW.ended_at IS NOT NULL OR NEW.reason='authorization' OR NEW.session_id<>OLD.session_id OR NEW.role<>OLD.role
BEGIN
 UPDATE task_messages SET body=NULL,state='expired' WHERE run_id=NEW.id AND state='queued';
END;
CREATE TRIGGER IF NOT EXISTS expire_task_messages AFTER UPDATE ON tasks
WHEN NEW.cancelled OR NEW.head_sha<>OLD.head_sha OR NEW.phase<>OLD.phase OR (NEW.version<>OLD.version AND NOT NEW.paused)
BEGIN
 UPDATE task_messages SET body=NULL,state='expired' WHERE run_id IN (SELECT id FROM runs WHERE task_id=NEW.id) AND state='queued';
END;
PRAGMA user_version=18;`

// MessageLimit bounds one UTF-8 instruction in bytes.
const MessageLimit = 4096

// Recipient identifies a single opportunity to continue an existing session.
type Recipient struct {
	Project, Issue, Task, Run, Version int64
	Role, Revision, Binding            string
}

// Recipient binds even opaque session and writer identifiers without exposing them.
func (t Task) Recipient() Recipient {
	role, revision := "Coder", t.BaselineSHA
	if t.Phase == "RunningReview" {
		role, revision = "Reviewer", t.HeadSHA
	}
	data, _ := json.Marshal([]any{t.ProjectID, t.Issue, t.ID, t.RunID, t.Version, t.Phase, t.SessionID, t.writer, t.Agent, t.RunWorkspace, t.Target, t.BaselineSHA, t.HeadSHA, t.Turns, t.SettingsDigest, t.Options})
	return Recipient{t.ProjectID, t.Issue, t.ID, t.RunID, t.Version, role, revision, fmt.Sprintf("%x", sha256.Sum256(data))}
}

// MessageRecipient resolves only an exact enabled checkout in this home.
func MessageRecipient(ctx context.Context, home, path string, issue int64) (Recipient, error) {
	var target Recipient
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		var project int64
		if version != currentSchemaVersion || tx.QueryRowContext(ctx, "SELECT id FROM projects JOIN enabled_projects ON id=project_id WHERE path=?", path).Scan(&project) != nil {
			return ErrStale
		}
		t, err := readTask(ctx, tx, project, issue)
		if err != nil || !t.canMessage() {
			return ErrStale
		}
		target = t.Recipient()
		return nil
	})
	if err == nil && target.Run == 0 {
		return Recipient{}, ErrStale
	}
	return target, err
}

func (t Task) canMessage() bool {
	return !t.Paused && !t.Cancelled && !t.Revoked && t.SessionID != "" && t.Turns > 0 &&
		((t.Phase == "Coding" && t.HeadSHA == "" && fullSHA(t.BaselineSHA)) || (t.Phase == "RunningReview" && t.Reviewed && fullSHA(t.HeadSHA)))
}

// Instruction is private to the local transport and the reserved prompt.
type Instruction struct{ ID, Text string }

// Valid checks both client and daemon input.
func (m Instruction) Valid() bool {
	return len(m.ID) == 32 && strings.Trim(m.ID, "0123456789abcdef") == "" && len(m.Text) <= MessageLimit && utf8.ValidString(m.Text) && strings.TrimSpace(m.Text) != "" && !strings.ContainsRune(m.Text, 0)
}

func privateStorage(home string) bool {
	for _, name := range []string{"", "batonic.db", "batonic.db-journal", "batonic.db-wal", "batonic.db-shm"} {
		path := filepath.Join(home, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && name != "" && name != "batonic.db" {
			continue
		}
		if err != nil || (name == "" && !info.IsDir()) || (name != "" && !info.Mode().IsRegular()) || !privateObject(path, info) {
			return false
		}
	}
	return true
}

// The key lives only as long as this writer. No restart can authorize
// delivery to its old process, even from a surviving journal or backup.
func (s *Store) messageCipher() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.messageKey[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

const messageRun = `FROM runs WHERE id=? AND role=? AND status='running' AND ended_at IS NULL
 AND purpose IN ('implementation','retry_coding','review','retry_review','retry_fresh_review')
 AND EXISTS(SELECT 1 FROM enabled_projects WHERE project_id=?)`

// MessageAvailable checks the selected continuation without reserving its slot.
// A message consumes the slot even though queuing it leaves the version unchanged.
func MessageAvailable(ctx context.Context, home string, selected TaskStatus, maxTurns int) bool {
	var available bool
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		if version != currentSchemaVersion {
			return ErrStale
		}
		t, err := readTask(ctx, tx, selected.ProjectID, selected.Issue)
		if err != nil || t.ID != selected.ID || t.RunID != selected.RunID || t.Version != selected.Version || !t.canMessage() || t.Turns >= maxTurns {
			return ErrStale
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+messageRun+`
            AND NOT EXISTS(SELECT 1 FROM task_messages WHERE run_id=runs.id AND version=?))`,
			t.RunID, t.Recipient().Role, t.ProjectID, t.Version).Scan(&available)
	})
	return err == nil && available
}

// QueueMessage permits one instruction per continuation, without changing the writer's version.
func (s *Store) QueueMessage(ctx context.Context, r Recipient, m Instruction) error {
	if !m.Valid() || !privateStorage(s.home) {
		return ErrStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	t, err := readTask(ctx, tx, r.Project, r.Issue)
	if err != nil || !s.owns(&t) || !t.canMessage() || t.Recipient() != r {
		return ErrStale
	}
	a, err := s.messageCipher()
	if err != nil {
		return err
	}
	body := a.Seal(nil, nil, []byte(m.Text), []byte(m.ID+r.Binding))
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO task_messages(id,run_id,version,binding,body,state)
 SELECT ?,id,?,?,?,'queued' `+messageRun+` RETURNING id`, m.ID, r.Version, r.Binding, body, r.Run, r.Role, r.Project).Scan(&id)
	if err != nil {
		return ErrStale
	}
	return tx.Commit()
}

func (s *Store) takeMessage(ctx context.Context, tx *sql.Tx, t Task) (Instruction, error) {
	var id, binding string
	var body []byte
	err := tx.QueryRowContext(ctx, "SELECT id,binding,body FROM task_messages WHERE run_id=? AND version=? AND state='queued'", t.RunID, t.Version).Scan(&id, &binding, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return Instruction{}, nil
	}
	if err != nil || binding != t.Recipient().Binding || !privateStorage(s.home) {
		return Instruction{}, ErrStale
	}
	a, err := s.messageCipher()
	if err != nil {
		return Instruction{}, err
	}
	plain, err := a.Open(nil, nil, body, []byte(id+binding))
	if err != nil {
		return Instruction{}, ErrStale
	}
	// A crash after commit is indistinguishable from a lost ACP response.
	_, err = tx.ExecContext(ctx, "UPDATE task_messages SET state='uncertain',body=NULL WHERE id=?", id)
	return Instruction{id, string(plain)}, err
}

// Delivered records a confirmed ACP response, independent of the native outcome.
func (s *Store) Delivered(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE task_messages SET state='delivered' WHERE id=? AND state='uncertain'", id)
	return err
}

// ExpireMessages retires orphaned queues under the exclusive daemon lock.
func (s *Store) ExpireMessages(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE task_messages SET state='expired',body=NULL WHERE state='queued'")
	return err
}

// MessageState reads only a receipt, never the instruction.
func MessageState(ctx context.Context, home, id string) (string, error) {
	var state string
	err := readSnapshot(ctx, home, func(tx *sql.Tx, _ int) error {
		return tx.QueryRowContext(ctx, "SELECT state FROM task_messages WHERE id=?", id).Scan(&state)
	})
	if state == "" {
		return "", ErrStale
	}
	return state, err
}
