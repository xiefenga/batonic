package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestMergerCommand(t *testing.T) {
	t.Setenv("BATONIC_HOME", t.TempDir())
	for _, args := range [][]string{{t.TempDir()}, {t.TempDir(), "--app-id", "3"}, {t.TempDir(), "--app-id", "-1"}} {
		cmd := mergerCommand()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetIn(strings.NewReader("never-print-this-secret"))
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(t.Context())
		if err == nil || strings.Contains(output.String()+err.Error(), "never-print-this-secret") {
			t.Fatal("accepted or disclosed an unregistered secret")
		}
	}
}
