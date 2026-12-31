//go:build !windows

package daemon

import (
	"os"
	"testing"
)

func secureMessageHome(t *testing.T, home string) {
	t.Helper()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
}
