package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestMessageLifecycle(t *testing.T) {
	for _, scenario := range []string{"delivered", "uncertain", "pause", "cancel", "restart", "role", "head", "ended"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			home, path := t.TempDir(), t.TempDir()
			db := openStore(t, home)
			secureMessageHome(t, home)
			projectID, err := db.Register(ctx, project(path))
			if err != nil {
				t.Fatal(err)
			}
			if err = db.SetEnabled(ctx, path, true); err != nil {
				t.Fatal(err)
			}
			ok := mustTask(t)
			task := ok(db.Begin(ctx, claim(t, db, projectID, 42), "codex", t.TempDir(), baseline, "main"))
			task = ok(db.SaveSession(ctx, task, "private-session", nil))
			task = ok(db.StartTurn(ctx, task))
			r, err := MessageRecipient(ctx, home, path, 42)
			if err != nil || r.Role != "Coder" || r.Revision != baseline {
				t.Fatal(r, err)
			}
			selected := TaskStatus{ProjectID: r.Project, Issue: r.Issue, ID: r.Task, RunID: r.Run, Version: r.Version}
			if MessageAvailable(ctx, home, selected, 1) || !MessageAvailable(ctx, home, selected, 2) {
				t.Fatal("incorrect remaining turn check")
			}
			stale := selected
			stale.Version++
			if MessageAvailable(ctx, home, stale, 2) {
				t.Fatal("accepted changed version")
			}
			m := Instruction{strings.Repeat("1", 32), "private message do not log"}
			for _, change := range []func(*Recipient){func(r *Recipient) { r.Role = "Reviewer" }, func(r *Recipient) { r.Revision = head }, func(r *Recipient) { r.Version++ }, func(r *Recipient) { r.Binding = "" }} {
				wrong := r
				change(&wrong)
				if !errors.Is(db.QueueMessage(ctx, wrong, m), ErrStale) {
					t.Fatal("accepted stale recipient")
				}
			}
			if err = db.QueueMessage(ctx, r, m); err != nil {
				t.Fatal(err)
			}
			if MessageAvailable(ctx, home, selected, 2) {
				t.Fatal("occupied message slot advertised")
			}
			if !errors.Is(db.QueueMessage(ctx, r, m), ErrStale) {
				t.Fatal("duplicate queued")
			}
			check := func(want string) {
				t.Helper()
				state, err := MessageState(ctx, home, m.ID)
				if err != nil || state != want {
					t.Fatal(state, err, want)
				}
				var body []byte
				if err = db.db.QueryRowContext(ctx, "SELECT body FROM task_messages WHERE id=?", m.ID).Scan(&body); err != nil || bytes.Contains(body, []byte(m.Text)) || (len(body) > 0) != (want == "queued") {
					t.Fatal("incorrect retention", err)
				}
			}
			check("queued")
			switch scenario {
			case "delivered", "uncertain":
				next, got, err := db.ReserveTurn(ctx, task)
				if err != nil || got != m || next.Turns != 2 {
					t.Fatal("missing instruction", err)
				}
				check("uncertain")
				if _, _, err = db.ReserveTurn(ctx, task); !errors.Is(err, ErrStale) {
					t.Fatal("reservation replay")
				}
				if scenario == "delivered" {
					if err = db.Delivered(ctx, m.ID); err != nil {
						t.Fatal(err)
					}
				}
				if err = openStore(t, home).ExpireMessages(ctx); err != nil {
					t.Fatal(err)
				}
				check(scenario)
			case "pause", "cancel":
				stopped := ok(db.SetControls(ctx, task, scenario == "pause", scenario == "cancel"))
				if _, _, err = db.ReserveTurn(ctx, stopped); !errors.Is(err, ErrStale) {
					t.Fatal("delivered to stopped task")
				}
				if scenario == "pause" {
					check("queued")
					ok(db.SetControls(ctx, stopped, false, true))
				}
				check("expired")
			case "restart":
				other := openStore(t, home)
				if _, _, err = other.ReserveTurn(ctx, task); !errors.Is(err, ErrStale) {
					t.Fatal("new writer received old context")
				}
				if err = other.ExpireMessages(ctx); err != nil {
					t.Fatal(err)
				}
				check("expired")
			case "role", "head", "ended":
				switch scenario {
				case "role":
					_, err = db.db.ExecContext(ctx, "UPDATE runs SET role='Reviewer'")
				case "head":
					_, err = db.db.ExecContext(ctx, "UPDATE tasks SET head_sha=?", head)
				case "ended":
					ok(db.Finish(ctx, task, Outcome{Reason: "turn_limit"}))
				}
				if err != nil {
					t.Fatal(err)
				}
				check("expired")
			}
		})
	}
}

func TestMessageMigrationFromVersion17(t *testing.T) {
	for _, layout := range []string{"revision", "message-preview"} {
		t.Run(layout, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			db := openStore(t, home)
			task := claim(t, db, register(t, db), 42)
			setup := "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
			if layout == "message-preview" {
				setup = "DROP TRIGGER reset_revision_status; DROP TABLE revision_status;"
			}
			if _, err := db.db.ExecContext(ctx, setup+"DROP TABLE review_inputs; PRAGMA user_version=17;"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if rows, err := ReadStatus(ctx, home, true, 42); err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			db = openStore(t, home)
			checkTask(t, db, task)
			var count, version int
			if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('revision_status','task_messages')").Scan(&count); err != nil || count != 2 {
				t.Fatal(count, err)
			}
			if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
				t.Fatal(version, err)
			}
		})
	}
}
