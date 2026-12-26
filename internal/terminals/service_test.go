package terminals

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

type fakeShell struct {
	outR   *io.PipeReader
	outW   *io.PipeWriter
	errR   *io.PipeReader
	errW   *io.PipeWriter
	inBuf  bytes.Buffer
	inMu   sync.Mutex
	done   chan Exit
	once   sync.Once
	rows   int
	cols   int
	sizeMu sync.Mutex
}

func newFakeShell() *fakeShell {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeShell{outR: outR, outW: outW, errR: errR, errW: errW, done: make(chan Exit, 1)}
}

func (s *fakeShell) Stdout() io.Reader                { return s.outR }
func (s *fakeShell) Stderr() io.Reader                { return s.errR }
func (s *fakeShell) Input() io.Writer                 { return s }
func (s *fakeShell) Transport() connections.Transport { return nil }
func (s *fakeShell) Write(p []byte) (int, error) {
	s.inMu.Lock()
	defer s.inMu.Unlock()
	return s.inBuf.Write(p)
}
func (s *fakeShell) Resize(rows, cols int) error {
	s.sizeMu.Lock()
	s.rows, s.cols = rows, cols
	s.sizeMu.Unlock()
	return nil
}
func (s *fakeShell) Wait() Exit { return <-s.done }
func (s *fakeShell) Close() error {
	s.once.Do(func() {
		_ = s.outW.Close()
		_ = s.errW.Close()
		_ = s.outR.Close()
		_ = s.errR.Close()
		code := 0
		s.done <- Exit{Code: &code}
	})
	return nil
}

type fakeConnector struct {
	mu     sync.Mutex
	shells []*fakeShell
}

func (c *fakeConnector) OpenTerminal(_ context.Context, _ connections.Target, rows, cols int) (Shell, error) {
	s := newFakeShell()
	s.rows, s.cols = rows, cols
	c.mu.Lock()
	c.shells = append(c.shells, s)
	c.mu.Unlock()
	return s, nil
}

func fakeTarget(owner, id string) connections.Target {
	return connections.Target{Owner: owner, Host: hosts.Profile{ID: id, Name: id}}
}

func TestServiceNeverExpiresWhenDetachTTLIsZero(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{
		MaxSessions:  32,
		DetachTTL:    0,
		VTScrollback: 100,
	})
	defer service.Close()

	session, err := service.Create(context.Background(), fakeTarget("owner", "h1"), 24, 80)
	if err != nil {
		test.Fatal(err)
	}
	if _, err := session.AttachWithSnapshot(); err != nil {
		test.Fatal(err)
	}
	session.Detach()
	info := session.Info()
	if info.ExpiresAt != nil {
		test.Fatalf("expected no expiry when DetachTTL=0, got %v", info.ExpiresAt)
	}
	if info.Attached {
		test.Fatal("expected detached")
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := service.Get("owner", session.Info().ID); err != nil {
		test.Fatalf("detached session disappeared: %v", err)
	}
}

