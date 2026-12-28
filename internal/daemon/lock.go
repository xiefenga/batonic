package daemon

import (
	"os"
	"path/filepath"
)

// Acquire excludes other polling processes even with a different BATONIC_HOME.
// Close the returned handle after joining workers. Never unlink a live lock.
func Acquire() (*os.File, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(home, ".batonic.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
