package config

import "testing"

func TestAutoMergePolicy(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	write(t, ".", ".batonic", "merge: {mode: auto, method: rebase}")
	check := func(project int64, mode, method string) Settings {
		t.Helper()
		cfg, err := Load(home, project)
		if err != nil || cfg.Merge.Mode != mode || cfg.Merge.Method != method {
			t.Fatal(cfg.Merge, err)
		}
		return cfg
	}
	check(1, "manual", "squash")
	write(t, home, "", "merge: {mode: auto, method: merge}")
	global := check(1, "auto", "merge")
	write(t, home, "projects/1", "merge: {method: squash}")
	local := check(1, "auto", "squash")
	if global.SamePolicy(local) || global.Current(home, 1) {
		t.Fatal("method change retained old policy")
	}
	write(t, home, "projects/1", "merge: {mode: manual}")
	check(1, "manual", "merge")
	check(2, "auto", "merge")
	for _, path := range []string{"projects/1", ""} {
		write(t, home, path, "merge: {method: unknown}")
		if _, err := Load(home, 1); err == nil {
			t.Fatal("invalid method accepted")
		}
		write(t, home, path, "merge: {mode: confirm}")
	}
}
