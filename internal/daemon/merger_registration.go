package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"

	"github.com/xiefenga/batonic/internal/credential"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/platform/github"
	"github.com/xiefenga/batonic/internal/store"
)

func mergerKey(id platform.MergeIdentity, b store.MergerBinding) credential.Merger {
	return credential.Merger{Host: id.Host, RepositoryID: id.RepositoryID, OwnerID: id.OwnerID, BotID: b.BotID, Generation: b.Generation}
}

// RegisterMerger verifies an additional identity without granting any task
// permission. It never modifies an agent binding or repository configuration.
func RegisterMerger(ctx context.Context, db *store.Store, path string, appID int64, secret []byte) error {
	var id platform.MergeIdentity
	var projectID int64
	b := store.MergerBinding{Generation: rand.Text()}
	if appID > 0 {
		p, err := db.Find(ctx, path)
		if err != nil || p.Identity.Local() || appID == p.Coder.AppID || appID == p.Reviewer.AppID {
			return platform.ErrCredential
		}
		app, err := github.LookupApp(ctx, p.OwnerID, appID, "Merger", secret)
		if err != nil {
			return platform.ErrCredential
		}
		verified, err := github.VerifyInstallation(ctx, app, secret, p.Repository)
		if err != nil || verified.RepositoryID != p.RepositoryID || verified.InstallationID == p.Coder.InstallationID || verified.InstallationID == p.Reviewer.InstallationID {
			return platform.ErrCredential
		}
		projectID = p.ID
		id = platform.MergeIdentity{Host: p.Host, Repository: p.Repository, RepositoryID: p.RepositoryID, OwnerID: p.OwnerID, CoderID: p.Coder.BotID, ReviewerID: p.Reviewer.BotID, MergerID: verified.BotID}
		b.BotID, b.AppID, b.InstallationID = verified.BotID, appID, verified.InstallationID
	} else {
		p, err := db.FindGitLab(ctx, path)
		if err != nil || p.Identity.Local() || appID != 0 {
			return platform.ErrCredential
		}
		secret = []byte(strings.TrimSpace(string(secret)))
		defer clear(secret)
		verified, err := p.VerifyMerger(ctx, string(secret))
		if err != nil || verified.OwnerID != p.OwnerID || verified.ProjectID != p.ProjectID {
			return platform.ErrCredential
		}
		projectID = p.ID
		id = platform.MergeIdentity{Host: p.Host, Repository: p.Repository, RepositoryID: p.ProjectID, OwnerID: p.OwnerID, CoderID: p.Coder.ID, ReviewerID: p.Reviewer.ID, MergerID: verified.Bot.ID}
		b.BotID = verified.Bot.ID
	}
	if !id.Valid() {
		return platform.ErrCredential
	}
	old, err := db.Merger(ctx, projectID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	key := mergerKey(id, b)
	if err := key.Set(secret); err != nil {
		return err
	}
	if err := db.BindMerger(ctx, projectID, id, b, old.Generation); err != nil {
		_ = key.Delete()
		return err
	}
	if old.Generation != "" {
		return mergerKey(id, old).Delete()
	}
	return nil
}
