package cli

import (
	"bytes"
	"testing"
)

func TestIndependentCommands(t *testing.T) {
	var first, second, diagnostics bytes.Buffer
	a := newRoot("v1", &first, &diagnostics)
	b := newRoot("v2", &second, &diagnostics)
	a.SetArgs([]string{"--version"})
	b.SetArgs([]string{})
	if err := a.Execute(); err != nil {
		t.Fatal(err)
	}
	if err := b.Execute(); err != nil {
		t.Fatal(err)
	}
	if first.String() != "batonic v1\n" || second.String() != help+"\nVersion: v2\n" || diagnostics.Len() != 0 {
		t.Fatalf("first=%q second=%q stderr=%q", first.String(), second.String(), diagnostics.String())
	}
}

func TestBuildVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		t.Run(arg, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if err := Execute(t.Context(), []string{arg}, "v1.2.3", &out, &errOut); err != nil {
				t.Fatal(err)
			}
			if out.String() != "batonic v1.2.3\n" || errOut.Len() != 0 {
				t.Fatalf("stdout=%q stderr=%q", out.String(), errOut.String())
			}
		})
	}
}

func TestSnapshotHelp(t *testing.T) {
	const snapshot = "0.0.0-snapshot-0123456789ab"
	for _, arg := range []string{"help", "-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			var out, stderr bytes.Buffer
			if err := Execute(t.Context(), []string{arg}, snapshot, &out, &stderr); err != nil {
				t.Fatal(err)
			}
			if out.String() != help+"\nVersion: "+snapshot+"\n" || stderr.Len() != 0 {
				t.Fatalf("stdout=%q stderr=%q", out.String(), stderr.String())
			}
		})
	}
}
