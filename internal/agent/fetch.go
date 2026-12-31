package agent

import (
	"errors"
	"os/exec"
	"strings"
	"time"
)

// ErrFetchNotStarted certifies that no fetch process was created.
var ErrFetchNotStarted = errors.New("fetch process not started")

// RunFetch runs a baseline fetch in its own process group or Windows job.
// A nonzero exit alone cannot distinguish a completed fetch from a killed
// Windows helper. Only report an ordinary failure after observing an empty tree.
func RunFetch(cmd *exec.Cmd) error {
	var diagnostic fetchDiagnostic
	cmd.Stderr = &diagnostic
	// An orphan can inherit stderr. Bound the pipe drain before checking the group.
	cmd.WaitDelay = time.Second
	tree, _, err := startOwnedTree(cmd)
	if err != nil {
		if cmd.Process == nil {
			return ErrFetchNotStarted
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
	return diagnostic.failure()
}

// FetchFailure identifies a failed fetch whose process tree has exited.
type FetchFailure struct{ category string }

func (f FetchFailure) Error() string { return "baseline fetch failed" }

// Category returns a fixed diagnostic code, never Git output.
func (f FetchFailure) Category() string { return f.category }

type fetchDiagnostic struct {
	data      []byte
	truncated bool
}

func (d *fetchDiagnostic) Write(p []byte) (int, error) {
	n := min(len(p), 8192-len(d.data))
	d.data = append(d.data, p[:n]...)
	d.truncated = d.truncated || n < len(p)
	return len(p), nil
}

func (d fetchDiagnostic) failure() FetchFailure {
	unknown := FetchFailure{"unknown"}
	if d.truncated {
		return unknown
	}
	category := ""
	for line := range strings.SplitSeq(strings.ToLower(string(d.data)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var code string
		switch {
		case strings.HasPrefix(line, "fatal: authentication failed"), strings.HasPrefix(line, "fatal: could not read username"), strings.HasPrefix(line, "fatal: could not read password"):
			code = "authentication"
		case strings.HasPrefix(line, "fatal: couldn't find remote ref"), strings.HasPrefix(line, "fatal: repository ") && strings.HasSuffix(line, " not found"):
			code = "missing"
		case strings.HasPrefix(line, "fatal: cannot lock ref"), strings.HasPrefix(line, "fatal: not a git repository"), strings.HasPrefix(line, "error: insufficient permission for adding an object"), strings.Contains(line, "no space left on device"):
			code = "local"
		case strings.HasPrefix(line, "fatal: unable to access "):
			_, detail, ok := strings.Cut(line, "': ")
			if !ok {
				return unknown
			}
			switch {
			case detail == "the requested url returned error: 401":
				code = "authentication"
			case detail == "the requested url returned error: 403":
				code = "permission"
			case detail == "the requested url returned error: 404":
				code = "missing"
			case detail == "the requested url returned error: 502", detail == "the requested url returned error: 503", detail == "the requested url returned error: 504",
				strings.HasPrefix(detail, "could not resolve host:"), strings.HasPrefix(detail, "operation timed out"), strings.HasPrefix(detail, "failed to connect to "), detail == "recv failure: connection reset by peer":
				code = "transport"
			default:
				return unknown
			}
		case strings.HasPrefix(line, "remote:"):
			// Remote text is untrusted and cannot authorize a retry.
			continue
		default:
			return unknown
		}
		if category != "" && category != code {
			return unknown
		}
		category = code
	}
	if category == "" {
		return unknown
	}
	return FetchFailure{category}
}
