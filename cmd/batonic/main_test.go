package main

import (
	"bytes"
	"strings"
	"testing"
)

const help = `Batonic — local-first orchestration for coding agents

Usage:
  batonic help       Show this message
  batonic version    Print the build version

Early development. Workflow execution is not available yet.
`

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		input string
		code  int
		want  string
	}{
		{"", 0, help},
		{"help", 0, help},
		{"--help", 0, help},
		{"-h", 0, help},
		{"version", 0, "batonic " + version + "\n"},
		{"--version", 0, "batonic " + version + "\n"},
		{"__complete", 2, ""},
		{"__completeNoDesc", 2, ""},
		{"completion", 2, ""},
		{"help version", 2, ""},
		{"version --help", 2, ""},
		{"--help=false", 2, ""},
		{"-v", 2, ""},
		{"start", 2, ""},
		{"version extra", 2, ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(strings.Fields(tc.input), &out, &errOut)
			if tc.code != 0 {
				for _, field := range []string{"level=ERROR", "event=cli.invalid_arguments", "Run 'batonic help'"} {
					if !strings.Contains(errOut.String(), field) {
						t.Errorf("missing %q in %q", field, errOut.String())
					}
				}
			}
			if code != tc.code || out.String() != tc.want || (tc.code == 0 && errOut.Len() != 0) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
			}
		})
	}
}
