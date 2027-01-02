package store

import (
	"context"
	"database/sql"
	"errors"
)

// HistoryEntry pairs a recorded run with the task's current local state.
// Free-form fields, including session IDs and agent names, are excluded.
type HistoryEntry struct {
	LocalReview string
	GrantStatus
	LastActivity                                      int64
	Activity                                          string
	ID, TaskID, ProjectID, Issue, PullRequest, Rounds int64
	Started, Ended, Turns                             int64
	GitLab, Paused, Cancelled                         bool
	Role, Purpose, Status, Reason, Phase, Block       string
}

// ReadHistory returns at most 100 runs, newest first, after issue selection.
func ReadHistory(ctx context.Context, home string, issue int64, limit int) ([]HistoryEntry, error) {
	if issue < 0 || limit < 1 || limit > 100 {
		return nil, errors.New("invalid history parameters")
	}
	var entries []HistoryEntry
	err := readSnapshot(ctx, home, func(tx *sql.Tx, version int) error {
		activity := "r.started_at"
		if version >= 28 {
			activity = "coalesce((SELECT activity FROM run_owners o WHERE o.run_id=r.id AND o.writer=r.writer),r.started_at)"
		}
		local := "''"
		if version >= 30 {
			local = `CASE WHEN r.role='Reviewer' AND EXISTS(SELECT 1 FROM project_identity i WHERE i.project_id=t.project_id AND i.mode<>'dual-bot') THEN
 CASE (SELECT verdict FROM local_reviews WHERE run_id=r.id AND head=r.baseline_sha AND r.status='verified') WHEN 'LOCAL_PASS' THEN 'pass' WHEN 'LOCAL_CHANGES' THEN 'changes' ELSE 'unverified' END ELSE '' END`
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+local+","+grantFields(version)+`,`+activity+`,r.writer,r.id,t.id,t.project_id,t.issue,t.pull_request,t.repair_rounds,
 r.started_at,coalesce(r.ended_at,0),r.turns,b.project_id IS NOT NULL,t.paused,t.cancelled,
 r.role,r.purpose,r.status,r.reason,
 CASE WHEN t.phase='Repairing' AND EXISTS(SELECT 1 FROM runs active WHERE active.task_id=t.id AND active.purpose='sync' AND active.ended_at IS NULL) THEN 'Syncing' ELSE t.phase END,t.reason
 FROM runs r JOIN tasks t ON t.id=r.task_id LEFT JOIN gitlab_bots b ON b.project_id=t.project_id
 WHERE (?1=0 OR t.issue=?1) ORDER BY r.id DESC LIMIT ?2`, issue, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var e HistoryEntry
			var writer string
			if err := rows.Scan(&e.LocalReview, &e.CanGrant, &e.GrantPending, &e.Grants, &e.GrantsUsed, &e.LastActivity, &writer, &e.ID, &e.TaskID, &e.ProjectID, &e.Issue, &e.PullRequest, &e.Rounds, &e.Started, &e.Ended, &e.Turns, &e.GitLab, &e.Paused, &e.Cancelled, &e.Role, &e.Purpose, &e.Status, &e.Reason, &e.Phase, &e.Block); err != nil {
				return err
			}
			e.Activity = activityID(writer, e.ID)
			switch e.Role {
			case "Coder", "Reviewer":
			default:
				e.Role = "unknown"
			}
			switch e.Purpose {
			case "implementation", "review", "repair", "sync", "resume_coding", "resume_review", "fresh_review", "retry_coding", "retry_review", "retry_fresh_review", "retry_repair", "resume_repair", "unstarted_review", "unstarted_repair":
			default:
				e.Purpose = "unknown"
			}
			switch e.Phase {
			case "Pending", "Coding", "Reviewing", "RunningReview", "Repairing", "Syncing", "AwaitingMerge", "Done", "Blocked":
			default:
				e.Phase = "unknown"
			}
			switch e.Status {
			case "running", "verified", "blocked", "cancelled":
			default:
				e.Status = "unknown"
			}
			if e.Reason != "" && !safeReason(e.Reason) {
				e.Reason = "unknown"
			}
			if e.Phase != "Blocked" && e.Block != "termination_unconfirmed" {
				e.Block = ""
			} else if !safeReason(e.Block) {
				e.Block = "unknown"
			}
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return entries, err
}
