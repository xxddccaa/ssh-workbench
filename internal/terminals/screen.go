package terminals

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

const DefaultVTScrollback = 2000

// MaxSnapshotBytes caps a single VT resume snapshot so even dense truecolor
// scrollback never stalls the browser or blows WebSocket write timeouts.
const MaxSnapshotBytes = 512 * 1024

// maxPendingSeqBytes bounds how many trailing bytes of an incomplete UTF-8
// character or ANSI escape sequence are held back so snapshots always align to
// a clean ground/UTF-8 parser boundary.
const maxPendingSeqBytes = 128

// Screen maintains a bounded virtual terminal screen buffer in memory so a
// freshly opened browser page can restore the current primary or alternate
// screen even after the browser was closed or reloaded.
type Screen struct {
	mu              sync.Mutex
	emulator        *cvt.Emulator
	rows            int
	cols            int
	scrollbackLimit int
	modes           map[ansi.DECMode]bool
	pending         []byte
	closed          bool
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
	var input []byte
	if len(screen.pending) == 0 {
		input = data
	} else {
		input = make([]byte, len(screen.pending)+len(data))
		copy(input, screen.pending)
		copy(input[len(screen.pending):], data)
		screen.pending = screen.pending[:0]
	}
	ready, tail := splitSafeBoundary(input)
	if len(ready) > 0 {
		_, _ = screen.emulator.Write(ready)
	}
	if len(tail) > 0 {
		screen.pending = append(screen.pending[:0], tail...)
	}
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
	data, _, rows, cols = screen.SnapshotForResume(false, maxPendingSeqBytes)
	return data, rows, cols
}

