package daemon

import (
	"context"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

// confirmMerge checks both the accepted daemon policy and the current files.
// The service reserves the task by advancing its version once before writing.
func (s *scheduler) confirmMerge(ctx context.Context, home string, m ipc.MergeTarget, t store.Task, reserved bool) (string, bool) {
	version := m.Version
	if reserved {
		version++
	}
	if t.ID != m.Task || t.Issue != m.Issue || t.ProjectID != m.Project || t.Version != version || t.PullRequest != m.Change || t.HeadSHA != m.Head || t.Target != m.Target || t.Paused || t.Cancelled || t.Revoked || t.Pending || t.Phase != "AwaitingMerge" {
		return "", false
	}
	accepted, _ := s.snapshot(m.Project)
	cfg, err := config.Load(home, m.Project)
	if err != nil || cfg.Merge.Mode != "confirm" || !accepted.cfg.SamePolicy(cfg) {
		return "", false
	}
	if m.Unique {
		rows, err := store.ReadStatus(ctx, home, true, m.Issue)
		if err != nil || len(rows) != 1 || rows[0].ID != m.Task || rows[0].Version != version {
			return "", false
		}
	}
	return "squash", true
}
