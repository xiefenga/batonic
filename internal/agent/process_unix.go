//go:build unix

package agent

import (
	"errors"
	"os/exec"
	"syscall"
)

type processTree int

func startTree(cmd *exec.Cmd) (processTree, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	return processTree(cmd.Process.Pid), nil
}

func (t processTree) kill() error {
	err := syscall.Kill(-int(t), syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (t processTree) empty() (bool, error) {
	err := syscall.Kill(-int(t), 0)
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	return false, err
}

func (t processTree) release() {}
