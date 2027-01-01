package store

import (
	"context"
	"database/sql"
)

const grantSchema = `
CREATE TABLE IF NOT EXISTS repair_offers(task_id INTEGER PRIMARY KEY REFERENCES tasks(id), snapshot TEXT NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS repair_grants(
 task_id INTEGER NOT NULL REFERENCES tasks(id),
 version INTEGER NOT NULL,
 head TEXT NOT NULL,
 snapshot TEXT NOT NULL,
 round INTEGER NOT NULL,
 used_by INTEGER UNIQUE REFERENCES runs(id),
 retired INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(task_id,version)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS pending_grant ON repair_grants(task_id) WHERE used_by IS NULL AND retired=0;
CREATE TABLE IF NOT EXISTS paused_grant_runs(run_id INTEGER PRIMARY KEY REFERENCES runs(id)) STRICT;
PRAGMA user_version=29;`

// A run ID alone proves neither consent nor the authorized snapshot.
// Keep those preview records separate from grants that can be spent.
func migrateGrants(ctx context.Context, tx *sql.Tx) error {
	var idsOnly bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=1 AND max(name)='run_id'
 FROM pragma_table_info('repair_grants')`).Scan(&idsOnly); err != nil {
		return err
	}
	if idsOnly {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE repair_grants RENAME TO preview_repair_grants"); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, grantSchema)
	return err
}

// Only sealControlled can certify a pre-launch pause. Keep that proof
// distinct from an exit certificate for a process that actually started.
func (r Recovery) safeForGrant(t Task) bool {
	return !r.Uncertain && (r.Exited || r.neverLaunched && r.Baseline == t.HeadSHA && r.PullRequest == t.PullRequest)
}

// OfferRepair replaces a stale proposal or unused grant with a verified block.
// An empty digest withdraws the proposal without clearing the block.
func (s *Store) OfferRepair(ctx context.Context, t Task, digest, state string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		blocked := c.Phase == "Blocked" && (c.Reason == "repair_limit" || c.Grant != "" && (StartupFailure(c.Reason) || c.Reason == "interrupted"))
		if c.Paused || c.PullRequest <= 0 || !c.waiting() && !blocked {
			return ErrStale
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil {
			return err
		}
		if !proof.safeForGrant(*c) {
			digest = ""
		}
		if c.Phase == "Blocked" && c.Reason != "repair_limit" {
			if !proof.Exited || proof.Observed || proof.Uncertain || !proof.IsRepair() || c.Turns != 0 || proof.Baseline != c.HeadSHA {
				return ErrStale
			}
			if err = retireReservation(ctx, tx, *c); err != nil {
				return err
			}
		}
		previous, started := c.CIState, c.CIStarted
		if state != "" {
			if err = c.observeCI(state); err != nil {
				return err
			}
		}
		if c.RepairOffer == digest && c.Reason == "repair_limit" && c.Grant == "" && c.CIState == previous && c.CIStarted == started {
			return errUnchanged
		}
		c.Phase, c.Reason, c.RepairOffer = "Blocked", "repair_limit", digest
		if digest == "" {
			_, err = tx.ExecContext(ctx, "DELETE FROM repair_offers WHERE task_id=?", c.ID)
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO repair_offers VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET snapshot=excluded.snapshot", c.ID, digest)
		}
		return err
	})
}

// Free the unique revision slot only for certified, never-prompted repairs.
// A startup retry can be several runs after the original reservation.
func retireReservation(ctx context.Context, tx *sql.Tx, c Task) error {
	_, err := tx.ExecContext(ctx, `UPDATE runs SET purpose='unstarted_repair'
 WHERE task_id=? AND baseline_sha=? AND purpose='repair' AND turns=0 AND status='blocked'
 AND ended_at IS NOT NULL AND EXISTS(SELECT 1 FROM run_recovery x WHERE x.run_id=runs.id AND x.writer=runs.writer AND x.exited AND NOT x.observed)`, c.ID, c.HeadSHA)
	return err
}

// GrantRepair accepts a single revalidated proposal under the task version CAS.
func (s *Store) GrantRepair(ctx context.Context, t Task, digest string) (Task, error) {
	return s.change(ctx, t, func(tx *sql.Tx, c *Task) error {
		if c.Phase != "Blocked" || c.Reason != "repair_limit" || c.Paused || c.Grant != "" || digest == "" || digest != c.RepairOffer {
			return ErrStale
		}
		proof, err := readRecovery(ctx, tx, *c)
		if err != nil || !proof.safeForGrant(*c) {
			return ErrStale
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO repair_grants(task_id,version,head,snapshot,round) VALUES(?,?,?,?,?)`, c.ID, c.Version, c.HeadSHA, digest, c.RepairRounds+1)
		c.Phase, c.Reason, c.Grant = "Reviewing", "", digest
		return err
	})
}

func updateGrant(ctx context.Context, tx *sql.Tx, c *Task) error {
	if c.Phase != "Blocked" || c.Reason != "repair_limit" || c.Cancelled {
		if c.RepairOffer != "" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM repair_offers WHERE task_id=?", c.ID); err != nil {
				return err
			}
			c.RepairOffer = ""
		}
	}
	if c.Grant == "" {
		return nil
	}
	if !c.Paused && !c.Cancelled && (c.Phase == "Reviewing" || c.Phase == "Repairing" || c.Phase == "Blocked" && (StartupFailure(c.Reason) || c.Reason == "interrupted")) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE repair_grants SET retired=1 WHERE task_id=? AND retired=0 AND used_by IS NULL`, c.ID)
	c.Grant = ""
	return err
}

// GrantStatus exposes counts without provider evidence or session details.
type GrantStatus struct {
	CanGrant, GrantPending bool
	Grants, GrantsUsed     int
}

func grantFields(version int) string {
	if version < 29 {
		return "0,0,0,0"
	}
	return `EXISTS(SELECT 1 FROM repair_offers o JOIN enabled_projects p0 ON p0.project_id=t.project_id WHERE o.task_id=t.id),
 EXISTS(SELECT 1 FROM repair_grants g WHERE g.task_id=t.id AND retired=0 AND used_by IS NULL),
 (SELECT count(*) FROM repair_grants g WHERE g.task_id=t.id),
 (SELECT count(used_by) FROM repair_grants g WHERE g.task_id=t.id)`
}

// SpentRepairGrant returns the snapshot consumed by the interrupted round.
// A chain of resume_repair entries still belongs to the original charged run.
func (s *Store) SpentRepairGrant(ctx context.Context, t Task) (string, error) {
	var snapshot string
	err := s.db.QueryRowContext(ctx, `SELECT coalesce((SELECT snapshot FROM repair_grants
 WHERE task_id=? AND head=? AND round=? AND used_by=(
 SELECT max(id) FROM runs WHERE task_id=? AND id<=? AND purpose<>'resume_repair'
 )), '')`, t.ID, t.HeadSHA, t.RepairRounds, t.ID, t.RunID).Scan(&snapshot)
	return snapshot, err
}
