// Package store persists Batonic's registrations and task progress in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "modernc.org/sqlite"
)

// Store owns the user's SQLite connection.
type Store struct {
	db     *sql.DB
	writer string
}

// Open creates or migrates the database inside an absolute Batonic home.
func Open(ctx context.Context, home string) (*Store, error) {
	if !filepath.IsAbs(home) {
		return nil, errors.New("use an absolute Batonic home")
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, errors.New("cannot create Batonic home; check directory permissions")
	}
	path := filepath.Join(home, "batonic.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, errors.New("cannot open batonic.db; check file permissions")
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := databaseURL(path, "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	db, err := sql.Open("sqlite", u)
	if err != nil {
		return nil, errors.New("cannot initialize SQLite")
	}
	db.SetMaxOpenConns(1)
	if err := migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, writer: rand.Text()}, nil
}

func databaseURL(path, options string) string {
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: options}
	return u.String()
}

// Close releases the database.
func (s *Store) Close() error { return s.db.Close() }

const currentSchemaVersion = 18

func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("open registration database: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		_, err = tx.ExecContext(ctx, `
CREATE TABLE projects (
 id INTEGER PRIMARY KEY,
 path TEXT NOT NULL UNIQUE,
 host TEXT NOT NULL,
 repository TEXT NOT NULL COLLATE NOCASE,
 repository_id INTEGER NOT NULL CHECK(repository_id > 0),
 owner_id INTEGER NOT NULL CHECK(owner_id > 0),
 owner_login TEXT NOT NULL,
 author_name TEXT NOT NULL,
 author_email TEXT NOT NULL,
 UNIQUE(host,repository_id), UNIQUE(host,repository)
) STRICT;
CREATE TABLE project_apps (
 project_id INTEGER NOT NULL REFERENCES projects(id),
 role TEXT NOT NULL CHECK(role IN ('Coder','Reviewer')),
 app_id INTEGER NOT NULL CHECK(app_id > 0),
 bot_id INTEGER NOT NULL CHECK(bot_id > 0),
 installation_id INTEGER NOT NULL CHECK(installation_id > 0),
 slug TEXT NOT NULL,
 bot_login TEXT NOT NULL,
 key_ref TEXT NOT NULL,
 PRIMARY KEY(project_id,role),
 UNIQUE(project_id,app_id), UNIQUE(project_id,bot_id), UNIQUE(project_id,installation_id)
) STRICT;
PRAGMA user_version=1;`)
		if err != nil {
			return fmt.Errorf("create registration tables: %w", err)
		}
		fallthrough
	case 1:
		if _, err := tx.ExecContext(ctx, taskSchema); err != nil {
			return fmt.Errorf("create task tables: %w", err)
		}
		fallthrough
	case 2:
		if _, err := tx.ExecContext(ctx, reviewSchema); err != nil {
			return fmt.Errorf("migrate review and repair records: %w", err)
		}
		fallthrough
	case 3:
		if _, err := tx.ExecContext(ctx, gitLabSchema); err != nil {
			return fmt.Errorf("create GitLab bindings: %w", err)
		}
		fallthrough
	case 4:
		if _, err := tx.ExecContext(ctx, `ALTER TABLE gitlab_bots ADD COLUMN allow_advertised_origin_mismatch INTEGER NOT NULL DEFAULT 0 CHECK(allow_advertised_origin_mismatch IN (0,1));
 PRAGMA user_version=5;`); err != nil {
			return fmt.Errorf("migrate GitLab origin policy: %w", err)
		}
		fallthrough
	case 5:
		if _, err := tx.ExecContext(ctx, `ALTER TABLE gitlab_bots ADD COLUMN allow_http INTEGER NOT NULL DEFAULT 0 CHECK(allow_http IN (0,1));
 PRAGMA user_version=6;`); err != nil {
			return fmt.Errorf("migrate GitLab HTTP consent: %w", err)
		}
		fallthrough
	case 6:
		if _, err := tx.ExecContext(ctx, `ALTER TABLE gitlab_bots ADD COLUMN ca_pem TEXT NOT NULL DEFAULT '' CHECK(allow_http=0 OR ca_pem='');
 PRAGMA user_version=7;`); err != nil {
			return fmt.Errorf("migrate GitLab project trust: %w", err)
		}
		fallthrough
	case 7:
		if _, err := tx.ExecContext(ctx, foregroundSchema); err != nil {
			return fmt.Errorf("migrate foreground tasks: %w", err)
		}
		fallthrough
	case 8:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS enabled_projects (
 project_id INTEGER PRIMARY KEY REFERENCES projects(id)
) STRICT;
PRAGMA user_version=9;`); err != nil {
			return fmt.Errorf("migrate project enablement: %w", err)
		}
		fallthrough
	case 9:
		if _, err := tx.ExecContext(ctx, recoverySchema); err != nil {
			return fmt.Errorf("migrate run recovery: %w", err)
		}
		fallthrough
	case 10:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS github_targets (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), tip TEXT NOT NULL
) STRICT;
PRAGMA user_version=11;`); err != nil {
			return fmt.Errorf("migrate GitHub targets: %w", err)
		}
		fallthrough
	case 11:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS task_settings (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), digest TEXT NOT NULL CHECK(length(digest)=64)
 ) STRICT;
 PRAGMA user_version=12;`); err != nil {
			return fmt.Errorf("migrate task settings: %w", err)
		}
		fallthrough
	case 12:
		if _, err := tx.ExecContext(ctx, evidenceSchema); err != nil {
			return fmt.Errorf("migrate status evidence: %w", err)
		}
		fallthrough
	case 13, 14, 15:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS task_retries (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), version INTEGER NOT NULL,
 run_id INTEGER NOT NULL REFERENCES runs(id), head TEXT NOT NULL, step TEXT NOT NULL
) STRICT;`); err != nil {
			return fmt.Errorf("migrate task retries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS task_backoff (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), version INTEGER NOT NULL,
 run_id INTEGER NOT NULL, head TEXT NOT NULL,
 attempt INTEGER NOT NULL CHECK(attempt>=0), max_retries INTEGER NOT NULL CHECK(max_retries>=attempt),
 due_ms INTEGER NOT NULL, advanced INTEGER NOT NULL CHECK(advanced IN (0,1)),
 pending_worker INTEGER NOT NULL DEFAULT 0 CHECK(pending_worker IN (0,1))
) STRICT;`); err != nil {
			return fmt.Errorf("migrate task backoff: %w", err)
		}
		// Schema 15 may contain fetch failures or an older retry table.
		// CREATE IF NOT EXISTS leaves existing checkpoints intact.
		var hasWorker bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('task_backoff') WHERE name='pending_worker')`).Scan(&hasWorker); err != nil {
			return err
		}
		if !hasWorker {
			// Older pending checkpoints cannot distinguish screening from a
			// worker read. Workers recheck dependencies and retain the budget.
			if _, err := tx.ExecContext(ctx, `ALTER TABLE task_backoff ADD COLUMN pending_worker INTEGER NOT NULL DEFAULT 0 CHECK(pending_worker IN (0,1));
