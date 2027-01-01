package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

func TestConfirmMergePolicy(t *testing.T) {
	home := t.TempDir()
	s := newScheduler(1)
	m := ipc.MergeTarget{Project: 1, Task: 3, Issue: 42, Version: 5, Change: 7, Head: "abc", Target: "main"}
	task := store.Task{ID: 3, Issue: 42, ProjectID: 1, Version: 5, Phase: "AwaitingMerge", PullRequest: 7, HeadSHA: "abc", Target: "main"}
	load := func() {
		cfg, err := config.Load(home, m.Project)
		if err != nil {
			t.Fatal(err)
		}
		s.settings = map[int64]projectSettings{m.Project: {cfg: cfg}}
	}
	write := func(mode string) {
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("merge: {mode: "+mode+"}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(reserved, want bool) {
		t.Helper()
		method, ok := s.confirmMerge(t.Context(), home, m, task, reserved)
		if ok != want || ok && method != "squash" {
			t.Fatalf("reserved %v, want %v, got %v %q", reserved, want, ok, method)
		}
	}
	load()
	check(false, false)
	write("confirm")
	check(false, false)
	load()
	check(false, true)
	check(true, false)
	task.Version++
	check(false, false)
	check(true, true)
	task.Target = "other"
	check(true, false)
	task.Target = m.Target
	task.Paused = true
	check(true, false)
	task.Paused = false
	write("manual")
	check(true, false)
}
