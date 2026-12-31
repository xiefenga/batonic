package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
)

func TestAutoMergeDashboard(t *testing.T) {
	for _, lab := range []bool{false, true} {
		u := controlSnapshot()
		u.data.Tasks = u.data.Tasks[:1]
		task := &u.data.Tasks[0]
		task.GitLab = lab
		if lab {
			task.Host = "https://gitlab.example"
			u.data.Projects[0].Host = task.Host
		}
		task.Target, task.HeadSHA = "release", strings.Repeat("b", 40)
		d := dashboard{theme: theme{ascii: true, reduced: true}}
		d.apply(u)
		d.frame(120, 35)
		d.key('a')
		if d.request == nil || d.request.target.Consent != "toggle" {
			t.Fatal("missing auto preview")
		}
		d.busy, d.preview, d.request = true, d.request, nil
		d.finishPreview(ipc.MergeResult{State: "ready", Ticket: "test", Method: "squash", Policy: "manual", Decision: "on", Checks: "Currently off"})
		frame := d.frame(120, 35)
		for _, want := range []string{"Task scope", "Target release", "Inherited mode manual", "future revisions", "squash"} {
			if !strings.Contains(frame, want) {
				t.Fatal(want, frame)
			}
		}
		d.key(27)
		if d.request != nil || d.confirm != nil {
			t.Fatal("escape submitted")
		}
	}
}

func TestAutoMergeTaskControls(t *testing.T) {
	cmd := taskCommand()
	var output strings.Builder
	cmd.SetOut(&output)
	if err := cmd.Help(); err != nil || !strings.Contains(output.String(), "auto-merge ISSUE [--off]") {
		t.Fatal(err, output.String())
	}
	u := controlSnapshot()
	task := u.data.Tasks[0]
	task.HeadSHA, task.Target = strings.Repeat("b", 40), "main"
	controls := taskControls(task, u.data.Projects, false)
	output.Reset()
	if err := showTask(cmd, task, u.data.Projects[0], controls, true, false, false); err != nil || !strings.Contains(output.String(), "Controls: open, auto-merge, ") {
		t.Fatal(err, output.String())
	}
}

type bufferedConsentScreen struct {
	testScreen
	height        int
	last          string
	checked, sent bool
}

func (s *bufferedConsentScreen) size() (int, int, error) { return 120, s.height, nil }

func (s *bufferedConsentScreen) pendingInput() (bool, error) {
	s.checked = strings.Contains(s.String(), s.last)
	return true, nil
}

func (s *bufferedConsentScreen) read(int) (rune, error) {
	if s.sent {
		return 'q', nil
	}
	if !strings.Contains(s.String(), s.last) {
		return 'j', nil
	}
	s.sent = true
	return 'y', nil
}

func TestBufferedConsent(t *testing.T) {
	for _, decision := range []string{"on", "off"} {
		t.Run(decision, func(t *testing.T) {
			u := controlSnapshot()
			u.data.Tasks = u.data.Tasks[:1]
			task := &u.data.Tasks[0]
			task.Target, task.HeadSHA = "release", strings.Repeat("b", 40)
			d := dashboard{theme: theme{ascii: true, reduced: true}}
			d.apply(u)
			d.frame(120, 35)
			d.key('a')
			if d.request == nil {
				t.Fatal("missing consent action")
			}
			d.busy, d.preview, d.request = true, d.request, nil
			d.finishPreview(ipc.MergeResult{State: "ready", Ticket: "test", Method: "squash", Policy: "manual", Decision: decision, Checks: "Current task policy off"})
			if d.confirm == nil {
				t.Fatal("missing confirmation")
			}
			cli := &confirmationScreen{testScreen: testScreen{key: 'y'}, buffered: true}
			if yes, err := askMerge(t.Context(), cli, d.confirm.prompt()); err != nil || yes || !cli.restored {
				t.Fatal(yes, err)
			}
			last := "checks and review."
			if decision == "off" {
				last = "Overrides inherited auto."
			}
			for _, height := range []int{10, 35} {
				screen := &bufferedConsentScreen{height: height, last: last}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				err := runDashboard(ctx, screen, d, func(context.Context) update { return u })
				cancel()
				if err != nil || !screen.checked || !screen.sent || !strings.Contains(screen.String(), "consent unchanged") || strings.Contains(screen.String(), "Submitting confirmed merge") {
					t.Fatal(height, err, screen.String())
				}
			}
		})
	}
}
