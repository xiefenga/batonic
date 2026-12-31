package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
	"github.com/xiefenga/batonic/internal/workspace"
)

// The fixed-width coding_issues column used to hold a hex hash of the
// entire issue. Tag new bindings so a legacy block cannot be mistaken for
// a confirmed revocation under the identity-only policy.
func issueDigest(i platform.Issue) string {
	return fmt.Sprintf("id:%030d/%030d", i.ID, i.Number)
}

func legacyDigest(i platform.Issue) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d/%d/%q/%q", i.ID, i.Number, i.Title, i.Body)))
}

func codingFailure(err error) string {
	switch {
	case err == nil, errors.Is(err, platform.ErrTriggerRevoked):
		return "authorization"
	case errors.Is(err, platform.ErrTargetChanged), errors.Is(err, platform.ErrBranchMissing):
		return "base_changed"
	default:
		return failureReason(err)
	}
}

// Check the same issue and selected branch on each side of an initial turn.
// The tip checkpoint survives restarts without changing the run reservation.
func (d dispatcher) publication(ctx context.Context, t store.Task, expected *platform.Issue) (string, error) {
	return d.publicationAt(ctx, t, expected, "")
}

// A fetch reservation must still match the exact tip whose links and ancestry
// were checked. Never checkpoint a subsequent advance on its behalf.
func (d dispatcher) publicationAt(ctx context.Context, t store.Task, expected *platform.Issue, pinned string) (string, error) {
	now, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil {
		return "", err
	}
	if now.Incomplete || now.ID <= 0 || now.Number != t.Issue {
		return "", platform.ErrTransient
	}
	if !now.Eligible || t.CoderID != d.p.CoderID {
		return "", platform.ErrTriggerRevoked
	}
	if expected != nil && now.ID != expected.ID || t.IssueDigest != "" && t.IssueDigest != issueDigest(now) && t.IssueDigest != legacyDigest(now) {
		return "", platform.ErrTriggerRevoked
	}
	if expected != nil && now.Title != expected.Title {
		_ = d.db.SaveTitle(ctx, t.ProjectID, t.Issue, now.Title)
	}
	target, err := d.codingTarget(ctx, now)
	if errors.Is(err, errTarget) || err == nil && target != t.Target {
		return "", platform.ErrTargetChanged
	}
	if err != nil {
		return "", err
	}
	// Prompts reference the live issue by number. Re-plan stale inputs
	// before launch without treating issue prose as executable settings.
	if expected != nil && t.Turns == 0 && (now.Title != expected.Title || now.Body != expected.Body || now.BlockedBy != expected.BlockedBy || !now.UpdatedAt.Equal(expected.UpdatedAt)) {
		// Turns counts only this reservation. A resume_coding run
		// continues a prompted writer, even before its first local turn.
		run, err := d.db.Recovery(ctx, t)
		if err != nil {
			return "", err
		}
		if run.Purpose != "resume_coding" {
			if reason, err := d.dependencyWait(ctx, now, target); err != nil {
				return "", err
			} else if reason != "" {
				return "", dependencyHold(reason)
			}
		}
	}
	previous, err := d.db.GitHubTarget(ctx, t)
	if err != nil {
		return "", err
	}
	tip, err := d.source.BranchSHA(ctx, d.p.Repository, target)
	if err != nil {
		return "", err
	}
	if pinned != "" && tip != pinned {
		return "", platform.ErrTargetChanged
	}
	if tip != previous {
		switch {
		case d.lab != nil && d.lab.Reader != nil:
			err = d.lab.VerifyAdvance(ctx, previous, tip)
		case d.remote != nil:
			err = d.remote.VerifyTarget(ctx, d.p.Repository, t.BaselineSHA, previous, t.BaselineSHA, tip)
		default:
			return "", store.ErrStale
		}
		if err != nil {
			return "", err
		}
		if err = d.db.AdvanceGitHubTarget(ctx, t, previous, tip); err != nil {
			return "", err
		}
	}
	current, err := d.db.GitHubTarget(ctx, t)
	if err != nil || current != tip || tip == "" {
		return "", store.ErrStale
	}
	return tip, nil
}

// A resumed writer may merge the new target, but must retain the unpublished
// commit on its original branch. A reset or branch switch invalidates the turn.
func (d dispatcher) validContinuation(ctx context.Context, t store.Task, rev workspace.Revision) bool {
	if t.HeadSHA == "" {
		return true
	}
	return rev.Branch == t.Branch && (rev.SHA == t.HeadSHA || t.Turns > 0 && d.tree(t.Issue).Advances(ctx, t.HeadSHA, rev.SHA))
}

func (d dispatcher) resumePublication(ctx context.Context, t store.Task, r Resume) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Execution.Timeout)
	defer cancel()
	if t.Reason == "authorization" || t.Phase != "Blocked" || t.RunID != r.Run || t.Version != r.Version || t.PullRequest != 0 || t.Paused || t.Cancelled || !d.compatible(ctx, t) {
		return Result{}, store.ErrStale
	}
	run, err := d.db.Recovery(ctx, t)
	if err != nil || !run.Exited || !d.exactRun(ctx, t, run) {
		return Result{}, store.ErrStale
	}
	rev, ok := d.inspectRun(ctx, t, run)
	if !ok || rev.Branch != r.Branch || rev.SHA != r.SHA {
		return Result{}, store.ErrStale
	}
	i, err := d.source.RecheckIssue(ctx, d.p.Repository, t.Issue, d.labels())
	if err != nil || !i.Eligible || i.Number != t.Issue || i.ID <= 0 {
		return Result{}, store.ErrStale
	}
	pr, err := d.source.RecoverPullRequest(ctx, d.p.Repository, t.Issue, t.Target, rev.Branch, rev.SHA)
	if err != nil {
		return Result{}, store.ErrStale
	}
	remote, err := d.source.BranchSHA(ctx, d.p.Repository, rev.Branch)
	if err == nil || pr != nil {
		if e := d.db.RecordPublicationEffect(ctx, t); e != nil {
			return Result{}, e
		}
	}
	var number int64
	if pr != nil {
		if err != nil || remote != rev.SHA || pr.Number <= 0 || pr.HeadSHA != rev.SHA || pr.Branch != rev.Branch || pr.Target != t.Target {
			return Result{}, store.ErrStale
		}
		number = pr.Number
	} else if !errors.Is(err, platform.ErrBranchMissing) {
		return Result{}, store.ErrStale
	}
	tip, err := d.publication(ctx, t, &i)
	if err != nil {
		return Result{}, store.ErrStale
	}
	messages, err := d.codingPrompt(t.Issue, t.Target)
	if err != nil || !d.compatible(ctx, t) || !d.messageMatches(t, "coding", messages) {
		return Result{}, store.ErrStale
	}
	if after, ok := d.inspectRun(ctx, t, run); !ok || after != rev {
		return Result{}, store.ErrStale
	}
	active, err := d.db.RecoverPublication(ctx, t, rev.Branch, rev.SHA, issueDigest(i), tip, number)
	if err != nil || number > 0 {
		return result(active), err
	}
	d.cfg.Execution.MaxTurns = 1
	messages.Initial = messages.Continue
	out := d.code(ctx, i, &active, messages, savedReference(active, agent.Coder))
	return d.finishCoding(ctx, active, out)
}
