package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xiefenga/batonic/internal/ipc"

	"github.com/xiefenga/batonic/internal/config"
)

func TestAutoMergeAuthorization(t *testing.T) {
	ctx := t.Context()
	d, _ := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	load := func() {
		cfg, err := config.Load(d.home, d.p.ID)
		if err != nil {
			t.Fatal(err)
		}
		s.settings = map[int64]projectSettings{task.ProjectID: {cfg: cfg, observations: &observationPolicy{expired: make(chan struct{})}}}
	}
	write := func(mode string) {
		if err := os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {mode: "+mode+"}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(gen int64, want bool) {
		t.Helper()
		method, ok := s.autoMergeAuthorized(ctx, d.db, d.home, task, gen)
		if ok != want || ok && method != "squash" {
			t.Fatal(gen, want, method, ok)
		}
	}
	load()
	check(0, false)
	write("auto")
	check(0, false)
	load()
	check(0, true)
	write("manual")
	check(0, false)
	load()
	if err = d.db.SetAutoMergeConsent(ctx, task, 0, "squash", true); err != nil {
		t.Fatal(err)
	}
	check(0, false)
	check(1, true)
	if err = d.db.SetAutoMergeConsent(ctx, task, 1, "", false); err != nil {
		t.Fatal(err)
	}
	check(1, false)
	write("auto")
	load()
	check(2, false)
	if err = d.db.SetAutoMergeConsent(ctx, task, 2, "squash", true); err != nil {
		t.Fatal(err)
	}
	check(3, true)
	if err = d.db.SetEnabled(ctx, d.p.Path, false); err != nil {
		t.Fatal(err)
	}
	check(3, false)
}

func TestAutoMergePreview(t *testing.T) {
	ctx := t.Context()
	d, _ := reviewFixture(t)
	task, err := d.db.Task(ctx, d.p.ID, 42)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
		t.Fatal(err)
	}
	s := newScheduler(1)
	cfg, err := config.Load(d.home, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.settings = map[int64]projectSettings{task.ProjectID: {cfg: cfg, observations: &observationPolicy{expired: make(chan struct{})}}}
	m := ipc.MergeTarget{Host: d.p.Host, Repository: d.p.Repository, Project: d.p.ID, Issue: 42, Task: task.ID, Version: task.Version, Head: task.HeadSHA, Change: task.PullRequest, Target: task.Target, Unique: true, Consent: "toggle"}
	preview := func(want string) ipc.MergeSubmit {
		t.Helper()
		r, submit := s.previewAutoMerge(ctx, d.db, d.home, m)
		if r.Decision != want || submit == nil {
			t.Fatal(r)
		}
		return submit
	}
	stale := preview("on")
	if got := preview("on")(ctx); got.State != "enabled" {
		t.Fatal(got)
	}
	if got := stale(ctx); got.State != "refused" {
		t.Fatal(got)
	}
	if got := preview("off")(ctx); got.State != "disabled" {
		t.Fatal(got)
	}
	pending := preview("on")
	if err = os.WriteFile(filepath.Join(d.home, "config.yaml"), []byte("merge: {method: rebase}"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := pending(ctx); got.State != "refused" {
		t.Fatal(got)
	}
}
