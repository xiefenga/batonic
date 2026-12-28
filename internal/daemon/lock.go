package daemon

import "io"

// Acquire excludes competing polling commands for this OS account, regardless
// of home or configuration overrides. Close the handle after joining workers.
func Acquire() (io.Closer, error) {
	return acquireLock()
}