func TestServiceDetachedLargeOutputDoesNotBlockAndRestoresLatestScreen(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{
		MaxSessions:  32,
		DetachTTL:    0,
		VTScrollback: 100,
	})
	defer service.Close()

	session, err := service.Create(context.Background(), fakeTarget("owner", "h1"), 24, 80)
	if err != nil {
		test.Fatal(err)
	}
	session.Detach()
	if info := session.Info(); info.Attached || info.Status != "running" {
		test.Fatalf("expected live detached session before large output, got %+v", info)
	}

	// Write > 10 MiB (larger than Stream BufferLimit of 8 MiB) while detached.
	// Use ~64 KiB chunks so the test measures overflow backpressure rather than
	// thousands of small io.Pipe round-trips under -race on slower CI runners.
	line := strings.Repeat("x", 90) + " TAIL-OLD\r\n"
	chunk := []byte(strings.Repeat(line, 640))
	shell := connector.shells[0]
	done := make(chan error, 1)
	writerFinished := make(chan struct{})
	go func() {
		defer close(writerFinished)
		written := 0
		for written < 10*1024*1024 {
			n, err := shell.outW.Write(chunk)
			if err != nil {
				done <- err
				return
			}
			written += n
		}
		_, err := shell.outW.Write([]byte("LATEST-MARKER-AFTER-DETACH\r\n"))
		done <- err
	}()
	test.Cleanup(func() {
		_ = shell.Close()
		select {
		case <-writerFinished:
		case <-time.After(5 * time.Second):
		}
	})

	select {
	case err := <-done:
		if err != nil {
			test.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		test.Fatal("detached large output blocked remote stdout")
	}
	if info := session.Info(); info.Attached || info.Status != "running" {
		test.Fatalf("session changed state while writing detached: %+v", info)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		snap, err := session.AttachWithSnapshot()
		if err != nil {
			test.Fatal(err)
		}
		if strings.Contains(string(snap.Data), "LATEST-MARKER-AFTER-DETACH") {
			break
		}
		session.Detach()
		if time.Now().After(deadline) {
			test.Fatalf("snapshot did not contain latest marker: %q", string(snap.Data))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServiceMaxSessionsConfigurableAndUnlimited(test *testing.T) {
	connector := &fakeConnector{}
	limited := NewWithOptions(context.Background(), connector, Options{MaxSessions: 10, VTScrollback: 20})
	defer limited.Close()
	for i := 0; i < 10; i++ {
		if _, err := limited.Create(context.Background(), fakeTarget("owner", fmt.Sprintf("h%d", i)), 24, 80); err != nil {
			test.Fatalf("session %d failed: %v", i, err)
		}
	}
	_, err := limited.Create(context.Background(), fakeTarget("owner", "overflow"), 24, 80)
	var problem *fault.Error
	if !errors.As(err, &problem) || problem.Code != "terminal_limit" {
		test.Fatalf("expected terminal_limit, got %v", err)
	}

	unlimited := NewWithOptions(context.Background(), connector, Options{MaxSessions: 0, VTScrollback: 20})
	defer unlimited.Close()
	for i := 0; i < 12; i++ {
		if _, err := unlimited.Create(context.Background(), fakeTarget("owner", fmt.Sprintf("u%d", i)), 24, 80); err != nil {
			test.Fatalf("unlimited session %d failed: %v", i, err)
		}
	}
}

func TestServiceAttachWithSnapshotAfterExitShowsFinalScreen(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{MaxSessions: 4, VTScrollback: 50})
	defer service.Close()

	session, err := service.Create(context.Background(), fakeTarget("owner", "h1"), 24, 80)
	if err != nil {
		test.Fatal(err)
	}
	session.Detach()
	_, _ = connector.shells[0].outW.Write([]byte("FINAL-OUTPUT-BEFORE-EXIT\r\n"))
	_ = connector.shells[0].Close()

	deadline := time.Now().Add(2 * time.Second)
	for session.Info().Status == "running" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	snap, err := session.AttachWithSnapshot()
	if err != nil {
		test.Fatal(err)
	}
	if !strings.Contains(string(snap.Data), "FINAL-OUTPUT-BEFORE-EXIT") {
		test.Fatalf("missing final screen after exit: %q", string(snap.Data))
	}
	if _, err := session.Stream().Next(context.Background(), snap.Offset); !errors.Is(err, io.EOF) {
		test.Fatalf("expected io.EOF after exited snapshot, got %v", err)
	}
}

func TestServiceUnattachedNewSessionDoesNotBlockOver8MiB(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{
		MaxSessions:  4,
		DetachTTL:    0,
		VTScrollback: 100,
	})
	defer service.Close()

	// Do NOT call Attach or Detach: a brand-new session starts detached and
	// must never block remote output beyond 8 MiB.
	if _, err := service.Create(context.Background(), fakeTarget("owner", "h1"), 24, 80); err != nil {
		test.Fatal(err)
	}
	payload := bytes.Repeat([]byte("中文日志输出行0123456789\r\n"), 512)
	done := make(chan error, 1)
	go func() {
		written := 0
		for written < 9*1024*1024 {
			n, err := connector.shells[0].outW.Write(payload)
			if err != nil {
				done <- err
				return
			}
			written += n
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			test.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		test.Fatal("brand-new unattached session blocked beyond 8 MiB")
	}
}

func TestService20MiBOutputAndMidSequenceResumeNoGarble(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{
		MaxSessions:  4,
		DetachTTL:    0,
		VTScrollback: 500,
	})
	defer service.Close()

	session, err := service.Create(context.Background(), fakeTarget("owner", "h20m"), 24, 100)
	if err != nil {
		test.Fatal(err)
	}
	var closedID string
	var closedCount int
	service.OnSessionClose(func(id string) {
		closedID = id
		closedCount++
	})

	// Stream 20 MiB of mixed CJK, emoji, and ANSI 24-bit color sequences across
	// awkward odd chunk boundaries that intentionally split UTF-8 and CSI codes.
	unit := []byte("\x1b[38;2;120;210;180m中文压测😀\x1b[0m line-payload-0123456789abcdef\r\n")
	block := bytes.Repeat(unit, 320) // ~20 KiB per write
	const targetBytes = 20 * 1024 * 1024

	// Attach mid-stream, resume via snapshot at an intentionally split UTF-8/CSI
	// boundary, and verify zero UTF-8 corruption or raw ANSI leakage.
	writerDone := make(chan error, 1)
	go func() {
		written := 0
		for written < targetBytes {
			// Split the block across a prime byte offset so both writes together
			// form valid UTF-8/ANSI while intentionally splitting sequences across
			// read boundaries.
			const splitAt = 17777
			parts := [][]byte{block}
			if written%3 == 1 && len(block) > splitAt {
				parts = [][]byte{block[:splitAt], block[splitAt:]}
			}
			for _, part := range parts {
				n, writeErr := connector.shells[0].outW.Write(part)
				if writeErr != nil {
					writerDone <- writeErr
					return
				}
				written += n
			}
		}
		// Write an intentionally split CJK + CSI suffix before closing.
		_, _ = connector.shells[0].outW.Write([]byte("TAIL-\x1b[32m完成"))
		_, err := connector.shells[0].outW.Write([]byte("标记😀\x1b[0m\r\n"))
		_ = connector.shells[0].Close()
		writerDone <- err
	}()

	// Perform multiple mid-stream detach + snapshot-resumes while 20 MiB flows.
	for round := 0; round < 3; round++ {
		time.Sleep(15 * time.Millisecond)
		snap, attachErr := session.AttachWithSnapshot()
		if attachErr != nil {
			test.Fatalf("round %d attach: %v", round, attachErr)
		}
		if len(snap.Data) > MaxSnapshotBytes+16*1024 {
			test.Fatalf("round %d snapshot too large: %d", round, len(snap.Data))
		}
		// Consume a couple of live coalesced frames, then detach again.
		readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
		offset := snap.Offset
		var live bytes.Buffer
		for i := 0; i < 2; i++ {
			chunk, nextErr := session.Stream().Next(readCtx, offset)
			if errors.Is(nextErr, io.EOF) {
				break
			}
			if nextErr != nil {
				cancelRead()
				test.Fatalf("round %d next: %v", round, nextErr)
			}
			live.Write(chunk.Data)
			offset += uint64(len(chunk.Data))
			if ackErr := session.Stream().Ack(offset); ackErr != nil {
				cancelRead()
				test.Fatalf("round %d ack: %v", round, ackErr)
			}
		}
		cancelRead()
		// Replay snapshot + live into an independent emulator and verify no garbling.
		verify := NewScreen(snap.Rows, snap.Cols, 500)
		verify.Write(snap.Data)
		verify.Write(live.Bytes())
		rendered := verify.emulator.String()
		verify.Close()
		if strings.Contains(rendered, "\ufffd") {
			test.Fatalf("round %d produced garbled UTF-8 replacement rune in screen", round)
		}
		session.Detach()
	}

	select {
	case err := <-writerDone:
		if err != nil {
			test.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		test.Fatal("20 MiB stream timed out")
	}

	// Wait for shell EOF and verify final snapshot renders the tail cleanly.
	deadline := time.Now().Add(3 * time.Second)
	for !session.Stream().Closed() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	finalSnap, err := session.AttachWithSnapshot()
	if err != nil {
		test.Fatal(err)
	}
	verify := NewScreen(finalSnap.Rows, finalSnap.Cols, 500)
	verify.Write(finalSnap.Data)
	rendered := verify.emulator.String()
	verify.Close()
	if strings.Contains(rendered, "\ufffd") {
		test.Fatalf("final 20 MiB screen contains garbled UTF-8: %q", rendered)
	}
	if !strings.Contains(rendered, "TAIL-完成标记😀") {
		test.Fatalf("final 20 MiB screen missing tail marker: %q", rendered)
	}
	// Confirm OnSessionClose runs for sessions created after hook registration.
	s2, err := service.Create(context.Background(), fakeTarget("owner", "h-hook"), 24, 80)
	if err != nil {
		test.Fatal(err)
	}
	if err := service.Remove("owner", s2.Info().ID); err != nil {
		test.Fatal(err)
	}
	if closedCount != 1 || closedID != s2.Info().ID {
		test.Fatalf("expected OnSessionClose once for %q, got count=%d id=%q", s2.Info().ID, closedCount, closedID)
	}
}

func TestServiceResumeAfterAckedIncompleteSequenceNeverFailsOffsetUnavailable(test *testing.T) {
	connector := &fakeConnector{}
	service := NewWithOptions(context.Background(), connector, Options{
		MaxSessions:  4,
		DetachTTL:    0,
		VTScrollback: 50,
	})
	defer service.Close()

	session, err := service.Create(context.Background(), fakeTarget("owner", "h-ack-tail"), 24, 80)
	if err != nil {
		test.Fatal(err)
	}
	if err := session.Attach(0); err != nil {
		test.Fatal(err)
	}
	// Write a partial CSI sequence and have the attached client ACK all the way
	// to stream.next so stream.used == 0 while screen.pending holds 7 bytes.
	partial := []byte("hello\x1b[38;2;")
	if _, err := connector.shells[0].outW.Write(partial); err != nil {
		test.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var offset uint64
	for offset < uint64(len(partial)) {
		chunk, err := session.Stream().Next(readCtx, offset)
		if err != nil {
			test.Fatal(err)
		}
		offset += uint64(len(chunk.Data))
		if err := session.Stream().Ack(offset); err != nil {
			test.Fatal(err)
		}
	}
	session.Detach()

	// Re-attaching via ?resume=1 must align snapshot.Offset with stream.base
	// and never return ErrOffsetUnavailable on Stream.Next(snapshot.Offset).
	snap, err := session.AttachWithSnapshot()
	if err != nil {
		test.Fatalf("AttachWithSnapshot failed: %v", err)
	}
	if snap.Offset != offset {
		test.Fatalf("expected snapshot.Offset == %d when stream.used == 0, got %d", offset, snap.Offset)
	}
	// Subsequent output must stream cleanly from snap.Offset.
	if _, err := connector.shells[0].outW.Write([]byte("1;2mWORLD\r\n")); err != nil {
		test.Fatal(err)
	}
	chunk, err := session.Stream().Next(readCtx, snap.Offset)
	if err != nil {
		test.Fatalf("Stream.Next after resume failed: %v", err)
	}
	if !bytes.Contains(chunk.Data, []byte("WORLD")) {
		test.Fatalf("unexpected live chunk after resume: %q", chunk.Data)
	}
}
