package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestPollArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"path", "--issue", "0"}, {"path", "--issue", "-1"}, {"path", "--bad"}, {"path", "other"}} {
		var out, diag bytes.Buffer
		if Execute(t.Context(), append([]string{"project", "poll"}, args...), "test", &out, &diag) == nil || diag.Len() == 0 || out.Len() != 0 {
			t.Fatal(args)
		}
	}
	var out, diag bytes.Buffer
	if err := Execute(t.Context(), []string{"project", "poll", "--help"}, "test", &out, &diag); err != nil || !strings.Contains(out.String(), "--issue") {
		t.Fatal(err)
	}
}
