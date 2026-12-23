package terminals

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"sync"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

const DefaultVTScrollback = 2000

// Screen maintains a bounded virtual terminal screen buffer in memory so a
// freshly opened browser page can restore the current primary or alternate
// screen even after the browser was closed or reloaded.
type Screen struct {
	mu               sync.Mutex
	emulator         *cvt.Emulator
	rows             int
	cols             int
	scrollbackLimit  int
	modes            map[ansi.DECMode]bool
	closed           bool
}

// Tracked DEC private modes that are safe to replay when restoring a browser
// viewport. Modes that could trigger unexpected terminal queries or clipboard
// writes are deliberately excluded.
var replayableDECModes = []ansi.DECMode{
	ansi.DECMode(1),    // DECCKM: application cursor keys
	ansi.DECMode(1000), // X11 mouse click tracking
	ansi.DECMode(1002), // button-event mouse tracking
	ansi.DECMode(1003), // any-event mouse tracking
	ansi.DECMode(1004), // focus reporting
	ansi.DECMode(1006), // SGR extended mouse reporting
	ansi.DECMode(2004), // bracketed paste mode
}

func isReplayableDECMode(mode ansi.Mode) (ansi.DECMode, bool) {
	dec, ok := mode.(ansi.DECMode)
	if !ok {
		return 0, false
	}
	for _, candidate := range replayableDECModes {
		if dec == candidate {
			return dec, true
		}
	}
	return 0, false
}

// NewScreen creates a headless terminal screen with bounded scrollback.
// When scrollbackLines <= 0, scrollback emission is disabled and only the
// visible viewport is kept.
func NewScreen(rows, cols, scrollbackLines int) *Screen {
	if rows < 1 {
		rows = 24
	}
	if cols < 2 {
		cols = 80
	}
	effectiveMax := scrollbackLines
	if effectiveMax < 1 {
		effectiveMax = 1
	}
	emulator := cvt.NewEmulator(cols, rows)
	emulator.SetScrollbackSize(effectiveMax)
	screen := &Screen{
		emulator:        emulator,
		rows:            rows,
		cols:            cols,
		scrollbackLimit: scrollbackLines,
		modes:           make(map[ansi.DECMode]bool),
	}
	emulator.SetCallbacks(cvt.Callbacks{
		EnableMode: func(mode ansi.Mode) {
			if dec, ok := isReplayableDECMode(mode); ok {
				screen.modes[dec] = true
			}
		},
		DisableMode: func(mode ansi.Mode) {
			if dec, ok := isReplayableDECMode(mode); ok {
				delete(screen.modes, dec)
			}
		},
	})
	// cvt writes query responses (DA1, DSR, OSC 10/11, etc.) to an unbuffered
	// io.Pipe. Drain it continuously so Write never blocks and no synthetic
	// responses are ever echoed back into the real PTY.
	go func() {
		_, _ = io.Copy(io.Discard, emulator)
	}()
	return screen
}

func (screen *Screen) Write(data []byte) {
	if len(data) == 0 {
		return
	}
	screen.mu.Lock()
	defer screen.mu.Unlock()
	if screen.closed {
		return
	}
	_, _ = screen.emulator.Write(data)
}

func (screen *Screen) Resize(rows, cols int) {
	if rows < 1 || cols < 2 {
		return
	}
	screen.mu.Lock()
	defer screen.mu.Unlock()
	if screen.closed || (screen.rows == rows && screen.cols == cols) {
		return
	}
	screen.rows = rows
	screen.cols = cols
	screen.emulator.Resize(cols, rows)
}

func (screen *Screen) Size() (rows, cols int) {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	return screen.rows, screen.cols
}

func (screen *Screen) ScrollbackLen() int {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	if screen.scrollbackLimit <= 0 {
		return 0
	}
	return screen.emulator.ScrollbackLen()
}

