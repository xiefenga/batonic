package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

const (
	up   rune = -1
	down rune = -2
)

type terminal struct {
	in, out *os.File
}

func statusTerminal(in io.Reader, out io.Writer, once bool) (terminal, bool) {
	i, _ := in.(*os.File)
	o, _ := out.(*os.File)
	t := terminal{i, o}
	return t, !once && i != nil && o != nil && isTerminal(i) && isTerminal(o)
}

type screen interface {
	enter() (func() error, error)
	size() (int, int, error)
	read() (rune, error)
	write(string) error
}

func (t terminal) write(s string) error {
	_, err := io.WriteString(t.out, s)
	return err
}

// Keep at most one read in flight. Restore the screen before joining a
// cancelled read, which can still be waiting on an IPC deadline.
func runDashboard(ctx context.Context, t screen, d dashboard, load func(context.Context) update) (err error) {
	restore, err := t.enter()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var pending chan update
	defer func() {
		cancel()
		err = errors.Join(err, t.write("\x1b[?25h\x1b[?1049l"), restore())
		if pending != nil {
			<-pending
		}
	}()
	if err = t.write("\x1b[?1049h\x1b[?25l"); err != nil {
		return err
	}
	var next time.Time
	var w, h int
	dirty := true
	for ctx.Err() == nil {
		select {
		case result := <-pending:
			pending = nil
			d.apply(result)
			dirty = true
		default:
		}
		if pending == nil && !d.frozen && !time.Now().Before(next) {
			pending = make(chan update, 1)
			go func(ch chan update) { ch <- load(ctx) }(pending)
			next = time.Now().Add(2 * time.Second)
		}
		width, height, err := t.size()
		if err != nil {
			return err
		}
		if dirty || w != width || h != height {
			w, h = width, height
			if err := t.write(d.frame(w, h)); err != nil {
				return err
			}
			dirty = false
		}
		key, err := t.read()
		if err != nil {
			return err
		}
		if key != 0 {
			wasFrozen := d.frozen
			if d.key(key) {
				return nil
			}
			if wasFrozen && !d.frozen {
				next = time.Time{}
			}
			dirty = true
		}
	}
	return nil
}
