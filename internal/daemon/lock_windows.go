package daemon

import (
	"io"

	"golang.org/x/sys/windows"
)

type mutexHandle windows.Handle

func (h mutexHandle) Close() error { return windows.CloseHandle(windows.Handle(h)) }

func acquireLock() (io.Closer, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return nil, windows.ERROR_INVALID_SID
	}
	// Global spans login sessions. Use the object's lifetime for exclusion
	// so no goroutine needs to own a mutex on a particular Windows thread.
	name, err := windows.UTF16PtrFromString(`Global\Batonic-Poll-` + sid)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil {
		// ERROR_ALREADY_EXISTS also returns an open handle.
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		return nil, err
	}
	return mutexHandle(h), nil
}
