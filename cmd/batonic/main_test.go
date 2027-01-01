package main

import (
	"bytes"
	"strings"
	"testing"
)

const help = `Batonic — local-first orchestration for coding agents

Usage:
  batonic help                       Show this message
  batonic version                    Print the build version
  batonic status [--once] [--all] [--issue N] Watch progress or print a snapshot
  batonic task auto-merge ISSUE [--off]  Change task consent for future revisions
  batonic task merge ISSUE           Preview and confirm one PR or MR
  batonic task message ISSUE TEXT    Queue private context for the next turn
  batonic task show|open|pause|resume|cancel|retry ISSUE [--project PATH]
  batonic project register <path>    Register a trusted GitHub checkout
  batonic project register-gitlab    Register a trusted GitLab checkout
  batonic daemon                     Poll enabled projects in the foreground
  batonic daemon status|projects|tasks|reload|stop   Inspect, reload or stop the live daemon
  batonic project enable <path>      Include a registered project in daemon polling
  batonic project disable <path>     Exclude a project from daemon polling
  batonic project poll <path>        Run one GitHub or GitLab foreground pass

Foreground polling only. Manual merging is the default.
`

func TestRun(t *testing.T) {
	wantHelp := help
	if version != "dev" {
		wantHelp += "\nVersion: " + version + "\n"
	}
	for _, tc := range []struct {
		input string
		code  int
		want  string
	}{
		{"", 0, wantHelp},
		{"help", 0, wantHelp},
		{"--help", 0, wantHelp},
		{"-h", 0, wantHelp},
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

func TestRegistrationEntryPoint(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"project", "register", "--help"}, 0, "--reviewer-app"},
		{[]string{"project", "register"}, 2, "trusted checkout"},
		{[]string{"project", "register", "--coder-app", "synthetic-secret"}, 2, "registration flags"},
	} {
		var out, stderr bytes.Buffer
		code := run(tc.args, &out, &stderr)
		answer, other := out.String(), stderr.String()
		if tc.code != 0 {
			answer, other = other, answer
		}
		if code != tc.code || other != "" || !strings.Contains(answer, tc.want) || strings.Contains(answer, "synthetic-secret") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
	}
}
