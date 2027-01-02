package store

// Identity chooses the registered Coder and review evidence source.
// The zero value retains dual-bot semantics for legacy callers.
type Identity string

const (
	Personal  Identity = "personal"
	SingleBot Identity = "single-bot"
	DualBot   Identity = "dual-bot"
)

// Mode resolves the legacy default.
func (i Identity) Mode() Identity {
	if i == "" {
		return DualBot
	}
	return i
}

// Local indicates an independent local Reviewer without platform credentials.
func (i Identity) Local() bool { return i == Personal || i == SingleBot }

const identitySchema = `
CREATE TABLE IF NOT EXISTS project_identity (
 project_id INTEGER PRIMARY KEY REFERENCES projects(id),
 mode TEXT NOT NULL CHECK(mode IN ('dual-bot','personal','single-bot'))
) STRICT;
INSERT OR IGNORE INTO project_identity SELECT id,'dual-bot' FROM projects;
CREATE TEMP TABLE saved_apps AS SELECT * FROM project_apps;
DROP TABLE project_apps;
CREATE TABLE project_apps (
 project_id INTEGER NOT NULL REFERENCES projects(id),
 role TEXT NOT NULL CHECK(role IN ('Coder','Reviewer')),
 app_id INTEGER NOT NULL CHECK(app_id >= 0),
 bot_id INTEGER NOT NULL CHECK(bot_id > 0),
 installation_id INTEGER NOT NULL CHECK(installation_id >= 0),
 slug TEXT NOT NULL,
 bot_login TEXT NOT NULL,
 key_ref TEXT NOT NULL,
 PRIMARY KEY(project_id,role),
 UNIQUE(project_id,app_id), UNIQUE(project_id,bot_id), UNIQUE(project_id,installation_id)
) STRICT;

INSERT INTO project_apps SELECT * FROM saved_apps;
DROP TABLE saved_apps;
CREATE TEMP TABLE saved_lab AS SELECT * FROM gitlab_bots;
DROP TABLE gitlab_bots;
CREATE TABLE IF NOT EXISTS gitlab_bots (
 project_id INTEGER PRIMARY KEY REFERENCES projects(id),
 coder_id INTEGER NOT NULL CHECK(coder_id>0),
 coder_login TEXT NOT NULL,
 coder_email TEXT NOT NULL,
 reviewer_id INTEGER NOT NULL CHECK(reviewer_id>=0 AND reviewer_id<>coder_id),
 reviewer_login TEXT NOT NULL,
 reviewer_email TEXT NOT NULL,
 credential_version TEXT NOT NULL,
 allow_advertised_origin_mismatch INTEGER NOT NULL DEFAULT 0 CHECK(allow_advertised_origin_mismatch IN (0,1)),
 allow_http INTEGER NOT NULL DEFAULT 0 CHECK(allow_http IN (0,1)),
 ca_pem TEXT NOT NULL DEFAULT '' CHECK(allow_http=0 OR ca_pem='')
) STRICT;

INSERT INTO gitlab_bots SELECT * FROM saved_lab;
DROP TABLE saved_lab;
CREATE UNIQUE INDEX gitlab_coder ON gitlab_bots(project_id,coder_id);
CREATE TABLE IF NOT EXISTS local_reviews (
 run_id INTEGER PRIMARY KEY REFERENCES runs(id),
 head TEXT NOT NULL, verdict TEXT NOT NULL CHECK(verdict IN ('LOCAL_PASS','LOCAL_CHANGES')),
 findings TEXT NOT NULL
) STRICT;
PRAGMA user_version=30;`