UPDATE task_backoff SET pending_worker=1 WHERE run_id=0 AND attempt>0;`); err != nil {
				return fmt.Errorf("migrate pending worker backoff: %w", err)
			}
		}
	case 16, 17, currentSchemaVersion:
	default:
		return errors.New("unsupported batonic.db version; use a compatible Batonic release")
	}
	// Version 14 shipped coding bindings on main and retry intents on
	// the feature branch. Complete either schema without dropping data.
	if version < 17 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS coding_issues (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), digest TEXT NOT NULL CHECK(length(digest)=64)
 ) STRICT;
 CREATE TABLE IF NOT EXISTS publication_effects (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id)
 ) STRICT;
 INSERT OR IGNORE INTO publication_effects SELECT id FROM runs WHERE status='blocked' AND reason IN ('ambiguous','agent') AND role='Coder' AND pull_request=0;
 UPDATE tasks SET version=version+1 WHERE phase='Blocked' AND EXISTS (
 SELECT 1 FROM task_backoff b WHERE b.task_id=tasks.id AND b.version=tasks.version AND b.advanced=1 AND b.attempt=0
 AND b.head=tasks.head_sha AND b.run_id=coalesce((SELECT max(id) FROM runs WHERE task_id=tasks.id),0))
 AND NOT EXISTS (SELECT 1 FROM task_retries r WHERE r.task_id=tasks.id AND r.version=tasks.version);
 PRAGMA user_version=17;`); err != nil {
			return fmt.Errorf("migrate coding issue bindings: %w", err)
		}
	}
	if version < currentSchemaVersion {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fetch_failures (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 version INTEGER NOT NULL,
 category TEXT NOT NULL CHECK(category IN ('transport','authentication','permission','missing','local','unknown')),
 attempt INTEGER NOT NULL CHECK(attempt>=0),
 due INTEGER NOT NULL CHECK(due=0 OR category='transport')
 ) STRICT;
 PRAGMA user_version=18;`); err != nil {
			return fmt.Errorf("migrate fetch failures: %w", err)
		}
	}
	if err := recoverControlled(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Project is a verified GitHub registration. ID is assigned locally.
type Project struct {
	ID, OwnerID, RepositoryID                                   int64
	Path, Host, Repository, OwnerLogin, AuthorName, AuthorEmail string
	Coder, Reviewer                                             App
}

// App binds one role to an installation. KeyRef identifies a system credential.
type App struct {
	AppID, BotID, InstallationID int64
	Slug, BotLogin, KeyRef       string
}

// ErrNotFound indicates that this checkout has no registration.
var ErrNotFound = errors.New("project not registered")

func (a App) valid(owner int64, role string) bool {
	return a.AppID > 0 && a.BotID > 0 && a.InstallationID > 0 && a.Slug != "" &&
		a.BotLogin == a.Slug+"[bot]" && a.KeyRef == fmt.Sprintf("github.com/%d/%d/%s", owner, a.AppID, role)
}

func (p Project) valid() bool {
	owner, repo, _ := strings.Cut(p.Repository, "/")
	return filepath.IsAbs(p.Path) && filepath.Clean(p.Path) == p.Path && p.Host == "github.com" &&
		owner != "" && repo != "" && !strings.ContainsAny(p.Repository, ":@?#\\ \r\n") && !strings.Contains(repo, "/") &&
		p.OwnerID > 0 && p.RepositoryID > 0 && p.OwnerLogin != "" && p.AuthorName != "" && p.AuthorEmail != "" &&
		p.Coder.valid(p.OwnerID, "Coder") && p.Reviewer.valid(p.OwnerID, "Reviewer") &&
		p.Coder.AppID != p.Reviewer.AppID && p.Coder.BotID != p.Reviewer.BotID &&
		p.Coder.InstallationID != p.Reviewer.InstallationID && !strings.EqualFold(p.Coder.Slug, p.Reviewer.Slug)
}

// Register atomically saves both roles. A repeated request must match the
// existing binding. A different path, identity or remote requires investigation.
func (s *Store) Register(ctx context.Context, p Project) (int64, error) {
	if !p.valid() {
		return 0, errors.New("check project path, owner and both GitHub App bindings")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := find(ctx, tx, p.Path)
	if err == nil {
		if p.ID == 0 {
			p.ID = current.ID
		}
		if current != p {
			return 0, errors.New("project binding changed; verify the registered owner, repository and Apps")
		}
		return current.ID, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if p.ID != 0 {
		return 0, errors.New("cannot assign an existing project ID to a new path")
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO projects(path,host,repository,repository_id,owner_id,owner_login,author_name,author_email)
 VALUES(?,?,?,?,?,?,?,?) RETURNING id`, p.Path, p.Host, p.Repository, p.RepositoryID, p.OwnerID, p.OwnerLogin, p.AuthorName, p.AuthorEmail).Scan(&p.ID)
	if err != nil {
		return 0, fmt.Errorf("register project; check for duplicate repository bindings: %w", err)
	}
	for _, role := range []struct {
		name string
		app  App
	}{{"Coder", p.Coder}, {"Reviewer", p.Reviewer}} {
		a := role.app
		_, err = tx.ExecContext(ctx, `INSERT INTO project_apps(project_id,role,app_id,bot_id,installation_id,slug,bot_login,key_ref)
 VALUES(?,?,?,?,?,?,?,?)`, p.ID, role.name, a.AppID, a.BotID, a.InstallationID, a.Slug, a.BotLogin, a.KeyRef)
		if err != nil {
			return 0, fmt.Errorf("register %s binding: %w", role.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return p.ID, nil
}

// Find loads the project and both role bindings in one consistent read.
func (s *Store) Find(ctx context.Context, path string) (Project, error) {
	return find(ctx, s.db, path)
}

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func find(ctx context.Context, r reader, path string) (Project, error) {
	var p Project
	c, v := &p.Coder, &p.Reviewer
	err := r.QueryRowContext(ctx, `SELECT p.id,p.path,p.host,p.repository,p.repository_id,p.owner_id,p.owner_login,p.author_name,p.author_email,
 c.app_id,c.bot_id,c.installation_id,c.slug,c.bot_login,c.key_ref,
 v.app_id,v.bot_id,v.installation_id,v.slug,v.bot_login,v.key_ref
 FROM projects p
 LEFT JOIN project_apps c ON c.project_id=p.id AND c.role='Coder'
 LEFT JOIN project_apps v ON v.project_id=p.id AND v.role='Reviewer'
 WHERE p.path=?`, path).Scan(&p.ID, &p.Path, &p.Host, &p.Repository, &p.RepositoryID, &p.OwnerID, &p.OwnerLogin, &p.AuthorName, &p.AuthorEmail,
		&c.AppID, &c.BotID, &c.InstallationID, &c.Slug, &c.BotLogin, &c.KeyRef,
		&v.AppID, &v.BotID, &v.InstallationID, &v.Slug, &v.BotLogin, &v.KeyRef)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("read project registration: %w", err)
	}
	if !p.valid() {
		return Project{}, errors.New("invalid stored GitHub registration")
	}
	return p, nil
}
