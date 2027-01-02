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
	db         *sql.DB
	writer     string
	home       string
	messageKey [32]byte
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
	s := &Store{db: db, writer: rand.Text(), home: home}
	rand.Read(s.messageKey[:])
	return s, nil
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

const currentSchemaVersion = 30

// Retry previews numbered their schemas one ahead of the corresponding
// release. Use the same layout for read-only status and migration so a
// version 15 preview never tries to join the missing fetch failure table.
func schemaVersion(ctx context.Context, tx *sql.Tx) (int, error) {
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	// Preview databases shared version numbers. Read only installed fields
	// and replay idempotent migrations from the first missing feature.
	if version >= 17 && version <= currentSchemaVersion {
		var revision, messages, requests, deadlines, inputs, syncs, submissions, detail, merger, waiting, owners bool
		if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='revision_status'),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='task_messages'),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='retry_requests') AND EXISTS(SELECT 1 FROM pragma_table_info('read_retries') WHERE name='worker'),
 EXISTS(SELECT 1 FROM pragma_table_info('read_retries') WHERE name='provider_until') AND
 EXISTS(SELECT 1 FROM pragma_table_info('fetch_failures') WHERE name='provider_until'),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_inputs'),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='target_syncs'),
 (SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('review_submissions','pending_gitlab_discussions'))=2,
 EXISTS(SELECT 1 FROM pragma_table_info('task_display') WHERE name='ci_detail'),
 (SELECT count(*)=2 FROM sqlite_schema WHERE type='table' AND name IN ('merge_intents','merger_bindings')),
 EXISTS(SELECT 1 FROM pragma_table_info('waiting_merges') WHERE name='generation') AND
 EXISTS(SELECT 1 FROM pragma_table_info('waiting_merges') WHERE name='auto_revision') AND
 EXISTS(SELECT 1 FROM pragma_table_info('merge_intents') WHERE name='auto_revision'),
 (SELECT count(*)=2 FROM sqlite_schema WHERE type='table' AND name IN ('run_owners','daemon_starts'))`).Scan(&revision, &messages, &requests, &deadlines, &inputs, &syncs, &submissions, &detail, &merger, &waiting, &owners); err != nil {
			return 0, err
		}
		switch {
		case !revision:
			return 16, nil
		case version >= 18 && !messages:
			return 17, nil
		case version >= 19 && !requests:
			return 18, nil
		case version >= 20 && !deadlines:
			return 19, nil
		case version >= 21 && !inputs:
			return 20, nil
		case version >= 22 && !syncs:
			return 21, nil
		case version >= 23 && !submissions:
			return 22, nil
		case version >= 24 && !detail:
			return 23, nil
		case version >= 25 && !merger:
			return 24, nil
		case version >= 26 && !waiting:
			return 25, nil
		case version >= 28 && !owners:
			return 27, nil
		}
	}
	if version == 14 || version == 15 {
		expected := "publication_effects"
		if version == 15 {
			expected = "fetch_failures"
		}
		var preview bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='read_retries')
 AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, expected).Scan(&preview); err != nil {
			return 0, err
		}
		if preview {
			version--
		}
	}
	return version, nil
}

func migrate(ctx context.Context, db *sql.DB) (failure error) {
	// Rebuild both referenced actor tables on the private migration connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer func() {
		_, restore := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON")
		failure = errors.Join(failure, restore)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("open registration database: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, err := schemaVersion(ctx, tx)
	if err != nil {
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
		// The foreground migration rebuilds tasks. A newer binding trigger
		// may still reference it during replay. Version 26 reinstalls it.
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS expire_merger_generation"); err != nil {
			return err
		}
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
	case 13:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS coding_issues (
 task_id INTEGER PRIMARY KEY REFERENCES tasks(id), digest TEXT NOT NULL CHECK(length(digest)=64)
 ) STRICT;
 CREATE TABLE IF NOT EXISTS publication_effects (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id)
 ) STRICT;
 INSERT OR IGNORE INTO publication_effects SELECT id FROM runs WHERE status='blocked' AND reason IN ('ambiguous','agent') AND role='Coder' AND pull_request=0;
 PRAGMA user_version=14;`); err != nil {
			return fmt.Errorf("migrate coding issue bindings: %w", err)
		}
		fallthrough
	case 14:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fetch_failures (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 version INTEGER NOT NULL,
 category TEXT NOT NULL CHECK(category IN ('transport','authentication','permission','missing','local','unknown')),
 attempt INTEGER NOT NULL CHECK(attempt>=0),
 due INTEGER NOT NULL CHECK(due=0 OR category='transport')
 ) STRICT;
 PRAGMA user_version=15;`); err != nil {
			return fmt.Errorf("migrate fetch failures: %w", err)
		}
		fallthrough
	case 15:
		if _, err := tx.ExecContext(ctx, retrySchema); err != nil {
			return fmt.Errorf("migrate read retries: %w", err)
		}
		fallthrough
	case 16:
		if _, err := tx.ExecContext(ctx, revisionSchema); err != nil {
			return fmt.Errorf("migrate revision evidence: %w", err)
		}
		fallthrough
	case 17:
		if _, err := tx.ExecContext(ctx, messageSchema); err != nil {
			return fmt.Errorf("migrate task messages: %w", err)
		}
		fallthrough
	case 18:
		if err := migrateRequests(ctx, tx); err != nil {
			return fmt.Errorf("migrate online retry: %w", err)
		}
		fallthrough
	case 19:
		if err := migrateProviderDeadlines(ctx, tx); err != nil {
			return fmt.Errorf("migrate provider deadlines: %w", err)
		}
		fallthrough
	case 20:
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS review_inputs (
 run_id INTEGER NOT NULL REFERENCES runs(id),
 digest TEXT NOT NULL,
 PRIMARY KEY(run_id,digest)
 ) STRICT;
 PRAGMA user_version=21;`); err != nil {
			return fmt.Errorf("migrate review inputs: %w", err)
		}
		fallthrough
	case 21:
		if _, err := tx.ExecContext(ctx, syncSchema); err != nil {
			return fmt.Errorf("migrate target syncs: %w", err)
		}
		fallthrough
	case 22:
		if _, err := tx.ExecContext(ctx, submissionSchema); err != nil {
			return fmt.Errorf("migrate review submissions: %w", err)
		}
		fallthrough
	case 23:
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('task_display') WHERE name='ci_detail')").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE task_display ADD COLUMN ci_detail TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
CREATE TRIGGER IF NOT EXISTS reset_ci_detail AFTER UPDATE OF head ON task_display
 WHEN new.head='' AND new.ci_detail<>'' BEGIN
 UPDATE task_display SET ci_detail='' WHERE task_id=new.task_id;
