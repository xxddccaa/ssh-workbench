//go:build !windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDaemonStartupTimeoutHelper(test *testing.T) {
	if os.Getenv("SSHW_TEST_DAEMON_HANG") != "1" || os.Getenv(daemonChildEnv) != "1" {
		return
	}
	if os.Getenv("SSHW_TEST_DAEMON_IGNORE_TERM") == "1" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func testDaemonStartupTimeout(t *testing.T, ignoreTerm bool) {
	t.Helper()
	previousTimeout := daemonReadyTimeout
	daemonReadyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { daemonReadyTimeout = previousTimeout })
	previousGrace := daemonTerminateGrace
	daemonTerminateGrace = 200 * time.Millisecond
	t.Cleanup(func() { daemonTerminateGrace = previousGrace })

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

func TestTerminateDaemonProcessReclaimsChild(test *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		test.Fatal(err)
	}
	if err := terminateDaemonProcess(cmd); err != nil {
		test.Fatalf("terminateDaemonProcess failed: %v", err)
	}
	if cmd.ProcessState == nil {
		test.Fatal("child process was not reaped")
	}
	if killErr := exec.Command("kill", "-0", strconv.Itoa(cmd.Process.Pid)).Run(); killErr == nil {
		test.Fatalf("child process %d still alive after reclamation", cmd.Process.Pid)
	}
}
