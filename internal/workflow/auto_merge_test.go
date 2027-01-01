package workflow

import "testing"

func TestAutoMergeConsent(t *testing.T) {
	scope := AutoMergeScope{ProjectID: 1, TaskID: 2, PullRequest: 3, Target: "main", Method: "squash"}
	for _, tc := range []struct {
		mode           string
		inherit, optIn bool
	}{
		{"manual", false, true},
		{"confirm", false, true},
		{"auto", true, true},
		{"", false, false},
		{"unknown", false, false},
	} {
		t.Run("mode="+tc.mode, func(t *testing.T) {
			for _, choice := range []struct {
				override AutoMergeOverride
				want     bool
			}{
				{AutoMergeOverride{}, tc.inherit},
				{AutoMergeOverride{OptIn: &scope}, tc.optIn},
				{AutoMergeOverride{Off: true}, false},
				{AutoMergeOverride{Off: true, OptIn: &scope}, false},
			} {
				if got := choice.override.Consents(tc.mode, scope); got != choice.want {
					t.Fatalf("override %+v: got %t, want %t", choice.override, got, choice.want)
				}
			}
		})
	}
}

func TestAutoMergeScopeChange(t *testing.T) {
	scope := AutoMergeScope{ProjectID: 1, TaskID: 2, PullRequest: 3, Target: "main", Method: "squash"}
	override := AutoMergeOverride{OptIn: &scope}
	for name, change := range map[string]func(*AutoMergeScope){
		"project": func(s *AutoMergeScope) { s.ProjectID++ },
		"task":    func(s *AutoMergeScope) { s.TaskID++ },
		"change":  func(s *AutoMergeScope) { s.PullRequest++ },
		"target":  func(s *AutoMergeScope) { s.Target = "release" },
		"method":  func(s *AutoMergeScope) { s.Method = "merge" },
	} {
		current := scope
		change(&current)
		if override.Consents("auto", current) {
			t.Errorf("retained consent after %s changed", name)
		}
	}
	if (AutoMergeOverride{}).Consents("auto", AutoMergeScope{}) {
		t.Error("accepted incomplete scope")
	}
}

func TestAutoMergeMethods(t *testing.T) {
	for _, method := range []string{"squash", "merge", "rebase", "", "unknown"} {
		scope := AutoMergeScope{ProjectID: 1, TaskID: 2, PullRequest: 3, Target: "main", Method: method}
		want := method != "" && method != "unknown"
		for _, choice := range []AutoMergeOverride{{}, {OptIn: &scope}} {
			if got := choice.Consents("auto", scope); got != want {
				t.Fatalf("method %q, consent %t, want %t", method, got, want)
			}
		}
	}
}
