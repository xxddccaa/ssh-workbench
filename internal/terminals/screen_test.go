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
