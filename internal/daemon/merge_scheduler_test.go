package daemon

import (
	"errors"
	"testing"

	"github.com/xiefenga/batonic/internal/platform"

	"github.com/xiefenga/batonic/internal/store"
)

func TestMergeTargetReservation(t *testing.T) {
	s := newScheduler(1)
	s.active = s.limit
	p := project{ID: 1, Host: "github.com", RepositoryID: 42}
	release, ok := s.tryMergeTarget(p, "main")
	if !ok {
		t.Fatal("agent capacity prevented reservation")
	}
	for _, tc := range []struct {
		host   string
		repo   int64
		branch string
		want   bool
	}{
		{"GitHub.com", 42, "main", false},
		{"github.com", 43, "main", true},
		{"gitlab.com", 42, "main", true},
		{"github.com", 42, "Main", true},
		{"github.com", 42, "", false},
		{"", 42, "main", false},
		{"github.com", 0, "main", false},
	} {
		other := project{ID: 2, Host: tc.host, RepositoryID: tc.repo}
		done, got := s.tryMergeTarget(other, tc.branch)
		if got != tc.want {
			t.Fatalf("%+v: reserved=%v", tc, got)
		}
		if got {
			done()
		}
	}
	release()
	done, ok := s.tryMergeTarget(p, "main")
	if !ok {
		t.Fatal("next poll could not reserve target")
	}
	done()
	if s.active != 1 || len(s.mergeTargets) != 0 {
		t.Fatal("reservation leaked or changed agent capacity")
	}
}

func TestLocalMergeOrder(t *testing.T) {
	p := project{ID: 1}
	task := func(n int64) store.Task {
		return store.Task{ProjectID: p.ID, Target: "main", Issue: n - 1, PullRequest: n, Version: 1}
	}
	batch := []store.Task{task(181), task(166), task(177)}
	got, err := localMergeOrder(p, "main", batch)
	if err != nil || len(got) != 3 || got[0].PullRequest != 166 || got[1].PullRequest != 177 || got[2].PullRequest != 181 || batch[0].PullRequest != 181 {
		t.Fatalf("order %v: %v", got, err)
	}
	for _, extra := range []store.Task{
		task(166),
		{ProjectID: 1, Target: "main", Issue: 165, PullRequest: 190, Version: 2},
		{ProjectID: 1, Target: "main", Issue: 190, PullRequest: 166},
		{ProjectID: 1, Target: "release", Issue: 190, PullRequest: 191},
		{ProjectID: 2, Target: "main", Issue: 190, PullRequest: 191},
	} {
		if _, err := localMergeOrder(p, "main", append(batch, extra)); !errors.Is(err, store.ErrStale) {
			t.Fatalf("accepted %+v: %v", extra, err)
		}
	}
	batch[0].Paused, batch[1].Cancelled, batch[2].Revoked = true, true, true
	if got, err := localMergeOrder(p, "main", batch); err != nil || len(got) != 0 {
		t.Fatalf("controlled tasks %v: %v", got, err)
	}
}

func TestConcurrentMergePolls(t *testing.T) {
	s := newScheduler(1)
	p := project{Host: "github.com", RepositoryID: 42}
	const polls = 16
	start := make(chan struct{})
	results := make(chan func(), polls)
	for range polls {
		go func() {
			<-start
			release, _ := s.tryMergeTarget(p, "main")
			results <- release
		}()
	}
	close(start)
	// Hold every successful reservation until all competing polls return.
	winners := 0
	for range polls {
		if release := receive(t, results); release != nil {
			defer release()
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent polls admitted %d times", winners)
	}
}

func TestLocalMergeRechecksDependencies(t *testing.T) {
	source := &dependencySource{
		offlineSource: &offlineSource{issue: platform.Issue{Number: 42, ID: 100}},
		links:         map[int64][]int64{42: {43}},
	}
	d := dispatcher{p: project{ID: 1}, source: independentSource{source}}
	batch := []store.Task{
		{ProjectID: 1, Target: "main", Issue: 42, PullRequest: 166},
		{ProjectID: 1, Target: "main", Issue: 43, PullRequest: 177},
	}
	check := func(want int64) {
		t.Helper()
		got, err := d.nextLocalMerge(t.Context(), "main", batch)
		if err != nil || got == nil || got.Issue != want {
			t.Fatalf("want #%d, got %v, %v", want, got, err)
		}
	}
	check(43)
	source.changes = map[int64][]platform.ClosingChange{43: {{Number: 177, Target: "release", Merged: true}}}
	check(43)
	source.changes[43][0].Target = "main"
	batch = batch[:1]
	check(42)
	source.failure = errors.New("dependency read failed")
	if got, err := d.nextLocalMerge(t.Context(), "main", batch); got != nil || !errors.Is(err, source.failure) {
		t.Fatal(got, err)
	}
	source.failure = nil
	source.revoked = true
	if got, err := d.nextLocalMerge(t.Context(), "main", batch); got != nil || err != nil {
		t.Fatal(got, err)
	}
}
