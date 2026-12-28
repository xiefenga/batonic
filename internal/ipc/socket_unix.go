//go:build linux || darwin

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func (e Endpoint) directory() string { return fmt.Sprintf("/tmp/batonic-%d%s", os.Geteuid(), e.suffix) }

func private(path string, kind os.FileMode) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || info.Mode().Type() != kind || info.Mode().Perm()&0077 != 0 || kind == os.ModeSocket && st.Nlink != 1 {
		return nil, os.ErrPermission
	}
	return info, nil
}

type listener struct {
	*net.UnixListener
	path string
	info os.FileInfo
}

func removeSocket(path string, original os.FileInfo) error {
	current, err := private(path, os.ModeSocket)
	if err != nil {
		return err
	}
	if !os.SameFile(current, original) {
		return os.ErrPermission
	}
	return os.Remove(path)
}

func (e Endpoint) listen(ctx context.Context) (*listener, error) {
	dir := e.directory()
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if _, err := private(dir, os.ModeDir); err != nil {
		return nil, err
	}
	path := dir + "/control.sock"
	if old, err := private(path, os.ModeSocket); err == nil {
		// Only ECONNREFUSED proves a stale socket under the account lock.
		probe, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		c, err := (&net.Dialer{}).DialContext(probe, "unix", path)
		if err == nil {
			_ = c.Close()
			return nil, os.ErrExist
		}
		if !errors.Is(err, unix.ECONNREFUSED) {
			return nil, err
		}
		if err := removeSocket(path, old); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0600); err != nil {
		_ = l.Close()
		return nil, err
	}
	info, err := private(path, os.ModeSocket)
	if err != nil {
		_ = l.Close()
		return nil, err
	}
	return &listener{l, path, info}, nil
}

func (l *listener) close() {
	_ = l.Close()
	if removeSocket(l.path, l.info) == nil {
		_ = os.Remove(filepath.Dir(l.path))
	}
}

func (l *listener) accept(ctx context.Context) (*connection, error) {
	cancel := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer cancel()
	c, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	return &connection{UnixConn: c}, nil
}

type connection struct {
	*net.UnixConn
	cancel func() bool
}

func (c *connection) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	return c.UnixConn.Close()
}

func (c *connection) authenticate(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	if !ok || c.SetDeadline(deadline) != nil {
		return false
	}
	c.cancel = context.AfterFunc(ctx, func() { _ = c.UnixConn.Close() })
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var trusted bool
	err = raw.Control(func(fd uintptr) { trusted = peerMatches(int(fd), os.Geteuid()) })
	return err == nil && trusted
}

func (e Endpoint) dial(ctx context.Context) (*connection, error) {
	dir := e.directory()
	if _, err := private(dir, os.ModeDir); err != nil {
		return nil, err
	}
	path := dir + "/control.sock"
	if _, err := private(path, os.ModeSocket); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	c := &connection{UnixConn: conn.(*net.UnixConn)}
	if !c.authenticate(ctx) {
		_ = c.Close()
		return nil, os.ErrPermission
	}
	return c, nil
}
