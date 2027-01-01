//go:build unix

package agent

import (
	"errors"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

type processTree int

func startOwnedTree(cmd *exec.Cmd) (processTree, string, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 0, "", err
	}
	return processTree(cmd.Process.Pid), runtime.GOOS + ":" + strconv.Itoa(cmd.Process.Pid), nil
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

// TreeEmpty probes the entire recorded group without signalling its members.
// A reused group ID can only delay recovery. A missing leader proves nothing.
func TreeEmpty(key string) bool {
	id, ok := strings.CutPrefix(key, runtime.GOOS+":")
	n, err := strconv.ParseInt(id, 10, 32)
	if !ok || err != nil || n <= 1 {
		return false
	}
	empty, err := processTree(n).empty()
	return err == nil && empty
}
