package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func buildTestBinary(test *testing.T) string {
	test.Helper()
	binDir := test.TempDir()
	binary := filepath.Join(binDir, "sshw")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", binary, ".")
	if output, err := cmd.CombinedOutput(); err != nil {
		test.Fatalf("build test binary: %v\n%s", err, output)
	}
	return binary
}

func shortTempDir(test *testing.T) string {
	test.Helper()
	// Keep Unix socket path under macOS sun_path (104 bytes).
	dir, err := os.MkdirTemp("", "sshw-cli-*")
	if err != nil {
		test.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.RemoveAll(dir)
		test.Fatal(err)
	}
	test.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func freePort(test *testing.T) int {
	test.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	_, portText, _ := net.SplitHostPort(listener.Addr().String())
	port, err := strconv.Atoi(portText)
	if err != nil {
		test.Fatal(err)
	}
	return port
}

func TestDaemonLifecycleReuseAndPortFallback(test *testing.T) {
	binary := buildTestBinary(test)
	home := shortTempDir(test)
	dataDir := filepath.Join(shortTempDir(test), "d")

	runCLI := func(args ...string) (string, error) {
		cmd := exec.Command(binary, args...)
		cmd.Env = append(filteredEnv(os.Environ(), "HOME", "USERPROFILE", "SSH_AUTH_SOCK", daemonChildEnv), "HOME="+home, "USERPROFILE="+home, "SSH_AUTH_SOCK=")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	blocker := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		http.NotFound(response, nil)
	}))
	defer blocker.Close()
	_, blockerPortText, _ := net.SplitHostPort(blocker.Listener.Addr().String())
	blockerPort, _ := strconv.Atoi(blockerPortText)

	// Starting on a port occupied by a non-sshw app should advance and daemonize.
	startOut, err := runCLI("--listen", fmt.Sprintf("127.0.0.1:%d", blockerPort), "--data-dir", dataDir, "--no-browser")
	if err != nil {
		test.Fatalf("start daemon failed: %v\n%s", err, startOut)
	}
	test.Cleanup(func() { _, _ = runCLI("stop", "--data-dir", dataDir) })
	if !strings.Contains(startOut, "已在后台运行") || !strings.Contains(startOut, "已自动切换") {
		test.Fatalf("unexpected start output:\n%s", startOut)
	}

	var activeOrigin string
	for line := range strings.SplitSeq(startOut, "\n") {
		if after, ok := strings.CutPrefix(line, "Open: "); ok {
			activeOrigin = strings.TrimSpace(after)
			break
		}
	}
	if activeOrigin == "" || activeOrigin == "http://127.0.0.1:"+blockerPortText {
		test.Fatalf("expected switched origin, got %q from:\n%s", activeOrigin, startOut)
	}

	// Second invocation with the same data-dir should reuse the running daemon.
	secondOut, err := runCLI("--data-dir", dataDir, "--no-browser")
	if err != nil {
		test.Fatalf("second run failed: %v\n%s", err, secondOut)
	}
	if !strings.Contains(secondOut, "已在后台运行") || !strings.Contains(secondOut, activeOrigin) {
		test.Fatalf("second run did not reuse running server:\n%s", secondOut)
	}

	// Status command should report the active daemon.
	statusOut, err := runCLI("status", "--data-dir", dataDir)
	if err != nil {
		test.Fatalf("status failed: %v\n%s", err, statusOut)
	}
	if !strings.Contains(statusOut, activeOrigin) {
		test.Fatalf("status missing origin %q:\n%s", activeOrigin, statusOut)
	}

	// A different data-dir targeting the sshw port should detect sshw and reuse without switching ports.
	otherDir := filepath.Join(shortTempDir(test), "d2")
	activeHostPort := strings.TrimPrefix(activeOrigin, "http://")
	reuseOut, err := runCLI("--listen", activeHostPort, "--data-dir", otherDir, "--no-browser")
	if err != nil {
		test.Fatalf("reuse by port probe failed: %v\n%s", err, reuseOut)
	}
	if !strings.Contains(reuseOut, "直接复用") || !strings.Contains(reuseOut, activeOrigin) {
		test.Fatalf("expected direct reuse without port switch:\n%s", reuseOut)
	}

	// Stop command should shut down the background server cleanly.
	stopOut, err := runCLI("stop", "--data-dir", dataDir)
	if err != nil {
		test.Fatalf("stop failed: %v\n%s", err, stopOut)
	}
	if !strings.Contains(stopOut, "已停止") {
		test.Fatalf("unexpected stop output:\n%s", stopOut)
	}

	if _, err := runCLI("status", "--data-dir", dataDir); err == nil {
		test.Fatal("expected status to fail after stop")
	}

	// Clean free port should bind without port fallback.
	port := freePort(test)
	freshDir := filepath.Join(shortTempDir(test), "d3")
	freshOut, err := runCLI("--listen", fmt.Sprintf("127.0.0.1:%d", port), "--data-dir", freshDir, "--no-browser")
	if err != nil {
		test.Fatalf("clean start failed: %v\n%s", err, freshOut)
	}
	test.Cleanup(func() { _, _ = runCLI("stop", "--data-dir", freshDir) })
	expected := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !strings.Contains(freshOut, expected) || strings.Contains(freshOut, "已自动切换") {
		test.Fatalf("expected clean start on %s without fallback:\n%s", expected, freshOut)
	}
}

