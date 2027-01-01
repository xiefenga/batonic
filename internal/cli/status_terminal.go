package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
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
	read(timeoutMS int) (rune, error)
	write(string) error
}

func (t terminal) write(s string) error {
	_, err := io.WriteString(t.out, s)
	return err
}

// Keep at most one read in flight. Restore the screen before joining a
// cancelled read, which can still be waiting on an IPC deadline.
func runDashboard(ctx context.Context, t mergeScreen, d dashboard, load func(context.Context) update) (err error) {
	restore, err := t.enter()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var pending chan update
	var result chan string
	var preview chan ipc.MergeResult
	var cancelPreview context.CancelFunc
	defer func() {
		cancel()
		err = errors.Join(err, t.write("\x1b[?25h\x1b[?1049l"), restore())
		if pending != nil {
			<-pending
		}
		if preview != nil {
			<-preview
		}
		if result != nil {
			<-result
		}
	}()
	if err = t.write("\x1b[?1049h\x1b[?25l"); err != nil {
		return err
	}
	var next time.Time
	var previous []string
	discard := false
	origin := time.Now()
	var w, h int
	dirty := true
	for ctx.Err() == nil {
		select {
		case r := <-preview:
			cancelPreview()
			preview = nil
			d.finishPreview(r)
			dirty = true
		case message := <-result:
			result = nil
			d.busy = false
			d.notice = message
			d.resuming = !d.frozen
			discard = pending != nil
			next = time.Time{}
			dirty = true
		case result := <-pending:
			pending = nil
			if !discard {
				d.apply(result)
				dirty = true
			}
			discard = false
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
		now := time.Now()
		clockChanged := false
		if !d.frozen && !d.resuming && !d.failed && d.online {
			tick := int(now.Sub(origin) / (120 * time.Millisecond))
			if d.moving && tick != d.tick {
				clockChanged = true
			}
			d.tick = tick
			if d.ticking && now.Unix() != d.now.Unix() {
				d.now = now
				clockChanged = true
			}
			if !d.at.IsZero() && now.Sub(d.at) > 3*time.Second {
				d.failed = true
				dirty = true
			}
		}
		if dirty || clockChanged || w != width || h != height {
			if w != width || h != height {
				previous = nil
			}
			w, h = width, height
			wasReady := d.confirmReady
			var lines []string
			if !dirty && previous != nil && d.tab == 0 {
				lines = d.animate(previous, w)
			} else {
				lines = d.lines(w, h)
			}
			delta := redraw(previous, lines)
			previous = lines
			if delta != "" {
				if err := t.write(delta); err != nil {
					return err
				}
			}
			// A key queued during readiness, drawing or scrolling must not
			// authorize a merge before the final preview line is visible.
			if !wasReady && d.confirmReady && d.confirm != nil && (d.confirm.key == 'm' || d.confirm.key == 'a') {
				buffered, err := t.pendingInput()
				if err != nil {
					return err
				}
				if buffered {
					d.notice = "Buffered input: merge cancelled. Preview again."
					if d.confirm.key == 'a' {
						d.notice = "Buffered input: consent unchanged. Preview again."
					}
					d.confirmKey(27)
					dirty = true
					continue
				}
			}
			dirty = false
		}
		// Bound resize latency while idle. Wake on frame boundaries during motion.
		wait := 200 * time.Millisecond
		if pending != nil || result != nil || preview != nil {
			wait = 50 * time.Millisecond
		}
		if !d.frozen && !d.resuming && !d.failed && d.online {
			if d.moving {
				wait = min(wait, time.Until(origin.Add(time.Duration(d.tick+1)*120*time.Millisecond)))
			}
			if d.ticking {
				wait = min(wait, time.Until(now.Truncate(time.Second).Add(time.Second)))
			}
		}
		if pending == nil && !d.frozen {
			wait = min(wait, time.Until(next))
		}
		read := t.read
		if d.confirm != nil && d.confirm.control.Action == "grant-repair" {
			if term, ok := t.(terminal); ok {
				read = term.readGrant
			}
		}
		key, err := read(max(1, int((wait+time.Millisecond-1)/time.Millisecond)))
		if err != nil {
			return err
		}
		if key != 0 {
			wasFrozen := d.frozen
			if d.key(key) {
				return nil
			}
			if preview != nil && d.preview == nil {
				cancelPreview()
			}
			if d.request != nil {
				a := *d.request
				d.request = nil
				d.busy = true
				if (a.key == 'm' || a.key == 'a') && a.preview.Ticket == "" {
					d.preview = &a
					d.notice = "Checking merge requirements. Esc cancels."
					preview = make(chan ipc.MergeResult, 1)
					previewCtx, stop := context.WithCancel(ctx)
					cancelPreview = stop
					go func(ch chan ipc.MergeResult, home string) {
						r, err := controlEndpoint.Merge(previewCtx, home, a.target, "")
						if err != nil {
							r = ipc.MergeResult{State: "refused", Reason: mergeOutcome(r, err, false)}
						}
						ch <- r
					}(preview, d.home)
					dirty = true
					continue
				}
				d.notice = "Queued locally: " + a.label
				if a.key == 'm' || a.key == 'a' {
					d.notice = "Submitting confirmed merge…"
				}
				result = make(chan string, 1)
				go func(ch chan string, home string) { ch <- a.submit(ctx, home, load, controlEndpoint.Apply) }(result, d.home)
			}
			if !wasFrozen && d.frozen && pending != nil {
				discard = true
			}
			if wasFrozen && !d.frozen {
				next = time.Time{}
			}
			dirty = true
		}
	}
	return nil
}

// Address changed rows directly. Avoid newlines at the bottom of the screen.
func redraw(old, lines []string) string {
	var b strings.Builder
	for i, line := range lines {
		if i >= len(old) || line != old[i] {
			fmt.Fprintf(&b, "\x1b[%d;1H%s", i+1, line)
		}
	}
	return b.String()
}
