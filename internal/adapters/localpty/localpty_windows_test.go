//go:build windows

package localpty

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestOpenCommandLifecycleAndResize(test *testing.T) {
	if !Supported() {
		test.Skip("ConPTY unsupported on this Windows version")
	}
	if DefaultShell() == "" {
		test.Fatal("expected non-empty DefaultShell on Windows")
	}
	shell, err := OpenCommand(context.Background(), "cmd.exe", nil, 28, 100)
	if err != nil {
		test.Fatalf("open local conpty: %v", err)
	}
	defer shell.Close()

	if err := shell.Resize(40, 120); err != nil {
		test.Fatalf("resize conpty: %v", err)
	}
	var output bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&output, shell.Stdout())
	}()
	if _, err := io.WriteString(shell.Input(), "echo local-pty-ok & exit 0\r\n"); err != nil {
		test.Fatalf("write command: %v", err)
	}

	exit := shell.Wait()
	if exit.Code == nil || *exit.Code != 0 {
		test.Fatalf("unexpected exit: %+v", exit)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		test.Fatal("timed out waiting for conpty stdout")
	}
	if !strings.Contains(output.String(), "local-pty-ok") {
		test.Fatalf("missing expected output: %q", output.String())
	}
}

func TestOpenCommandCloseTerminatesRunningShell(test *testing.T) {
	if !Supported() {
		test.Skip("ConPTY unsupported on this Windows version")
	}
	shell, err := OpenCommand(context.Background(), "cmd.exe", nil, 24, 80)
	if err != nil {
		test.Fatalf("open local conpty: %v", err)
	}
	if _, err := io.WriteString(shell.Input(), "echo hello-pty\r\n"); err != nil {
		_ = shell.Close()
		test.Fatalf("write input: %v", err)
	}
	buf := make([]byte, 1024)
	deadline := time.Now().Add(4 * time.Second)
	var collected string
	for time.Now().Before(deadline) {
		n, readErr := shell.Stdout().Read(buf)
		if n > 0 {
			collected += string(buf[:n])
			if strings.Contains(collected, "hello-pty") {
				break
			}
		}
		if readErr != nil {
			break
		}
	}
	if !strings.Contains(collected, "hello-pty") {
		_ = shell.Close()
		test.Fatalf("expected echoed input, got %q", collected)
	}
	waited := make(chan struct{})
	go func() {
		shell.Wait()
		close(waited)
	}()
	if err := shell.Close(); err != nil {
		test.Fatalf("close shell: %v", err)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		test.Fatal("shell did not exit after Close")
	}
}

func TestOpenCommandCloseWithoutWaitReapsPromptly(test *testing.T) {
	if !Supported() {
		test.Skip("ConPTY unsupported on this Windows version")
	}
	shell, err := OpenCommand(context.Background(), "cmd.exe", []string{"/C", "ping -n 30 127.0.0.1 >nul"}, 24, 80)
	if err != nil {
		test.Fatalf("open local conpty: %v", err)
	}
	started := time.Now()
	if err := shell.Close(); err != nil {
		test.Fatalf("close shell: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		test.Fatalf("Close took too long (%s)", elapsed)
	}
	_ = shell.Wait()
}
