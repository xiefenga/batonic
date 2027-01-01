package ipc

import (
	"context"
	"encoding/json"
	"testing"
)

func TestConsentTicketScope(t *testing.T) {
	ctx := t.Context()
	server := new(Server)
	var one, auto int
	server.SetMerge("home", func(context.Context, MergeTarget) (MergeResult, MergeSubmit) {
		return MergeResult{State: "ready", Method: "squash", Checks: "passed"}, func(context.Context) MergeResult { one++; return MergeResult{State: "queued"} }
	})
	server.SetAutoMerge(func(context.Context, MergeTarget) (MergeResult, MergeSubmit) {
		return MergeResult{State: "ready", Method: "squash", Checks: "off", Policy: "manual", Decision: "on"}, func(context.Context) MergeResult { auto++; return MergeResult{State: "enabled"} }
	})
	call := func(action, ticket, want string) string {
		t.Helper()
		target := MergeTarget{Project: 1, Task: 2, Version: 3, Issue: 4, Change: 5, Host: "github.com", Repository: "org/repo", Head: "abc", Target: "main", Consent: action}
		b, err := json.Marshal(mergeRequest{target, ticket})
		if err != nil {
			t.Fatal(err)
		}
		r := server.merge(ctx, append([]byte(mergePrefix("home")), b...))
		if r.State != want {
			t.Fatal(r)
		}
		return r.Ticket
	}
	call("on", call("", "", "ready"), "refused")
	call("", call("on", "", "ready"), "refused")
	call("off", call("on", "", "ready"), "refused")
	ticket := call("on", "", "ready")
	call("on", ticket, "enabled")
	call("on", ticket, "refused")
	if one != 0 || auto != 1 {
		t.Fatal(one, auto)
	}
}

func TestWithdrawalOutcomes(t *testing.T) {
	for _, state := range []string{"removed", "already-merged", "removal-unconfirmed"} {
		r := MergeResult{State: state}
		if !r.valid(false, "off") || !r.valid(false, "toggle") || r.valid(false, "on") || r.valid(false, "") || r.valid(true, "off") {
			t.Fatal(state)
		}
	}
}
