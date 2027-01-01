package cli

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func isTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

func (t terminal) enter() (func() error, error) {
	in, out := windows.Handle(t.in.Fd()), windows.Handle(t.out.Fd())
	var i, o uint32
	if err := windows.GetConsoleMode(in, &i); err != nil {
		return nil, err
	}
	if err := windows.GetConsoleMode(out, &o); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(out, o|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.DISABLE_NEWLINE_AUTO_RETURN); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(in, i&^(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_PROCESSED_INPUT)); err != nil {
		return nil, errors.Join(err, windows.SetConsoleMode(out, o))
	}
	return func() error { return errors.Join(windows.SetConsoleMode(in, i), windows.SetConsoleMode(out, o)) }, nil
}

func (t terminal) size() (int, int, error) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(t.out.Fd()), &info); err != nil {
		return 0, 0, err
	}
	w := info.Window
	return int(w.Right-w.Left) + 1, int(w.Bottom-w.Top) + 1, nil
}

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

func (t terminal) pendingInput() (bool, error) {
	// Ignore lingering key-up and focus events. Fail closed on a busy console.
	for range 128 {
		result, err := windows.WaitForSingleObject(windows.Handle(t.in.Fd()), 0)
		if err != nil || result != windows.WAIT_OBJECT_0 {
			return result != uint32(windows.WAIT_TIMEOUT), err
		}
		if key, err := t.read(0); err != nil || key != 0 {
			return true, err
		}
	}
	return true, nil
}

func (t terminal) read(timeoutMS int) (rune, error) {
	h := windows.Handle(t.in.Fd())
	result, err := windows.WaitForSingleObject(h, uint32(timeoutMS))
	if err != nil || result != windows.WAIT_OBJECT_0 {
		return 0, err
	}
	// INPUT_RECORD with its union interpreted as KEY_EVENT_RECORD.
	var event struct {
		Kind, Padding           uint16
		Pressed                 int32
		Repeat, Key, Scan, Char uint16
		Modifiers               uint32
	}
	var n uint32
	ok, _, err := readConsoleInput.Call(uintptr(h), uintptr(unsafe.Pointer(&event)), 1, uintptr(unsafe.Pointer(&n)))
	if ok == 0 {
		return 0, err
	}
	if event.Kind != 1 || event.Pressed == 0 {
		return 0, nil
	}
	if (event.Char == 'y' || event.Char == 'Y') && event.Modifiers&3 != 0 {
		return 27, nil
	} // Left or right Alt.
	switch event.Key {
	case 0x25, 0x26:
		return up, nil
	case 0x27, 0x28:
		return down, nil
	}
	return rune(event.Char), nil
}

func (t terminal) readGrant(timeoutMS int) (rune, error) {
	return t.read(timeoutMS)
}
