package terminals

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScreenPreservesPrimaryScrollbackColorsCJKAndCursor(test *testing.T) {
	screen := NewScreen(6, 40, 20)
	defer screen.Close()

	for i := 1; i <= 12; i++ {
		screen.Write([]byte(fmt.Sprintf("\x1b[32m行%02d\x1b[0m hello\r\n", i)))
	}
	screen.Write([]byte("\x1b[38;2;255;128;64m当前提示\x1b[0m $ "))

	if got := screen.ScrollbackLen(); got == 0 {
		test.Fatal("expected scrollback lines to be retained")
	}
	snapshot, rows, cols := screen.Snapshot()
	if rows != 6 || cols != 40 {
		test.Fatalf("unexpected size: %dx%d", rows, cols)
	}
	text := string(snapshot)
	if !strings.Contains(text, "行01") || !strings.Contains(text, "行12") || !strings.Contains(text, "当前提示") {
		test.Fatalf("snapshot missing expected content: %q", text)
	}
	if !strings.Contains(text, "\x1b[?1049l") {
		test.Fatalf("expected primary screen reset sequence: %q", text)
	}
	if strings.Contains(text, "\x1b]52;") {
		test.Fatalf("snapshot must never emit OSC 52: %q", text)
	}
}

func TestScreenScrollbackEvictsSilentlyAndCapsMemory(test *testing.T) {
	screen := NewScreen(10, 80, 50)
	defer screen.Close()

	var chunk bytes.Buffer
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&chunk, "log-line-%04d 中文输出测试用于验证滚动缓冲自动裁剪\r\n", i)
	}
	screen.Write(chunk.Bytes())

	if got := screen.ScrollbackLen(); got > 50 {
		test.Fatalf("scrollback exceeded cap: %d > 50", got)
	}
	snapshot, _, _ := screen.Snapshot()
	text := string(snapshot)
	if strings.Contains(text, "log-line-0001") {
		test.Fatal("oldest log line should have been evicted silently")
	}
	if !strings.Contains(text, "log-line-0500") {
		test.Fatal("latest log line missing after eviction")
	}
}

func TestScreenPreservesAltScreenAndSafeModes(test *testing.T) {
	screen := NewScreen(10, 40, 20)
	defer screen.Close()

	screen.Write([]byte("primary-shell-text\r\n"))
	screen.Write([]byte("\x1b[?1049h\x1b[?2004h\x1b[?25l\x1b[2;5H\x1b[31mVIM-ALT\x1b[0m\x1b[4;7H"))
	// Trigger OSC 52 and device attribute query — neither may block or replay.
	screen.Write([]byte("\x1b]52;c;c2VjcmV0\x07\x1b[c\x1b[6n\x1b]10;?\x07"))

	snapshot, _, _ := screen.Snapshot()
	text := string(snapshot)
	if !strings.Contains(text, "\x1b[?1049h") {
		test.Fatalf("expected alt screen switch in snapshot: %q", text)
	}
	if !strings.Contains(text, "VIM-ALT") {
		test.Fatalf("expected alt screen content in snapshot: %q", text)
	}
	if !strings.Contains(text, "\x1b[?2004h") {
		test.Fatalf("expected bracketed paste mode in snapshot: %q", text)
	}
	if !strings.Contains(text, "\x1b[?25l") {
		test.Fatalf("expected hidden cursor in snapshot: %q", text)
	}
	if !strings.Contains(text, "\x1b[4;7H") {
		test.Fatalf("expected cursor position 4;7 in snapshot: %q", text)
	}
	if strings.Contains(text, "\x1b]52;") || strings.Contains(text, "\x1b[c") || strings.Contains(text, "\x1b[6n") {
		test.Fatalf("snapshot leaked unsafe sequences: %q", text)
	}
}

func TestScreenConcurrentWriteResizeSnapshot(test *testing.T) {
	screen := NewScreen(24, 80, 100)
	defer screen.Close()

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			screen.Write([]byte(fmt.Sprintf("并发输出 %d \x1b[33mOK\x1b[0m\r\n", i)))
		}
		close(done)
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			screen.Resize(20+(i%10), 70+(i%20))
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_, _, _ = screen.Snapshot()
			}
		}
	}()
	wg.Wait()
}

