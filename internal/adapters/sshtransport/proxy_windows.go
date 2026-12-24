//go:build windows

package sshtransport

import (
	"os/exec"
	"time"
)

func configureChildProcessGroup(_ *exec.Cmd) {}

func signalProcessGroupTerm(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func killProcessGroupAfterGrace(cmd *exec.Cmd, exited <-chan struct{}, _ time.Duration) {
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
	_ = cmd.Process.Kill()
}

func terminateProcessGroup(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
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
