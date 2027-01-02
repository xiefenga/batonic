package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"

	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform/gitlab"
)

const gitLabSchema = `
CREATE TABLE IF NOT EXISTS gitlab_bots (
 project_id INTEGER PRIMARY KEY REFERENCES projects(id),
 coder_id INTEGER NOT NULL CHECK(coder_id>0),
 coder_login TEXT NOT NULL,
 coder_email TEXT NOT NULL,
 reviewer_id INTEGER NOT NULL CHECK(reviewer_id>0 AND reviewer_id<>coder_id),
 reviewer_login TEXT NOT NULL,
 reviewer_email TEXT NOT NULL,
 credential_version TEXT NOT NULL
) STRICT;
PRAGMA user_version=4;`

// GitLabProject stores both roles and a shared credential generation, never tokens.
type GitLabProject struct {
	Identity                               Identity `json:",omitempty"`
	ID                                     int64
	Path, AuthorName, AuthorEmail, Version string
	gitlab.Project
	ProjectID, OwnerID int64
	Coder, Reviewer    gitlab.Bot
}

// Binding restores the registered origin policy and identities for role startup.
func (p GitLabProject) Binding(role string) gitlab.Binding {
	bot := p.Coder
	if role == "Reviewer" {
		bot = p.Reviewer
	}
	return gitlab.Binding{Project: p.Project, ProjectID: p.ProjectID, OwnerID: p.OwnerID, Role: role, Bot: bot}
}

// Token identifies the system credential for a registered role.
func (p GitLabProject) Token(role string) credential.GitLabToken {
	b := p.Binding(role)
	return credential.GitLabToken{Host: b.Host, AllowHTTP: b.AllowHTTP, ProjectID: b.ProjectID, OwnerID: b.OwnerID, BotID: b.Bot.ID, Role: role, Version: p.Version}
}

// FindGitLab loads the current identities and credential generation.
func (s *Store) FindGitLab(ctx context.Context, path string) (GitLabProject, error) {
	return findGitLab(ctx, s.db, path)
}

func findGitLab(ctx context.Context, r reader, path string) (GitLabProject, error) {
	var p GitLabProject
	err := r.QueryRowContext(ctx, `SELECT p.id,p.path,p.host,p.repository,p.repository_id,p.owner_id,p.owner_login,p.author_name,p.author_email,
 b.coder_id,b.coder_login,b.coder_email,b.reviewer_id,b.reviewer_login,b.reviewer_email,b.credential_version,b.allow_advertised_origin_mismatch,b.allow_http,b.ca_pem,i.mode
 FROM projects p JOIN project_identity i ON i.project_id=p.id JOIN gitlab_bots b ON p.id=b.project_id WHERE p.path=?`, path).Scan(&p.ID, &p.Path, &p.Host, &p.Repository, &p.ProjectID, &p.OwnerID, &p.Owner, &p.AuthorName, &p.AuthorEmail,
		&p.Coder.ID, &p.Coder.Username, &p.Coder.Email, &p.Reviewer.ID, &p.Reviewer.Username, &p.Reviewer.Email, &p.Version, &p.AllowAdvertisedOriginMismatch, &p.AllowHTTP, &p.CAPEM, &p.Identity)
	if p.Identity == DualBot {
		p.Identity = ""
	}
	if errors.Is(err, sql.ErrNoRows) {
		return GitLabProject{}, ErrNotFound
	}
	p.Coder.Name = p.Owner + " Batonic Coder"
	if !p.Identity.Local() {
		p.Reviewer.Name = p.Owner + " Batonic Reviewer"
	}
	if p.Identity == Personal {
		p.Personal = true
		p.Coder.Name = p.Owner
	}
	if err != nil || !p.valid() {
		return GitLabProject{}, errors.New("invalid GitLab registration")
	}
	return p, nil
}