END;
PRAGMA user_version=24;`); err != nil {
			return err
		}
		fallthrough
	case 24:
		if _, err := tx.ExecContext(ctx, mergeSchema); err != nil {
			return fmt.Errorf("migrate merge intents: %w", err)
		}
		fallthrough
	case 25:
		var legacy bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='waiting_merges') AND NOT EXISTS(SELECT 1 FROM pragma_table_info('waiting_merges') WHERE name='generation')").Scan(&legacy); err != nil {
			return err
		}
		if legacy {
			// A preview request without a credential binding cannot authorize a write.
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET version=version+1 WHERE id IN (SELECT task_id FROM waiting_merges);
         ALTER TABLE waiting_merges ADD COLUMN generation TEXT NOT NULL DEFAULT '';`); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, waitingMergeSchema); err != nil {
			return fmt.Errorf("migrate waiting merges: %w", err)
		}
		// NULL retains the semantics of earlier single-head confirmations.
		for _, table := range []string{"waiting_merges", "merge_intents"} {
			var present bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name='auto_revision')", table).Scan(&present); err != nil {
				return err
			}
			if !present {
				if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN auto_revision INTEGER CHECK(auto_revision>=0)"); err != nil {
					return err
				}
			}
		}
		fallthrough
	case 26:
		if _, err := tx.ExecContext(ctx, autoMergeSchema); err != nil {
			return fmt.Errorf("migrate task merge consent: %w", err)
		}
		fallthrough
	case 27:
		if err := migrateOwnership(ctx, tx); err != nil {
			return fmt.Errorf("migrate run ownership: %w", err)
		}
		fallthrough
	case 28:
		if err := migrateGrants(ctx, tx); err != nil {
			return fmt.Errorf("migrate repair grants: %w", err)
		}
		fallthrough
	case 29:
		if _, err := tx.ExecContext(ctx, identitySchema); err != nil {
			return fmt.Errorf("migrate project identities: %w", err)
		}
		var invalid bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil || invalid {
			return errors.New("invalid identity migration references")
		}
	case currentSchemaVersion:
	default:
		return errors.New("unsupported batonic.db version; use a compatible Batonic release")
	}
	if err := recoverControlled(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Project is a verified GitHub registration. ID is assigned locally.
type Project struct {
	Identity                                                    Identity `json:",omitempty"`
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
		p.validActors()
}
func (p Project) validActors() bool {
	switch p.Identity.Mode() {
	case Personal:
		return p.Reviewer == (App{}) && p.Coder == (App{BotID: p.OwnerID, BotLogin: p.OwnerLogin})
	case SingleBot:
		return p.Reviewer == (App{}) && p.Coder.valid(p.OwnerID, "Coder") && p.Coder.BotID != p.OwnerID
	case DualBot:
		return p.Coder.valid(p.OwnerID, "Coder") && p.Reviewer.valid(p.OwnerID, "Reviewer") &&
			p.Coder.AppID != p.Reviewer.AppID && p.Coder.BotID != p.Reviewer.BotID &&
			p.Coder.InstallationID != p.Reviewer.InstallationID && !strings.EqualFold(p.Coder.Slug, p.Reviewer.Slug)
	}
	return false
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
		if p.Identity == DualBot {
			p.Identity = ""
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
	if _, err = tx.ExecContext(ctx, "INSERT INTO project_identity VALUES(?,?)", p.ID, p.Identity.Mode()); err != nil {
		return 0, err
	}
	for _, role := range []struct {
		name string
		app  App
	}{{"Coder", p.Coder}, {"Reviewer", p.Reviewer}} {
		a := role.app
		if a == (App{}) {
			continue
		}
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
 coalesce(v.app_id,0),coalesce(v.bot_id,0),coalesce(v.installation_id,0),coalesce(v.slug,''),coalesce(v.bot_login,''),coalesce(v.key_ref,''),i.mode
 FROM projects p JOIN project_identity i ON i.project_id=p.id
 LEFT JOIN project_apps c ON c.project_id=p.id AND c.role='Coder'
 LEFT JOIN project_apps v ON v.project_id=p.id AND v.role='Reviewer'
 WHERE p.path=?`, path).Scan(&p.ID, &p.Path, &p.Host, &p.Repository, &p.RepositoryID, &p.OwnerID, &p.OwnerLogin, &p.AuthorName, &p.AuthorEmail,
		&c.AppID, &c.BotID, &c.InstallationID, &c.Slug, &c.BotLogin, &c.KeyRef,
		&v.AppID, &v.BotID, &v.InstallationID, &v.Slug, &v.BotLogin, &v.KeyRef, &p.Identity)
	if p.Identity == DualBot {
		p.Identity = ""
	}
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
