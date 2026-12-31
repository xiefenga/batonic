//go:build linux || darwin

package cli

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestGrantConfirmationBytes(t *testing.T) {
	for _, input := range []string{"\x1bY", "\x1by", "n", "y"} {
		u := controlSnapshot()
		task := &u.data.Tasks[0]
		task.CanGrant, task.Reason, task.PullRequest, task.RepairRounds = true, "repair_limit", 7, 3
		d := dashboard{}
		d.apply(u)
		d.frame(100, 25)
		d.key('g')
		frame := d.frame(100, 25)
		if d.confirm == nil || !strings.Contains(frame, "PR #7") || !strings.Contains(frame, "3 repairs used. Allow round 4 only.") {
			t.Fatal(frame)
		}
		in, out, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = out.WriteString(input); err != nil {
			t.Fatal(err)
		}
		k, err := (terminal{in: in}).readGrant(100)
		_ = in.Close()
		_ = out.Close()
		if err != nil || strings.HasPrefix(input, "\x1b") && k != 27 {
			t.Fatal(k, err)
		}
		d.key(k)
		if d.confirm != nil || (d.request != nil) != (input == "y") {
			t.Fatalf("%q: unexpected grant decision", input)
		}
	}
}

func TestGrantRefusesPipedConfirmation(t *testing.T) {
	cmd := taskCommand()
	cmd.SetArgs([]string{"grant-repair", "1.42.7.15", "--live"})
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatal(err)
	}
}