// Snapshot serializes the current scrollback (primary screen only), visible
// screen contents, cursor position/visibility/style, and safe DEC modes into
// VT/ANSI escape sequences suitable for writing into a fresh xterm.js view.
// It never emits OSC 52, OSC 7, or terminal query sequences.
func (screen *Screen) Snapshot() (data []byte, rows, cols int) {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	rows, cols = screen.rows, screen.cols
	if screen.closed {
		return nil, rows, cols
	}
	var out bytes.Buffer
	alt := screen.emulator.IsAltScreen()
	// Reset attributes and clear viewport + scrollback cleanly.
	out.WriteString("\x1b[0m\x1b[?2004l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1l")
	if alt {
		out.WriteString("\x1b[?1049h\x1b[2J\x1b[H")
		rendered := screen.emulator.Render()
		lines := strings.Split(rendered, "\n")
		for row := 0; row < len(lines) && row < rows; row++ {
			out.WriteString("\x1b[")
			out.WriteString(strconv.Itoa(row + 1))
			out.WriteString(";1H")
			out.WriteString(lines[row])
		}
	} else {
		out.WriteString("\x1b[?1049l\x1b[2J\x1b[3J\x1b[H")
		scrollback := screen.emulator.Scrollback()
		scrollLen := 0
		if screen.scrollbackLimit > 0 && scrollback != nil {
			scrollLen = scrollback.Len()
		}
		for i := 0; i < scrollLen; i++ {
			if line := scrollback.Line(i); len(line) > 0 {
				out.WriteString(line.Render())
			}
			out.WriteString("\r\n")
		}
		rendered := screen.emulator.Render()
		lines := strings.Split(rendered, "\n")
		cursor := screen.emulator.CursorPosition()
		lastRow := len(lines) - 1
		if scrollLen == 0 {
			// Avoid pushing trailing empty rows into scrollback when a fresh
			// shell has only filled a few lines.
			lastRow = cursor.Y
			for row := len(lines) - 1; row > lastRow; row-- {
				if lines[row] != "" {
					lastRow = row
					break
				}
			}
			if lastRow >= len(lines) {
				lastRow = len(lines) - 1
			}
			if lastRow < 0 {
				lastRow = 0
			}
		}
		for row := 0; row <= lastRow && row < len(lines); row++ {
			if row > 0 {
				out.WriteString("\r\n")
			}
			out.WriteString(lines[row])
		}
	}
	out.WriteString("\x1b[0m")
	for _, mode := range replayableDECModes {
		if screen.modes[mode] {
			out.WriteString("\x1b[?")
			out.WriteString(strconv.Itoa(int(mode)))
			out.WriteByte('h')
		}
	}
	cursor := screen.emulator.CursorPosition()
	row := min(max(cursor.Y+1, 1), rows)
	col := min(max(cursor.X+1, 1), cols)
	out.WriteString("\x1b[")
	out.WriteString(strconv.Itoa(row))
	out.WriteByte(';')
	out.WriteString(strconv.Itoa(col))
	out.WriteByte('H')
	if screen.emulator.CursorHidden() {
		out.WriteString("\x1b[?25l")
	} else {
		out.WriteString("\x1b[?25h")
	}
	style, blink := screen.emulator.CursorStyle()
	if code := cursorStyleCode(style, blink); code > 0 {
		out.WriteString("\x1b[")
		out.WriteString(strconv.Itoa(code))
		out.WriteString(" q")
	}
	return out.Bytes(), rows, cols
}

func cursorStyleCode(style cvt.CursorStyle, blink bool) int {
	switch style {
	case cvt.CursorBlock:
		if blink {
			return 1
		}
		return 2
	case cvt.CursorUnderline:
		if blink {
			return 3
		}
		return 4
	case cvt.CursorBar:
		if blink {
			return 5
		}
		return 6
	default:
		return 0
	}
}

// Close releases the underlying emulator and unblocks its pipe reader.
func (screen *Screen) Close() {
	screen.mu.Lock()
	if screen.closed {
		screen.mu.Unlock()
		return
	}
	screen.closed = true
	emulator := screen.emulator
	screen.mu.Unlock()
	_ = emulator.Close()
}

// renderScrollbackLine is a compile-time helper confirming uv.Line signature.
var _ = (uv.Line).Render
