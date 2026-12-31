package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/xiefenga/batonic/internal/prompt"
	"github.com/xiefenga/batonic/internal/store"
)

// Only the digest leaves memory. Include both roles before the first run,
// even when the Reviewer has no session yet. Scheduling and retry budgets
// belong to the current pass. Credentials are checked independently.
func (d dispatcher) settingsDigest(versions map[string][32]byte) string {
	var binding any = d.registration
	if d.lab != nil {
		p := d.lab.project
		p.Version = "" // rotation does not select a different bot
		binding = p
	}
	data, err := json.Marshal([]any{"v1", d.p, binding, d.labels(), d.cfg.Workspace.Root,
		d.cfg.Coding, d.cfg.Agents[d.cfg.Coding.Agent],
		d.cfg.Review, d.cfg.Agents[d.cfg.Review.Agent], versions})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (d dispatcher) claimTask(ctx context.Context, number, issueID int64) (store.Task, bool, error) {
	versions, err := prompt.Versions(d.home, d.lab != nil)
	if err != nil {
		return store.Task{}, false, err
	}
	if !d.validPolicy(ctx, versions) {
		return store.Task{}, false, store.ErrStale
	}
	digest := d.settingsDigest(versions)
	var created bool
	task, err := d.observations.commit(func() (store.Task, error) {
		claimed, fresh, err := d.db.ClaimConfigured(ctx, d.p.ID, number, issueID, digest)
		created = fresh
		return claimed, err
	})
	return task, created, err
}

func (d dispatcher) validPolicy(ctx context.Context, versions map[string][32]byte) bool {
	return d.registered(ctx) && d.cfg.Current(d.home, d.p.ID) &&
		(d.policy == nil || d.policy(ctx, versions)) && (d.credentials == nil || d.credentials())
}

func (d dispatcher) compatible(ctx context.Context, t store.Task) bool {
	versions, err := prompt.Versions(d.home, d.lab != nil)
	if err != nil || !d.validPolicy(ctx, versions) {
		return false
	}
	if t.SettingsDigest == "" {
		return t.Pending && t.RunID == 0
	}
	return t.SettingsDigest == d.settingsDigest(versions)
}

// Verify the actual rendered source too, including a transient edit between
// checking the task and reading the template.
func (d dispatcher) messageMatches(t store.Task, purpose string, pair prompt.Coding) bool {
	versions, err := prompt.Versions(d.home, d.lab != nil)
	return err == nil && versions[purpose] == pair.Version && t.SettingsDigest == d.settingsDigest(versions)
}
