//go:build !windows

package sshtransport

import (
	"os/exec"
	"syscall"
	"time"
)

func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func configureHiddenChild(_ *exec.Cmd) {}

func signalProcessGroupTerm(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if syscall.Kill(-pid, syscall.SIGTERM) != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
}

func killProcessGroupAfterGrace(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if exited != nil && grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-exited:
			return
		case <-timer.C:
		}
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	pid := cmd.Process.Pid
	if syscall.Kill(-pid, syscall.SIGKILL) != nil {
		_ = cmd.Process.Kill()
	}
}

func terminateProcessGroup(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	signalProcessGroupTerm(cmd)
	killProcessGroupAfterGrace(cmd, exited, grace)
}
