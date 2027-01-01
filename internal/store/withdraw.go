package store

import "context"

const markWithdrawal = `INSERT OR IGNORE INTO merge_withdrawals(task_id,version)
 SELECT task_id,version FROM merge_intents WHERE auto_revision IS NOT NULL AND state IN ('pending','queued')`

// WithdrawAutomatic marks the exact outstanding reservation for recovery.
func (s *Store) WithdrawAutomatic(ctx context.Context, m MergeIntent) error {
	_, err := s.db.ExecContext(ctx, markWithdrawal+" AND task_id=? AND version=?", m.TaskID, m.Version)
	return err
}

// ClaimWithdrawal consumes the single write opportunity just before the
// provider call. A crash after this point requires read-only reconciliation.
func (s *Store) ClaimWithdrawal(ctx context.Context, m MergeIntent) error {
	res, err := s.db.ExecContext(ctx, `UPDATE merge_withdrawals SET attempted=1
 WHERE task_id=? AND version=? AND attempted=0 AND EXISTS(
 SELECT 1 FROM merge_intents WHERE task_id=? AND version=? AND auto_revision=? AND queued=1
 AND state='queued' AND request_id=? AND head=? AND target=? AND pull_request=? AND merger_id=?)`,
		m.TaskID, m.Version, m.TaskID, m.Version, m.ConsentRevision, m.RequestID, m.Head, m.Target, m.PullRequest, m.MergerID)
	if err != nil {
		return err
	}
	return requireMergeUpdate(res)
}

// AutomaticReservation is an unresolved automatic submission and its controls.
type AutomaticReservation struct {
	TaskID, Issue, Version int64
	Withdraw               bool
}

// AutomaticReservations includes disabled projects and paused tasks.
func (s *Store) AutomaticReservations(ctx context.Context, path string) ([]AutomaticReservation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.issue,mi.version,mw.task_id IS NOT NULL
 FROM merge_intents mi JOIN tasks t ON t.id=mi.task_id JOIN projects p ON p.id=mi.project_id
 LEFT JOIN merge_withdrawals mw ON mw.task_id=mi.task_id AND mw.version=mi.version
 WHERE p.path=? AND mi.auto_revision IS NOT NULL AND mi.state IN ('pending','queued') ORDER BY t.id`, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []AutomaticReservation
	for rows.Next() {
		var r AutomaticReservation
		if err := rows.Scan(&r.TaskID, &r.Issue, &r.Version, &r.Withdraw); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}
