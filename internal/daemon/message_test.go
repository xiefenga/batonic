package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/xiefenga/batonic/internal/agent"
	"github.com/xiefenga/batonic/internal/store"
)

type messagePeer struct {
	coder
	prompt func(context.Context, string) (agent.Turn, error)
}

func (p messagePeer) Prompt(ctx context.Context, text string) (agent.Turn, error) {
	return p.prompt(ctx, text)
}

func TestMessageContinuation(t *testing.T) {
	for _, scenario := range []string{"Coder", "Reviewer", "changed-head"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			var d dispatcher
			var turns int
			m := store.Instruction{ID: strings.Repeat("a", 32), Text: "Check the new host verification comment."}
			intercept := func(ctx context.Context, text string) {
				turns++
				task, err := d.db.Task(ctx, d.p.ID, 42)
				if err != nil || task.Turns != turns || task.RepairRounds != 0 {
					t.Fatal("wrong reservation", err)
				}
				if turns == 1 {
					if strings.Contains(text, m.Text) {
						t.Fatal("injected into running turn")
					}
					if err = d.db.QueueMessage(ctx, task.Recipient(), m); err != nil {
						t.Fatal(err)
					}
				} else if turns != 2 || strings.Count(text, m.Text) != 1 || !strings.Contains(text, "Never publish") {
					t.Fatal("missing or repeated context")
				}
			}
			if scenario == "Coder" {
				var c *offlineCoder
				d, c = acceptanceFixture(t, "main")
				start := d.start
				d.start = func(ctx context.Context, task store.Task) (coder, error) {
					peer, err := start(ctx, task)
					return messagePeer{peer, func(ctx context.Context, text string) (agent.Turn, error) {
						intercept(ctx, text)
						return peer.Prompt(ctx, text)
					}}, err
				}
				c.after = func(c *offlineCoder) {
					if turns == 2 {
						c.publish()
					}
				}
			} else {
				var r *offlineTracking
				d, r = reviewFixture(t)
				d.follow = func(_ context.Context, run store.Task, purpose, path string) (coder, error) {
					if purpose != "review" {
						t.Fatal("unexpected repair")
					}
					peer := &offlineFollowup{offlineTracking: r, run: run, ref: agent.Reference{Agent: run.Agent, Role: agent.Reviewer, Workspace: path, ID: "review-context"}}
					return messagePeer{peer, func(ctx context.Context, text string) (agent.Turn, error) {
						intercept(ctx, text)
						if scenario == "changed-head" {
							r.revision.HeadSHA = strings.Repeat("9", 40)
						}
						// No verdict, even after context has been delivered.
						return agent.Turn{StopReason: "end_turn"}, nil
					}}, nil
				}
			}
			secureMessageHome(t, d.home)
			if err := d.db.SetEnabled(ctx, d.p.Path, true); err != nil {
				t.Fatal(err)
			}
			want, expected := "delivered", 2
			if scenario == "Coder" {
				reviewPass(t, d, "Reviewing")
			} else {
				res := reviewPass(t, d, "Blocked")
				if scenario == "changed-head" {
					want, expected = "expired", 1
				} else if res.Reason != "review_missing" {
					t.Fatal(res)
				}
			}
			if state, err := store.MessageState(ctx, d.home, m.ID); err != nil || state != want || turns != expected {
				t.Fatal(state, err, turns)
			}
		})
	}
}
