package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/rivo/uniseg"
)

const (
	canvas = iota
	bar
	mainText
	muted
	rule
	mint
	cyan
	lavender
	rose
	amber
	selection
)

type theme struct {
	color, trueColor, light, known, reduced, ascii bool
}

func terminalTheme() theme {
	term := os.Getenv("TERM")
	bg := os.Getenv("COLORFGBG")
	_, no := os.LookupEnv("NO_COLOR")
	colorTerm := os.Getenv("COLORTERM")
	t := theme{
		color:     !no && term != "dumb",
		trueColor: colorTerm == "truecolor" || colorTerm == "24bit" || strings.Contains(term, "direct"),
		reduced:   os.Getenv("BATONIC_REDUCED_MOTION") != "",
		ascii:     term == "dumb" || term == "linux",
	}
	switch bg[strings.LastIndex(bg, ";")+1:] {
	case "0", "8":
		t.known = true
	case "7", "15":
		t.known = true
		t.light = true
	}
	return t
}

func (t theme) ink(role int) string {
	if !t.color {
		return ""
	}
	if !t.trueColor || !t.known {
		if role == canvas || role == bar || role == selection {
			return ""
		}
		code := [...]int{0, 0, 39, 39, 39, 32, 36, 35, 31, 33}[role]
		return fmt.Sprintf("\x1b[%dm", code)
	}
	palette := [...]int{0x10151B, 0x192029, 0xE0E7ED, 0x98A8B8, 0x313C46, 0x60DCB1, 0x7ACAFF, 0xC3A5FF, 0xFF8994, 0xEABE6B, 0x193436}
	if t.light {
		palette = [...]int{0xFBFCFC, 0xEDF1F3, 0x172D38, 0x566976, 0xD6DFE2, 0x00745A, 0x08659A, 0x7541A6, 0xA92D41, 0x895600, 0xE0F1F1}
	}
	code := 38
	if role == canvas || role == bar || role == selection {
		code = 48
	}
	c := palette[role]
	return fmt.Sprintf("\x1b[%d;2;%d;%d;%dm", code, c>>16, c>>8&255, c&255)
}

func (t theme) paint(role int, s string) string {
	if !t.color {
		return s
	}
	return t.ink(role) + s + t.ink(mainText)
}

func (t theme) bold(s string) string {
	if !t.color {
		return s
	}
	return "\x1b[1m" + s + "\x1b[22m"
}

// Fit whole grapheme clusters. Only internally generated SGR sequences
// reach this layer. External fields pass through statusValue first.
func fit(s string, width int) (string, int) {
	used, i := 0, 0
	for i < len(s) {
		if strings.HasPrefix(s[i:], "\x1b[") {
			if n := strings.IndexByte(s[i:], 'm'); n >= 0 {
				i += n + 1
				continue
			}
		}
		cluster, _, w, _ := uniseg.FirstGraphemeClusterInString(s[i:], -1)
		if used+w > width {
			break
		}
		used += w
		i += len(cluster)
	}
	return s[:i], used
}

func pad(s string, w int) string {
	part, n := fit(s, w)
	return part + strings.Repeat(" ", max(0, w-n))
}

func align(left, right string, w int) string {
	_, n := fit(right, 1<<30)
	if n >= w {
		return right
	}
	return pad(left, w-n) + right
}

// ui adapts dashboard-owned text before it is combined with recorded values.
func (t theme) ui(s string) string {
	if !t.ascii {
		return s
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '×':
			return 'x'
		case '❯', '▸', '→':
			return '>'
		case '●':
			return '*'
		case '○':
			return 'o'
		case '◷':
			return '~'
		case '✓', '└':
			return '+'
		case '─', '—':
			return '-'
		case '│':
			return '|'
		case '·', '…':
			return '.'
		case '↑':
			return 'k'
		case '↓':
			return 'j'
		case '↵':
			return '<'
		case 'Ⅱ':
			return '='
		}
		return r
	}, s)
}

func (t theme) line(bg int, s string, w int) string {
	line := pad(s, w)
	if !t.color {
		return line
	}
	return t.ink(bg) + t.ink(mainText) + line + "\x1b[0m"
}
