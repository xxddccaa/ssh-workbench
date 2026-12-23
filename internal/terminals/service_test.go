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

	// Write > 10 MiB (larger than Stream BufferLimit of 8 MiB) while detached.
	// Use 16 KiB chunks so the test measures overflow backpressure rather than
	// 100k+ individual io.Pipe round-trips under -race on slower CI runners.
	line := strings.Repeat("x", 90) + " TAIL-OLD\r\n"
	chunk := []byte(strings.Repeat(line, 160))
	written := 0
	done := make(chan error, 1)
	go func() {
		for written < 10*1024*1024 {
			n, err := connector.shells[0].outW.Write(chunk)
			if err != nil {
				done <- err
				return
			}
			written += n
		}
		_, err := connector.shells[0].outW.Write([]byte("LATEST-MARKER-AFTER-DETACH\r\n"))
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			test.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		test.Fatal("detached large output blocked remote stdout")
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
