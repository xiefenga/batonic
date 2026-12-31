package daemon

import (
	"context"
	"testing"

	"github.com/xiefenga/batonic/internal/config"
	"github.com/xiefenga/batonic/internal/platform"
	"github.com/xiefenga/batonic/internal/store"
)

type withdrawalMerger struct {
	*waitingMerger
	writesAttempted int
	scenario        string
	cancel          context.CancelFunc
}

func (m *withdrawalMerger) QueueResult(context.Context, int64, string) (platform.MergeReceipt, error) {
	return platform.MergeReceipt{ID: "7", Queued: true}, nil
}
func (m *withdrawalMerger) WithdrawQueue(_ context.Context, w platform.MergeWrite, id string, claim func() bool) bool {
	if w != m.want || id != "7" {
		m.t.Fatal(w, id)
	}
	if !claim() {
		return false
	}
	m.writesAttempted++
	if m.cancel != nil {
		m.cancel()
	}
	m.merged = m.scenario == "race"
	return m.scenario != "timeout"
}
func TestAutomaticWithdrawal(t *testing.T) {
	t.Run("GitHub", func(t *testing.T) { automaticWithdrawal(t, false) })
	t.Run("GitLab", func(t *testing.T) { automaticWithdrawal(t, true) })
}
func automaticWithdrawal(t *testing.T, lab bool) {
	for _, scenario := range []string{"repeat", "off", "disable", "pause", "policy", "timeout", "merged", "race", "revoked", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			d, owner := automaticFixture(t, lab)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err := d.db.Task(ctx, d.p.ID, 42)
			check(err)
			task, err = d.db.Transition(ctx, task, "AwaitingMerge", "", "")
			check(err)
			check(d.db.SetEnabled(ctx, d.p.Path, true))
			svc, writer := waitingServiceForOwner(t, d, owner)
			w := platform.MergeWrite{Identity: svc.Identity, Queue: true, Method: "squash", PullRequest: platform.PullRequest{Number: task.PullRequest, HeadSHA: task.HeadSHA, Branch: task.Branch, Target: task.Target}}
			writer.want = w
			writer.merged = scenario == "merged"
			var revision int64
			if scenario == "repeat" {
				check(d.db.SetAutoMergeConsent(ctx, task, 0, "squash", true))
				revision = 1
			}
			check(d.db.WaitForAutomaticMerge(ctx, task, w, task.BaselineSHA, "test", revision))
			rows, err := d.db.WaitingMerges(ctx, d.p.ID, task.Target)
			check(err)
			task, err = d.db.ReserveWaitingMerge(ctx, task, rows[0])
			check(err)
			m, err := d.db.MergeIntent(ctx, task.ID)
			check(err)
			check(d.db.ObserveMerge(ctx, m, platform.MergeReceipt{Queued: true, ID: "7"}))
			client := &withdrawalMerger{waitingMerger: writer, scenario: scenario}
			svc.reader = client
			svc.Writer = client
			svc.credentialCurrent = func(context.Context) bool { return scenario != "revoked" }
			open := func(_ context.Context, _ *store.Store, _ string, _ int64, auth MergeAuthorization) (MergeService, error) {
				if _, ok := auth(ctx, task); ok {
					t.Fatal("merge authority during withdrawal")
				}
				return svc, nil
			}
			switch scenario {
			case "repeat":
				check(d.db.SetAutoMergeConsent(ctx, task, revision, "squash", true))
				cfg, err := config.Load(d.home, d.p.ID)
				check(err)
				s := newScheduler(1)
				s.settings = map[int64]projectSettings{d.p.ID: {cfg: cfg, observations: &observationPolicy{expired: make(chan struct{})}}}
				check(s.checkWithdrawals(ctx, d, open))
				list, err := d.db.AutomaticReservations(ctx, d.p.Path)
				check(err)
				if len(list) != 1 || list[0].Withdraw || client.writesAttempted != 0 {
					t.Fatal(list, client.writesAttempted)
				}
				return
			case "disable":
				check(d.db.SetEnabled(ctx, d.p.Path, false))
			case "pause":
				_, err = d.db.SetControls(ctx, task, true, false)
				check(err)
			case "policy":
			default:
				check(d.db.SetAutoMergeConsent(ctx, task, 0, "", false))
			}
			list, err := d.db.AutomaticReservations(ctx, d.p.Path)
			check(err)
			if len(list) != 1 || list[0].Withdraw != (scenario != "policy") {
				t.Fatal(list)
			}
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			if scenario == "disconnect" {
				client.cancel = cancel
			}
			check(newScheduler(1).checkWithdrawals(request, d, open))
			check(newScheduler(1).checkWithdrawals(ctx, d, open))
			want, n := "withdrawn", 1
			switch scenario {
			case "merged":
				want, n = "already merged", 0
			case "race":
				want = "already merged"
			case "timeout":
				want = "withdrawal unconfirmed"
			case "revoked":
				want, n = "withdrawal unconfirmed", 0
			}
			status, err := store.ReadStatus(ctx, d.home, true, 42)
			check(err)
			if len(status) != 1 || status[0].MergeState != want || client.writesAttempted != n || len(writer.writes) != 0 {
				t.Fatal(status, client.writesAttempted)
			}
		})
	}
}