func (p GitLabProject) valid() bool {
	return filepath.IsAbs(p.Path) && filepath.Clean(p.Path) == p.Path && p.AuthorName != "" && p.AuthorEmail != "" && p.Owner != "" && p.ValidRepository() && p.ProjectID > 0 && p.OwnerID > 0 && p.Version != "" && p.validActors()
}
func (p GitLabProject) validActors() bool {
	if p.Personal != (p.Identity == Personal) {
		return false
	}
	if p.Identity.Local() {
		if p.Reviewer != (gitlab.Bot{}) || p.Coder.Email == "" || p.Coder.Username == "" {
			return false
		}
		if p.Personal {
			return p.Coder.ID == p.OwnerID && p.Owner == p.Coder.Username && p.Coder.Name == p.Owner
		}
		return p.Token("Coder").Reference() != "" && p.Coder.ID != p.OwnerID && p.Coder.Name == p.Owner+" Batonic Coder"
	}
	return p.Identity.Mode() == DualBot && p.Token("Coder").Reference() != "" && p.Token("Reviewer").Reference() != "" &&
		p.Coder.ID != p.Reviewer.ID && p.OwnerID != p.Coder.ID && p.OwnerID != p.Reviewer.ID && p.Coder.Username != "" && p.Reviewer.Username != "" && p.Coder.Username != p.Reviewer.Username && p.Coder.Email != "" && p.Reviewer.Email != "" &&
		p.Coder.Name == p.Owner+" Batonic Coder" && p.Reviewer.Name == p.Owner+" Batonic Reviewer"
}

// RegisterGitLab atomically selects both staged credentials if the previous
// generation and every identity still match.
func (s *Store) RegisterGitLab(ctx context.Context, p GitLabProject, previous string) (int64, error) {
	if p.Identity == DualBot {
		p.Identity = ""
	}
	if !p.valid() || p.Version == previous {
		return 0, errors.New("invalid GitLab binding")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if previous == "" && p.ID == 0 {
		err = tx.QueryRowContext(ctx, `INSERT INTO projects(path,host,repository,repository_id,owner_id,owner_login,author_name,author_email)
 VALUES(?,?,?,?,?,?,?,?) RETURNING id`, p.Path, p.Host, p.Repository, p.ProjectID, p.OwnerID, p.Owner, p.AuthorName, p.AuthorEmail).Scan(&p.ID)
		if err == nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO project_identity VALUES(?,?)", p.ID, p.Identity.Mode())
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO gitlab_bots(project_id,coder_id,coder_login,coder_email,reviewer_id,reviewer_login,reviewer_email,credential_version,allow_advertised_origin_mismatch,allow_http,ca_pem)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, p.ID, p.Coder.ID, p.Coder.Username, p.Coder.Email, p.Reviewer.ID, p.Reviewer.Username, p.Reviewer.Email, p.Version, p.AllowAdvertisedOriginMismatch, p.AllowHTTP, p.CAPEM)
		}
	} else {
		current, e := findGitLab(ctx, tx, p.Path)
		if e != nil || current.Version != previous {
			return 0, errors.New("GitLab registration changed")
		}
		current.Version = p.Version
		if current != p {
			return 0, errors.New("GitLab identity changed")
		}
		_, err = tx.ExecContext(ctx, "UPDATE gitlab_bots SET credential_version=? WHERE project_id=?", p.Version, p.ID)
	}
	if err != nil {
		return 0, err
	}
	return p.ID, tx.Commit()
}

