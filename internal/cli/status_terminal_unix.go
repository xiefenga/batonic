//go:build linux || darwin

package cli

import (
	"errors"
	"io"
	"os"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), getTermios)
	return err == nil
}

func (t terminal) enter() (func() error, error) {
	fd := int(t.in.Fd())
	old, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, err
	}
	mode := *old
	mode.Lflag &^= unix.ICANON | unix.ECHO | unix.ISIG | unix.IEXTEN
	mode.Iflag &^= unix.IXON
	mode.Cc[unix.VMIN] = 1
	mode.Cc[unix.VTIME] = 0
	return func() error { return unix.IoctlSetTermios(fd, setTermios, old) }, unix.IoctlSetTermios(fd, setTermios, &mode)
}

func (t terminal) size() (int, int, error) {
	size, err := unix.IoctlGetWinsize(int(t.out.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return int(size.Col), int(size.Row), nil
}

func (t terminal) pendingInput() (bool, error) {
	fds := []unix.PollFd{{Fd: int32(t.in.Fd()), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	return n != 0, err
}

func (t terminal) readByte(timeoutMS int) (byte, error) {
	fd := int(t.in.Fd())
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, timeoutMS)
	if errors.Is(err, unix.EINTR) {
		return 0, nil
	}
	if err != nil || n == 0 {
		return 0, err
	}
	var b [1]byte
	n, err = unix.Read(fd, b[:])
	if n == 0 && err == nil {
		return 0, io.EOF
	}
	return b[0], err
}

func (t terminal) read(timeoutMS int) (rune, error) {
	b, err := t.readByte(timeoutMS)
	if b >= utf8.RuneSelf && err == nil {
		buf := []byte{b}
		for !utf8.FullRune(buf) {
			next, err := t.readByte(50)
			if err != nil || next == 0 {
				return 0, err
			}
			buf = append(buf, next)
		}
		r, _ := utf8.DecodeRune(buf)
		return r, nil
	}
	if err != nil || b != 27 {
		return rune(b), err
	}
	b, err = t.readByte(50)
	if err != nil || b == 0 {
		return 27, err
	}
	if b == '[' || b == 'O' {
		b, err = t.readByte(50)
		switch b {
		case 'A', 'D':
			return up, err
		case 'B', 'C':
			return down, err
		}
	}
	// An escape prefix (including Alt-Y) must never become a confirmation.
	return 27, err
}

// Escape declines immediately, even when it prefixes an Alt key sequence.
func (t terminal) readGrant(timeoutMS int) (rune, error) {
	b, err := t.readByte(timeoutMS)
	return rune(b), err
}
