package store

import (
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
)

func TestInstructionLifecycle(t *testing.T) {
	for _, event := range []string{"pause", "cancel", "restart", "ambiguous", "head", "ended"} {
		t.Run(event, func(t *testing.T) {
			ctx, home, root := t.Context(), t.TempDir(), t.TempDir()
			s := openStore(t, home)
			projectID, err := s.Register(ctx, project(root))
			if err != nil {
				t.Fatal(err)
			}
			ok := mustTask(t)
			task := claim(t, s, projectID, 42)
			task = ok(s.Begin(ctx, task, "codex", t.TempDir(), baseline, "main"))
			task = ok(s.SaveSession(ctx, task, "session", nil))
			task = ok(s.StartTurn(ctx, task))
			id := rand.Text()
			const body = "operator-private"
			if err := s.QueueMessage(ctx, task.Recipient(), id, body); err != nil {
				t.Fatal(err)
			}
			dashboard, err := ReadDashboard(ctx, home, 42)
			if err != nil || strings.Contains(fmt.Sprint(dashboard), body) {
				t.Fatal("dashboard leaked instruction or failed")
			}
			want := "expired"
			switch event {
			case "pause", "cancel":
				task = ok(s.SetControls(ctx, task, event == "pause", event == "cancel"))
				if event == "pause" {
					want = "queued"
				}
			case "head":
				if _, err := s.db.ExecContext(ctx, "UPDATE tasks SET head_sha=? WHERE id=?", head, task.ID); err != nil {
					t.Fatal(err)
				}
			case "ended":
				task = ok(s.Finish(ctx, task, Outcome{Reason: "turn_limit"}))
			case "ambiguous", "restart":
				if event == "ambiguous" {
					task = ok(s.StartTurn(ctx, task))
					got, text, err := s.TakeMessage(ctx, task)
					if err != nil || got != id || text != body {
						t.Fatal("missing message", err)
					}
					if got, text, err = s.TakeMessage(ctx, task); err != nil || text != "" || got != "" {
						t.Fatal("repeated send")
					}
					want = "uncertain"
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s = openStore(t, home)
				if err := s.ExpireMessages(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, text, _ := s.TakeMessage(ctx, task); text != "" {
				t.Fatal("unsafe send")
			}
			state, err := MessageStatus(ctx, home, root, 42, id)
			if err != nil || state != want {
				t.Fatal(state, err)
			}
			var stored string
			if err := s.db.QueryRowContext(ctx, "SELECT body FROM instructions WHERE id=?", id).Scan(&stored); err != nil || (stored != "") != (want == "queued") {
				t.Fatal("retention", err)
			}
		})
	}
}
