//go:build linux || darwin

package cli

import (
	"os"
	"testing"
)

func TestCancellationTerminalInput(t *testing.T) {
	for _, tc := range []struct {
		input string
		key   rune
	}{
		{"\x1by", 27},
		{"\x1b[y", 27},
		{"\x1b[A", up},
		{"\x1bOB", down},
		{"y", 'y'},
	} {
		t.Run(tc.input, func(t *testing.T) {
			in, out, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close(); _ = out.Close() }()
			d := dashboard{}
			d.apply(controlSnapshot())
			d.lines(80, 24)
			d.key('x')
			d.lines(80, 24)
			if !d.confirmReady {
				t.Fatal("cancellation prompt not ready")
			}
			if _, err := out.WriteString(tc.input); err != nil {
				t.Fatal(err)
			}
			key, err := (terminal{in: in}).read(100)
			d.key(key)
			if err != nil || key != tc.key || (d.request != nil) != (tc.input == "y") || (d.confirm != nil) != (key == up || key == down) {
				t.Fatalf("key %d, error %v, prompt %v, submitted %v", key, err, d.confirm != nil, d.request != nil)
			}
		})
	}
}
