package store

import (
	"context"
	"database/sql"
	"errors"
)

// SetEnabled changes the polling preference and retires automatic waiting requests on disablement for an exact registered root.
func (s *Store) SetEnabled(ctx context.Context, path string, enabled bool) error {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT id FROM projects WHERE path=?", path).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	query := "DELETE FROM enabled_projects WHERE project_id=?"
	if enabled {
		query = "INSERT INTO enabled_projects(project_id) VALUES(?) ON CONFLICT DO NOTHING"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, query, id); err != nil {
		return err
	}
	if !enabled {
		if _, err = tx.ExecContext(ctx, markWithdrawal+" AND project_id=?", id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM waiting_merges WHERE project_id=? AND auto_revision IS NOT NULL", id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Enabled returns registered roots by ID. Each worker validates its own bindings.
func (s *Store) Enabled(ctx context.Context) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,path FROM projects JOIN enabled_projects ON id=project_id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	paths := make(map[int64]string)
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		paths[id] = path
	}
	return paths, rows.Err()
}
