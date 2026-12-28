package ipc

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type listener struct {
	h    windows.Handle
	name *uint16
	sid  *windows.SID
	sa   windows.SecurityAttributes
}

func (e Endpoint) pipeName() (*uint16, *windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	sid := user.User.Sid
	if sid.String() == "" {
		return nil, nil, windows.ERROR_INVALID_SID
	}
	name, err := windows.UTF16PtrFromString(`\\.\pipe\batonic-` + sid.String() + e.suffix)
	return name, sid, err
}

func (e Endpoint) listen(ctx context.Context) (*listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, sid, err := e.pipeName()
	if err != nil {
		return nil, err
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;;GA;;;" + sid.String() + ")")
	if err != nil {
		return nil, err
	}
	l := &listener{name: name, sid: sid, sa: windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}}
	l.h, err = l.create(windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (l *listener) create(flags uint32) (windows.Handle, error) {
	return windows.CreateNamedPipe(l.name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|flags,
		windows.PIPE_REJECT_REMOTE_CLIENTS, windows.PIPE_UNLIMITED_INSTANCES, maxResponse, 64, 0, &l.sa)
}

func (l *listener) close() { _ = windows.CloseHandle(l.h) }

func (l *listener) accept(ctx context.Context) (*connection, error) {
	for {
		h := l.h
		_, err := overlapped(ctx, h, func(o *windows.Overlapped) error { return windows.ConnectNamedPipe(h, o) })
		if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) && !errors.Is(err, windows.ERROR_NO_DATA) {
			return nil, err
		}
		// Reserve the next instance before releasing this one, so the name
		// never becomes available to a competing server between requests.
		next, createErr := l.create(0)
		if createErr != nil {
			return nil, createErr
		}
		l.h = next
		if errors.Is(err, windows.ERROR_NO_DATA) {
			_ = windows.CloseHandle(h)
			continue
		}
		return &connection{h: h, sid: l.sid}, nil
	}
}

type connection struct {
	h      windows.Handle
	sid    *windows.SID
	client bool
	ctx    context.Context
}

func (c *connection) Close() error { return windows.CloseHandle(c.h) }

func (c *connection) authenticate(ctx context.Context) bool {
	c.ctx = ctx
	var pid uint32
	if c.client {
		sd, err := windows.GetSecurityInfo(c.h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err != nil {
			return false
		}
		owner, _, err := sd.Owner()
		if err != nil || owner == nil || !owner.Equals(c.sid) || windows.GetNamedPipeServerProcessId(c.h, &pid) != nil {
			return false
		}
	} else if windows.GetNamedPipeClientProcessId(c.h, &pid) != nil {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	return err == nil && user.User.Sid.Equals(c.sid)
}

func (e Endpoint) dial(ctx context.Context) (*connection, error) {
	name, sid, err := e.pipeName()
	if err != nil {
		return nil, err
	}
	// Identification only, even when a foreign process squats on the name.
	var h windows.Handle
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		h, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, err
	}
	c := &connection{h: h, sid: sid, client: true}
	if !c.authenticate(ctx) {
		_ = c.Close()
		return nil, os.ErrPermission
	}
	return c, nil
}

// Wait for completion even after cancellation. Neither the OVERLAPPED nor
// its buffer or event can be released while the kernel still owns the I/O.
func overlapped(ctx context.Context, h windows.Handle, start func(*windows.Overlapped) error) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(event) }()
	o := &windows.Overlapped{HEvent: event}
	if err := start(o); err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, err
	}
	done := make(chan struct{})
	cancel := context.AfterFunc(ctx, func() { _ = windows.CancelIoEx(h, o); close(done) })
	var n uint32
	err = windows.GetOverlappedResult(h, o, &n, true)
	if !cancel() {
		<-done
	}
	return int(n), err
}

func (c *connection) Read(p []byte) (int, error) {
	n, err := overlapped(c.ctx, c.h, func(o *windows.Overlapped) error { return windows.ReadFile(c.h, p, new(uint32), o) })
	runtime.KeepAlive(p)
	return n, err
}

func (c *connection) Write(p []byte) (int, error) {
	n, err := overlapped(c.ctx, c.h, func(o *windows.Overlapped) error { return windows.WriteFile(c.h, p, new(uint32), o) })
	runtime.KeepAlive(p)
	return n, err
}
