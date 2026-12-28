//go:build darwin || linux

package ipc

import (
	"context"
	"math/rand/v2"
	"os"
	"testing"
)

func TestSocketSafety(t *testing.T) {
	e := Isolated(rand.Uint64())
	dir := e.directory()
	path := dir + "/control.sock"
	ctx := t.Context()
	rejected := func() {
		t.Helper()
		if l, err := e.listen(ctx); err == nil {
			l.close()
			t.Fatal("unsafe endpoint replaced")
		}
		if _, err := e.Call(ctx, "status"); err == nil {
			t.Fatal("unsafe endpoint accepted")
		}
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	rejected()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	rejected()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	l, err := e.listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	} // crash leaves a stale socket
	l, err = e.listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	l.close()
	rejected()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if peerMatches(-1, os.Geteuid()) {
		t.Fatal("accepted unknown peer")
	}
}

func TestSocketPeerIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	e := Isolated(rand.Uint64())
	l, err := e.listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	client, err := e.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	server, err := l.accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	for _, c := range []*connection{client, server} {
		raw, err := c.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Control(func(fd uintptr) {
			if !peerMatches(int(fd), os.Geteuid()) || peerMatches(int(fd), os.Geteuid()+1) {
				t.Error("incorrect peer UID check")
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
}