// SnapshotForResume captures a bounded VT snapshot aligned to the last clean
// ground/UTF-8 boundary and returns pendingLen (the count of trailing bytes
// held back so live streaming can replay them intact after the snapshot).
// When flushPending is true (e.g. shell exited) or the stream no longer holds
// all pending bytes (len(pending) > maxKeepTail, e.g. the previous browser had
// already ACK'd up to streamEnd), pending bytes are flushed into the emulator
// and pendingLen is returned as 0 so snapshot.Offset always equals stream.base.
func (screen *Screen) SnapshotForResume(flushPending bool, maxKeepTail uint64) (data []byte, pendingLen uint64, rows, cols int) {
	screen.mu.Lock()
	defer screen.mu.Unlock()
	rows, cols = screen.rows, screen.cols
	if screen.closed {
		return nil, 0, rows, cols
	}
	if len(screen.pending) > 0 && (flushPending || uint64(len(screen.pending)) > maxKeepTail) {
		_, _ = screen.emulator.Write(screen.pending)
		screen.pending = screen.pending[:0]
	}
	pendingLen = uint64(len(screen.pending))

	// Reset SGR, G0/G1 character sets (ESC ( B + SI), scroll margins (DECSTBM),
	// auto-wrap (DECAWM), and replayable DEC private modes so a previously
	// shifted charset or scroll region never corrupts restored text.
	const baseReset = "\x1b[0m\x1b(B\x0f\x1b[r\x1b[?7h\x1b[?2004l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1l"

	var trailer bytes.Buffer
	trailer.WriteString("\x1b[0m")
	for _, mode := range replayableDECModes {
		if screen.modes[mode] {
			trailer.WriteString("\x1b[?")
			trailer.WriteString(strconv.Itoa(int(mode)))
			trailer.WriteByte('h')
		}
	}
	cursor := screen.emulator.CursorPosition()
	row := min(max(cursor.Y+1, 1), rows)
	col := min(max(cursor.X+1, 1), cols)
	trailer.WriteString("\x1b[")
	trailer.WriteString(strconv.Itoa(row))
	trailer.WriteByte(';')
	trailer.WriteString(strconv.Itoa(col))
	trailer.WriteByte('H')
	if screen.emulator.CursorHidden() {
		trailer.WriteString("\x1b[?25l")
	} else {
		trailer.WriteString("\x1b[?25h")
	}
	style, blink := screen.emulator.CursorStyle()
	if code := cursorStyleCode(style, blink); code > 0 {
		trailer.WriteString("\x1b[")
		trailer.WriteString(strconv.Itoa(code))
		trailer.WriteString(" q")
	}
	trailerBytes := trailer.Bytes()

	var out bytes.Buffer
	alt := screen.emulator.IsAltScreen()
	out.WriteString(baseReset)
	if alt {
		out.WriteString("\x1b[?1049h\x1b[2J\x1b[H")
		rendered := screen.emulator.Render()
		lines := strings.Split(rendered, "\n")
		for r := 0; r < len(lines) && r < rows; r++ {
			out.WriteString("\x1b[")
			out.WriteString(strconv.Itoa(r + 1))
			out.WriteString(";1H")
			out.WriteString(lines[r])
		}
		out.Write(trailerBytes)
		return out.Bytes(), pendingLen, rows, cols
	}

	out.WriteString("\x1b[?1049l\x1b[2J\x1b[3J\x1b[H")

	rendered := screen.emulator.Render()
	lines := strings.Split(rendered, "\n")
	scrollback := screen.emulator.Scrollback()
	scrollLen := 0
	if screen.scrollbackLimit > 0 && scrollback != nil {
		scrollLen = scrollback.Len()
	}

	var visible bytes.Buffer
	lastRow := len(lines) - 1
	if scrollLen == 0 {
		// Avoid pushing trailing empty rows into scrollback when a fresh
		// shell has only filled a few lines.
		lastRow = cursor.Y
		for r := len(lines) - 1; r > lastRow; r-- {
			if lines[r] != "" {
				lastRow = r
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
	for r := 0; r <= lastRow && r < len(lines); r++ {
		if r > 0 {
			visible.WriteString("\r\n")
		}
		visible.WriteString(lines[r])
	}
	visibleBytes := visible.Bytes()

	if scrollLen > 0 {
		budget := MaxSnapshotBytes - out.Len() - len(visibleBytes) - len(trailerBytes)
		if budget > 0 {
			// Retain the newest scrollback lines within budget so dense
			// truecolor history never produces an unbounded single frame.
			kept := make([]string, 0, min(scrollLen, 256))
			used := 0
			for i := scrollLen - 1; i >= 0; i-- {
				var lineStr string
				if line := scrollback.Line(i); len(line) > 0 {
					lineStr = line.Render()
				}
				cost := len(lineStr) + 2 // + "\r\n"
				if used+cost > budget {
					break
				}
				used += cost
				kept = append(kept, lineStr)
			}
			for i := len(kept) - 1; i >= 0; i-- {
				out.WriteString(kept[i])
				out.WriteString("\r\n")
			}
		}
	}

	out.Write(visibleBytes)
	out.Write(trailerBytes)
	return out.Bytes(), pendingLen, rows, cols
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

const (
	parseGround = iota
	parseEsc
	parseEscIntermediate
	parseCSI
	parseOSC
	parseOSCEsc
	parseString
	parseStringEsc
)

// splitSafeBoundary separates buf into (ready, tail) where ready ends on a
// complete UTF-8 character and VT ground-state boundary, and tail holds any
// short incomplete UTF-8 prefix or incomplete ESC/CSI/OSC/DCS sequence at the
// end of buf (bounded by maxPendingSeqBytes).
func splitSafeBoundary(buf []byte) (ready []byte, tail []byte) {
	if len(buf) == 0 {
		return nil, nil
	}
	state := parseGround
	seqStart := 0
	for i := 0; i < len(buf); i++ {
		b := buf[i]
		switch state {
		case parseGround:
			if b == 0x1b {
				state = parseEsc
				seqStart = i
			}
		case parseEsc:
			switch {
			case b == '[':
				state = parseCSI
			case b == ']':
				state = parseOSC
			case b == 'P' || b == 'X' || b == '^' || b == '_':
				state = parseString
			case b >= 0x20 && b <= 0x2f:
				// Intermediate bytes (e.g. ESC ( B charset designation).
				state = parseEscIntermediate
			case b >= 0x30 && b <= 0x7e:
				state = parseGround
			case b == 0x1b:
				seqStart = i
			default:
				state = parseGround
			}
		case parseEscIntermediate:
			switch {
			case b >= 0x20 && b <= 0x2f:
				// Additional intermediate bytes.
			case b >= 0x30 && b <= 0x7e:
				state = parseGround
			case b == 0x1b:
				state = parseEsc
				seqStart = i
			default:
				state = parseGround
			}
		case parseCSI:
			switch {
			case b >= 0x20 && b <= 0x3f:
				// Parameter / intermediate bytes.
			case b >= 0x40 && b <= 0x7e:
				state = parseGround
			case b == 0x1b:
				state = parseEsc
				seqStart = i
			case b == 0x18 || b == 0x1a:
				state = parseGround
			}
		case parseOSC:
			switch b {
			case 0x07:
				state = parseGround
			case 0x1b:
				state = parseOSCEsc
			case 0x18, 0x1a:
				state = parseGround
			}
		case parseOSCEsc:
			if b == '\\' {
				state = parseGround
			} else if b == 0x1b {
				state = parseEsc
				seqStart = i
			} else {
				state = parseGround
			}
		case parseString:
			switch b {
			case 0x1b:
				state = parseStringEsc
			case 0x18, 0x1a:
				state = parseGround
			}
		case parseStringEsc:
			if b == '\\' {
				state = parseGround
			} else if b == 0x1b {
				state = parseEsc
				seqStart = i
			} else {
				state = parseGround
			}
		}
	}

	if state != parseGround {
		if len(buf)-seqStart <= maxPendingSeqBytes {
			return buf[:seqStart], buf[seqStart:]
		}
		return buf, nil
	}

	if cut := incompleteUTF8Tail(buf); cut > 0 {
		return buf[:len(buf)-cut], buf[len(buf)-cut:]
	}
	return buf, nil
}

// incompleteUTF8Tail returns the number of trailing bytes (0..3) in buf that
// form a valid but incomplete multi-byte UTF-8 sequence.
func incompleteUTF8Tail(buf []byte) int {
	n := len(buf)
	if n == 0 || buf[n-1] < 0x80 {
		return 0
	}
	// Walk back at most 3 bytes to locate a multi-byte UTF-8 leading byte.
	limit := min(n, utf8.UTFMax-1)
	for back := 1; back <= limit; back++ {
		b := buf[n-back]
		if b&0xc0 == 0x80 {
			// Continuation byte, keep walking back.
			continue
		}
		need := utf8LeadLength(b)
		if need > back {
			return back
		}
		return 0
	}
	return 0
}

func utf8LeadLength(b byte) int {
	switch {
	case b >= 0xc2 && b <= 0xdf:
		return 2
	case b >= 0xe0 && b <= 0xef:
		return 3
	case b >= 0xf0 && b <= 0xf4:
		return 4
	default:
		return 0
	}
}

// renderScrollbackLine is a compile-time helper confirming uv.Line signature.
var _ = (uv.Line).Render
