package ipc

import (
	"context"
	"math/rand/v2"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPipePeerIdentity(t *testing.T) {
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
	foreign, err := windows.StringToSid("S-1-0-0")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*connection{client, server} {
		if !c.authenticate(ctx) {
			t.Fatal("account rejected")
		}
		c.sid = foreign
		if c.authenticate(ctx) {
			t.Fatal("wrong SID accepted")
		}
	}
}