func TestScreenSnapshotResetsCharsetAndCapsDenseTruecolor(test *testing.T) {
	screen := NewScreen(24, 120, 2000)
	defer screen.Close()

	// Enter DEC line-drawing charset and emit 1200 dense truecolor CJK lines.
	screen.Write([]byte("\x1b(0\x0e"))
	var lineBuf bytes.Buffer
	for i := 0; i < 1200; i++ {
		lineBuf.Reset()
		fmt.Fprintf(&lineBuf, "\x1b(B\x0f#%04d ", i)
		for col := 0; col < 30; col++ {
			fmt.Fprintf(&lineBuf, "\x1b[38;2;%d;%d;%dm中", (i+col)%255, (col*7)%255, 200)
		}
		lineBuf.WriteString("\x1b[0m\r\n")
		screen.Write(lineBuf.Bytes())
	}
	screen.Write([]byte("FINAL-TAIL-LINE-OK"))

	snapshot, _, _ := screen.Snapshot()
	text := string(snapshot)
	if !strings.HasPrefix(text, "\x1b[0m\x1b(B\x0f\x1b[r\x1b[?7h") {
		test.Fatalf("snapshot missing full charset/margin/autowrap reset prefix: %q", text[:min(len(text), 40)])
	}
	if len(snapshot) > MaxSnapshotBytes+16*1024 {
		test.Fatalf("snapshot exceeded bounded cap: %d bytes", len(snapshot))
	}
	if !strings.Contains(text, "FINAL-TAIL-LINE-OK") {
		test.Fatal("snapshot lost latest visible content")
	}
	if strings.Contains(text, "\x1b]52;") {
		test.Fatal("snapshot leaked OSC 52")
	}
}

func TestScreenSplitSafeBoundaryUTF8AndCSI(test *testing.T) {
	// Split a multi-byte UTF-8 sequence and a CSI SGR sequence mid-way.
	cases := []struct {
		name   string
		first  []byte
		second []byte
		expect string
	}{
		{
			name:   "3-byte CJK split after 2 bytes",
			first:  []byte("前文" + string([]byte{0xe4, 0xb8})),
			second: []byte{0xad, 'O', 'K'},
			expect: "前文中OK",
		},
		{
			name:   "4-byte emoji split after 1 byte",
			first:  append([]byte("hi "), 0xf0),
			second: []byte{0x9f, 0x98, 0x80, '!'},
			expect: "hi 😀!",
		},
		{
			name:   "CSI truecolor split mid-parameters",
			first:  []byte("A\x1b[38;2;255;"),
			second: []byte("128;64mB\x1b[0m"),
			expect: "AB",
		},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			screen := NewScreen(10, 40, 20)
			defer screen.Close()
			screen.Write(tc.first)
			snap, pendingLen, _, _ := screen.SnapshotForResume(false, maxPendingSeqBytes)
			if pendingLen == 0 {
				test.Fatalf("expected non-zero pendingLen for incomplete tail")
			}
			// Replay snapshot + the pending tail + second half into a fresh screen.
			replayed := NewScreen(10, 40, 20)
			defer replayed.Close()
			replayed.Write(snap)
			tailStart := len(tc.first) - int(pendingLen)
			replayed.Write(tc.first[tailStart:])
			replayed.Write(tc.second)

			rendered := replayed.emulator.String()
			if strings.Contains(rendered, "\ufffd") {
				test.Fatalf("garbled replacement character after mid-sequence resume: %q", rendered)
			}
			if strings.Contains(rendered, "128;64m") {
				test.Fatalf("raw CSI tail leaked into visible screen: %q", rendered)
			}
			if !strings.Contains(rendered, tc.expect) {
				test.Fatalf("expected %q in replayed screen, got %q", tc.expect, rendered)
			}
		})
	}
}
