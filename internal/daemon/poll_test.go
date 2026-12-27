package daemon

import (
	"slices"
	"testing"
)

func TestTargetBranch(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"ordinary issue", "main"}, {"Title\r\nTarget branch: release/1.2\r\nbody", "release/1.2"},
		{"target branch: bad..target", ""}, {"Target branch: ", ""}, {"Target branch: -u", ""}, {"Target branch: a\nTarget branch: b", ""}, {"Target branch: a;run", ""},
	} {
		got, err := targetBranch(tc.body, "main")
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Fatalf("%q -> %q %v", tc.body, got, err)
		}
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("HOST_SECRET", "private")
	t.Setenv("GITHUB_TOKEN", "personal")
	env := environment(map[string]string{"LOCAL_OPTION": "test"})
	if slices.Contains(env, "HOST_SECRET=private") || slices.Contains(env, "GITHUB_TOKEN=personal") || !slices.Contains(env, "LOCAL_OPTION=test") {
		t.Fatal("unexpected environment")
	}
}