// Rebuild the parent with provider-specific foreign keys. Save both child
// tables inside the transaction so foreign key enforcement stays enabled.
const foregroundSchema = `
CREATE UNIQUE INDEX IF NOT EXISTS gitlab_coder ON gitlab_bots(project_id,coder_id);
CREATE TABLE foreground_tasks (
 id INTEGER PRIMARY KEY,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 issue INTEGER NOT NULL CHECK(issue>0),
 coder_id INTEGER NOT NULL,
 version INTEGER NOT NULL DEFAULT 1,
 paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),
 cancelled INTEGER NOT NULL DEFAULT 0 CHECK(cancelled IN (0,1)),
 workspace TEXT NOT NULL DEFAULT '',
 target TEXT NOT NULL DEFAULT '',
 branch TEXT NOT NULL DEFAULT '',
 head_sha TEXT NOT NULL DEFAULT '',
 pull_request INTEGER NOT NULL DEFAULT 0 CHECK(pull_request>=0),
 reason TEXT NOT NULL DEFAULT '',
 phase TEXT NOT NULL DEFAULT 'Pending' CHECK(phase IN ('Pending','Coding','Reviewing','Blocked','RunningReview','Repairing','AwaitingMerge','Done')),
 repair_rounds INTEGER NOT NULL DEFAULT 0,
 ci_started INTEGER NOT NULL DEFAULT 0,
 ci_state TEXT NOT NULL DEFAULT '',
 review_sha TEXT NOT NULL DEFAULT '',
 issue_state TEXT NOT NULL DEFAULT '',
 gitlab INTEGER NOT NULL DEFAULT 0 CHECK(gitlab IN (0,1)),
 github_actor INTEGER GENERATED ALWAYS AS (CASE WHEN NOT gitlab THEN coder_id END),
 gitlab_actor INTEGER GENERATED ALWAYS AS (CASE WHEN gitlab THEN coder_id END),
 UNIQUE(project_id,issue),
 FOREIGN KEY(project_id,github_actor) REFERENCES project_apps(project_id,bot_id),
 FOREIGN KEY(project_id,gitlab_actor) REFERENCES gitlab_bots(project_id,coder_id)
) STRICT;
INSERT INTO foreground_tasks SELECT id,project_id,issue,coder_id,version,paused,cancelled,workspace,target,branch,head_sha,pull_request,reason,phase,repair_rounds,ci_started,ci_state,review_sha,issue_state,0 FROM tasks;
CREATE TEMP TABLE saved_runs AS SELECT * FROM runs;
CREATE TEMP TABLE saved_actions AS SELECT * FROM pending_actions;
DELETE FROM runs;
DELETE FROM pending_actions;
DROP TABLE tasks;
ALTER TABLE foreground_tasks RENAME TO tasks;
INSERT INTO runs SELECT * FROM saved_runs;
INSERT INTO pending_actions SELECT * FROM saved_actions;
DROP TABLE saved_runs;
DROP TABLE saved_actions;
CREATE TABLE IF NOT EXISTS gitlab_approvals (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 mr_id INTEGER NOT NULL CHECK(mr_id>0),
 reviewer_id INTEGER NOT NULL CHECK(reviewer_id>0)
) STRICT;
PRAGMA user_version=8;`

// RecordApproval associates a SHA-guarded write with its active review run.
// It is usable across polls only after EndRun verifies the remote evidence.
func (s *Store) RecordApproval(ctx context.Context, t Task, mrID, reviewer int64) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO gitlab_approvals
 SELECT r.id,?,b.reviewer_id FROM runs r JOIN tasks t ON r.task_id=t.id JOIN gitlab_bots b ON b.project_id=t.project_id
 WHERE r.id=? AND r.writer=? AND r.role='Reviewer' AND r.status='running' AND r.turns>0 AND t.id=? AND t.head_sha=? AND r.baseline_sha=t.head_sha AND r.pull_request=t.pull_request AND b.reviewer_id=? AND t.paused=0 AND t.cancelled=0`, mrID, t.RunID, s.writer, t.ID, t.HeadSHA, reviewer)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrStale
	}
	return nil
}

// ReviewReceipt identifies the latest review of this MR and head. Recovery
// can recheck a saved receipt even if the final run update was lost.
func (s *Store) ReviewReceipt(ctx context.Context, t Task, mrID, reviewer int64) (int64, bool, error) {
	var run int64
	var approved bool
	err := s.db.QueryRowContext(ctx, `SELECT r.id, a.run_id IS NOT NULL AND
 (r.status='verified' OR r.id=? AND (r.status='running' OR EXISTS(
 SELECT 1 FROM run_recovery WHERE run_id=r.id AND observed=1)))
 FROM runs r LEFT JOIN gitlab_approvals a ON a.run_id=r.id AND a.mr_id=? AND a.reviewer_id=?
 WHERE r.task_id=? AND r.pull_request=? AND r.baseline_sha=? AND r.role='Reviewer'
 ORDER BY r.id DESC LIMIT 1`, t.RunID, mrID, reviewer, t.ID, t.PullRequest, t.HeadSHA).Scan(&run, &approved)
	return run, approved, err
}
