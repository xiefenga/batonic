//go:build !windows

package store

import (
	"os"
	"path/filepath"
	"testing"
)

func secureMessageHome(t *testing.T, home string) {
	t.Helper()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateStoragePermissions(t *testing.T) {
	for _, name := range []string{"", "batonic.db", "batonic.db-wal", "batonic.db-shm", "batonic.db-journal"} {
		home := t.TempDir()
		secureMessageHome(t, home)
		for _, file := range []string{"batonic.db", name} {
			if file != "" {
				if err := os.WriteFile(filepath.Join(home, file), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if !privateStorage(home) {
			t.Fatal(name)
		}
		if err := os.Chmod(filepath.Join(home, name), 0744); err != nil {
			t.Fatal(err)
		}
		if privateStorage(home) {
			t.Fatal("accepted public object", name)
		}
	}
}
