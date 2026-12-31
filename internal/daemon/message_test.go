package daemon

import (
	"context"
	"crypto/rand"
	"strings"
	"sync"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

type messagePeer struct {
	coder
	receive func(string)
}

func (p messagePeer) Prompt(_ context.Context, text string) (agent.Turn, error) {
	p.receive(text)
	return agent.Turn{StopReason: "end_turn"}, nil
}

func TestLiveTaskMessage(t *testing.T) {
	for _, role := range []string{"Coder", "Reviewer"} {
		t.Run(role, func(t *testing.T) {
			ctx := t.Context()
			d := offlineProject(t)
			d.activities = new(sync.Map)
			if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
				t.Fatal(err)
			}
			must := func(task store.Task, err error) store.Task {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			task, _, err := d.claimTask(ctx, 42)
			if err != nil {
				t.Fatal(err)
			}
			task = must(d.db.Begin(ctx, task, "codex", t.TempDir(), strings.Repeat("a", 40), "main"))
			if role == "Reviewer" {
				task = must(d.db.SaveSession(ctx, task, "code", nil))
				task = must(d.db.StartTurn(ctx, task))
				task = must(d.db.Finish(ctx, task, store.Outcome{PullRequest: 7, Branch: "topic", HeadSHA: strings.Repeat("b", 40)}))
				task = must(d.db.BeginRun(ctx, task, "review", "codex", t.TempDir()))
			}
			task = must(d.db.SaveSession(ctx, task, "session", nil))
			id := rand.Text()
			const body = "private evidence on PR #7"
			calls := 0
			peer := messagePeer{receive: func(text string) {
				calls++
				target, err := store.ReadRecipient(ctx, d.home, d.p.Path, 42)
				if err != nil || target.Role != role || target != task.Recipient() {
					t.Fatal(target, err)
				}
				entry, ok := d.activities.Load(target.Activity)
				if !ok {
					t.Fatal("missing active prompt")
				}
				queue := entry.(livePrompt).queue
				if calls == 1 {
					if strings.Contains(text, body) {
						t.Fatal("injected into first prompt")
					}
					wrong := target
					wrong.Role = "other"
					if queue(ctx, wrong, id, body) == nil {
						t.Fatal("wrong role")
					}
					wrong = target
					wrong.Revision = strings.Repeat("c", 40)
					if queue(ctx, wrong, id, body) == nil {
						t.Fatal("wrong head")
					}
					if err := queue(ctx, target, id, body); err != nil {
						t.Fatal(err)
					}
					if queue(ctx, target, id, body) == nil || queue(ctx, target, rand.Text(), body) == nil {
						t.Fatal("duplicate")
					}
				} else if strings.Count(text, body) != 1 || queue(ctx, target, rand.Text(), body) == nil {
					t.Fatal("continuation or limit")
				}
			}}
			guard := turnGuard{coder: peer, d: d, run: task}
			for _, want := range []string{"queued", "delivered"} {
				task = must(d.db.StartTurn(ctx, task))
				if _, err := guard.Prompt(ctx, "ordinary prompt"); err != nil {
					t.Fatal(err)
				}
				entry, ok := d.activities.Load(task.ActivityID())
				if !ok || entry.(livePrompt).sample() != verifying || entry.(livePrompt).queue(ctx, task.Recipient(), rand.Text(), body) == nil {
					t.Fatal("verification must stay visible and reject messages")
				}
				d.waitForTurn(ctx, task)
				entry, ok = d.activities.Load(task.ActivityID())
				if !ok || entry.(livePrompt).sample() != waiting || entry.(livePrompt).queue != nil {
					t.Fatal("waiting must not expose a queue")
				}
				state, err := store.MessageStatus(ctx, d.home, d.p.Path, 42, id)
				if err != nil || state != want {
					t.Fatal(state, err)
				}
			}
			if calls != 2 || task.RepairRounds != 0 {
				t.Fatal("unexpected work")
			}
		})
	}
}

func TestMessageAfterMissingVerdict(t *testing.T) {
	d, r := reviewFixture(t)
	d.activities = new(sync.Map)
	calls := 0
	d.follow = func(ctx context.Context, run store.Task, purpose, path string) (coder, error) {
		if purpose != "review" {
			t.Fatal("unexpected repair")
		}
		peer := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: d.cfg.Review.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-A"}}
		wrapped := messagePeer{coder: peer, receive: func(text string) {
			calls++
			const evidence = "Check the host verification comment"
			switch calls {
			case 1:
				current, err := d.db.Task(ctx, run.ProjectID, run.Issue)
				if err != nil {
					t.Fatal(err)
				}
				entry, ok := d.activities.Load(current.ActivityID())
				if !ok {
					t.Fatal("inactive")
				}
				if err := entry.(livePrompt).queue(ctx, current.Recipient(), rand.Text(), evidence); err != nil {
					t.Fatal(err)
				}
			// No verdict. Only the normal observation loop can authorize another turn.
			case 2:
				if !strings.Contains(text, evidence) || r.revision.Verdict != "" {
					t.Fatal("lost context or fabricated verdict")
				}
				r.revision.Verdict = "APPROVED"
			default:
				t.Fatal("extra continuation")
			}
		}}
		return &turnGuard{coder: wrapped, d: d, run: run}, nil
	}
	reviewPass(t, d, "Reviewing")
	if calls != 2 {
		t.Fatal(calls)
	}
}
