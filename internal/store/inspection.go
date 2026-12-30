package store

import "context"

// ProjectSummary identifies a registration without exposing checkout or account details.
type ProjectSummary struct {
	ID              int64
	GitLab, Enabled bool
}

// TaskSummary contains only public progress fields for local inspection.
type TaskSummary struct {
	ID, ProjectID, Issue, Version int64
	Phase                         string
	Paused, Cancelled             bool
}

// Projects lists registrations in ID order, bounded at the query.
func (s *Store) Projects(ctx context.Context, limit int) ([]ProjectSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT p.id,b.project_id IS NOT NULL,e.project_id IS NOT NULL FROM projects p
LEFT JOIN gitlab_bots b ON b.project_id=p.id
LEFT JOIN enabled_projects e ON e.project_id=p.id ORDER BY p.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []ProjectSummary
	for rows.Next() {
		var p ProjectSummary
		if err := rows.Scan(&p.ID, &p.GitLab, &p.Enabled); err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

// Tasks lists recent tasks first without reading sessions or paths.
func (s *Store) Tasks(ctx context.Context, limit int) ([]TaskSummary, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,project_id,issue,version,phase,reason,paused,cancelled FROM tasks ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []TaskSummary
	for rows.Next() {
		var t TaskSummary
		var reason string
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Issue, &t.Version, &t.Phase, &reason, &t.Paused, &t.Cancelled); err != nil {
			return nil, err
		}
		t.Phase = DisplayPhase(t.Phase, reason)
		result = append(result, t)
	}
	return result, rows.Err()
}
