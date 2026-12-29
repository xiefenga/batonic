package agent

import (
	"errors"
	"os/exec"
)

// ErrFetchNotStarted certifies that no fetch process was created.
var ErrFetchNotStarted = errors.New("fetch process not started")

// RunFetch runs a baseline fetch in its own process group or Windows job.
// A nonzero exit alone cannot distinguish a completed fetch from a killed
// Windows helper. Only report an ordinary failure after observing an empty tree.
func RunFetch(cmd *exec.Cmd) error {
	tree, err := startTree(cmd)
	if err != nil {
		if cmd.Process == nil {
			return errors.Join(ErrFetchNotStarted, err)
		}
		return ErrTerminationUnconfirmed
	}
	defer tree.release()
	waitErr := cmd.Wait()
	// A successful Git process can exit just before its helpers are reaped.
	// Require positive proof of an empty group before permitting launch.
	if waitErr == nil {
		if tree.waitEmpty() {
			return nil
		}
		_ = tree.kill()
		return ErrTerminationUnconfirmed
	}
	empty, err := tree.empty()
	if err != nil || !empty {
		_ = tree.kill()
		return ErrTerminationUnconfirmed
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		return ErrTerminationUnconfirmed
	}
	return errors.New("baseline fetch failed")
}