func TestFormatReadyURLForOutput(test *testing.T) {
	raw := "http://127.0.0.1:8622/#bootstrap=AbC123_-token"
	redacted := "http://127.0.0.1:8622/#bootstrap=[REDACTED]"
	cases := []struct {
		name          string
		isDaemonChild bool
		isTerminal    bool
		want          string
	}{
		{name: "daemon child with tty", isDaemonChild: true, isTerminal: true, want: redacted},
		{name: "daemon child non-tty", isDaemonChild: true, isTerminal: false, want: redacted},
		{name: "foreground non-tty", isDaemonChild: false, isTerminal: false, want: redacted},
		{name: "foreground tty", isDaemonChild: false, isTerminal: true, want: raw},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			if got := formatReadyURLForOutput(raw, tc.isDaemonChild, tc.isTerminal); got != tc.want {
				test.Fatalf("formatReadyURLForOutput(%q, %v, %v) = %q, want %q", raw, tc.isDaemonChild, tc.isTerminal, got, tc.want)
			}
		})
	}
}

func TestAuthDaemonRedactsBootstrapTokenInLog(test *testing.T) {
	binary := buildTestBinary(test)
	home := shortTempDir(test)
	dataDir := filepath.Join(shortTempDir(test), "auth")
	port := freePort(test)

	runCLI := func(args ...string) (string, error) {
		cmd := exec.Command(binary, args...)
		cmd.Env = append(filteredEnv(os.Environ(), "HOME", "USERPROFILE", "SSH_AUTH_SOCK", daemonChildEnv), "HOME="+home, "USERPROFILE="+home, "SSH_AUTH_SOCK=")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	startOut, err := runCLI("--listen", fmt.Sprintf("127.0.0.1:%d", port), "--data-dir", dataDir, "--auth", "--no-browser")
	if err != nil {
		test.Fatalf("start auth daemon failed: %v\n%s", err, startOut)
	}
	test.Cleanup(func() { _, _ = runCLI("stop", "--data-dir", dataDir) })

	var openURL string
	for line := range strings.SplitSeq(startOut, "\n") {
		if after, ok := strings.CutPrefix(line, "Open: "); ok {
			openURL = strings.TrimSpace(after)
			break
		}
	}
	if !strings.Contains(openURL, "#bootstrap=[REDACTED]") {
		test.Fatalf("expected redacted bootstrap URL in non-TTY parent output, got %q from:\n%s", openURL, startOut)
	}
	if bootstrapTokenLeaked(startOut) {
		test.Fatalf("non-TTY parent output leaked plaintext bootstrap token:\n%s", startOut)
	}

	logBytes, err := os.ReadFile(filepath.Join(dataDir, "sshw.log"))
	if err != nil {
		test.Fatalf("read daemon log: %v", err)
	}
	logText := string(logBytes)
	if bootstrapTokenLeaked(logText) {
		test.Fatalf("daemon log leaked plaintext bootstrap token:\n%s", logText)
	}
	if !strings.Contains(logText, "#bootstrap=[REDACTED]") {
		test.Fatalf("expected redacted bootstrap marker in daemon log:\n%s", logText)
	}

	reopenOut, err := runCLI("--data-dir", dataDir, "--auth", "--no-browser")
	if err != nil {
		test.Fatalf("reopen auth daemon failed: %v\n%s", err, reopenOut)
	}
	if !strings.Contains(reopenOut, "已在后台运行") || !strings.Contains(reopenOut, "#bootstrap=[REDACTED]") {
		test.Fatalf("expected redacted bootstrap URL from running server, got:\n%s", reopenOut)
	}
	if bootstrapTokenLeaked(reopenOut) {
		test.Fatalf("tryOpenRunningServer non-TTY output leaked plaintext bootstrap token:\n%s", reopenOut)
	}

	stopOut, err := runCLI("stop", "--data-dir", dataDir)
	if err != nil {
		test.Fatalf("stop auth daemon failed: %v\n%s", err, stopOut)
	}
}

func bootstrapTokenLeaked(output string) bool {
	const marker = "#bootstrap="
	for {
		index := strings.Index(output, marker)
		if index < 0 {
			return false
		}
		output = output[index+len(marker):]
		if output != "" && output[0] != '[' {
			return true
		}
	}
}

func TestDaemonStartupTimeoutHelper(test *testing.T) {
	if os.Getenv("SSHW_TEST_DAEMON_HANG") != "1" || os.Getenv(daemonChildEnv) != "1" {
		return
	}
	if os.Getenv("SSHW_TEST_DAEMON_IGNORE_TERM") == "1" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func testDaemonStartupTimeout(t *testing.T, ignoreTerm bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("daemon startup timeout reclamation relies on Unix signals")
	}
	t.Setenv("SSHW_TEST_DAEMON_READY_TIMEOUT", "300ms")
	t.Setenv("SSHW_TEST_DAEMON_TERMINATE_GRACE", "200ms")
	t.Setenv("SSHW_TEST_DAEMON_HANG", "1")
	ignoreValue := "0"
	if ignoreTerm {
		ignoreValue = "1"
	}
	t.Setenv("SSHW_TEST_DAEMON_IGNORE_TERM", ignoreValue)
	dataDir := filepath.Join(shortTempDir(t), "timeout")
	_, pid, logPath, err := spawnDaemon(dataDir, []string{"-test.run=TestDaemonStartupTimeoutHelper"})
	if err == nil {
		t.Fatal("expected readiness timeout error")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("unexpected timeout error: %v", err)
	}
	if !strings.Contains(err.Error(), "已回收子进程") {
		t.Fatalf("timeout error should confirm child reclamation: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("expected child pid, got %d", pid)
	}
	if logPath == "" {
		t.Fatal("expected log path")
	}
	if killErr := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); killErr == nil {
		t.Fatalf("child process %d still alive after timeout returned", pid)
	}
}

func TestDaemonStartupTimeoutTerminatesChild(test *testing.T) {
	testDaemonStartupTimeout(test, false)
}

func TestDaemonStartupTimeoutKillsSIGTERMResistantChild(test *testing.T) {
	testDaemonStartupTimeout(test, true)
}
