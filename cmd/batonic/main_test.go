package main

import (
	"bytes"
	"strings"
	"testing"
)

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
		{"start", 2, ""},
		{"version extra", 2, ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(strings.Fields(tc.input), &out, &errOut)
			if code != tc.code || out.String() != tc.want || (errOut.Len() > 0) != (code != 0) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
			}
		})
	}
}
