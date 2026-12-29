package agent

import (
	"errors"
	"os/exec"
)

// RunFetch runs a baseline fetch in its own process group or Windows job.
// A nonzero exit alone cannot distinguish a completed fetch from a killed
// Windows helper. Only report an ordinary failure after observing an empty tree.
func RunFetch(cmd *exec.Cmd) error {
	tree, err := startTree(cmd)
	if err != nil {
		return err
	}
	defer tree.release()
	waitErr := cmd.Wait()
	empty, err := tree.empty()
	if err != nil || !empty {
		_ = tree.kill()
		return ErrTerminationUnconfirmed
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		return ErrTerminationUnconfirmed
	}
	if waitErr != nil {
		return errors.New("baseline fetch failed")
	}
	return nil
}
