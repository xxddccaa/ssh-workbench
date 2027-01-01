//go:build windows

package sshtransport

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestConfigureWindowsSubprocessHidesConsoleWindow(test *testing.T) {
	relayCmd := exec.Command("ssh", "-V")
	configureChildProcessGroup(relayCmd)
	if relayCmd.SysProcAttr == nil {
		test.Fatal("expected SysProcAttr to be set for child process group")
	}
	if !relayCmd.SysProcAttr.HideWindow {
		test.Fatal("expected HideWindow=true for child process group")
	}
	if relayCmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		test.Fatalf("expected CREATE_NO_WINDOW in CreationFlags, got 0x%x", relayCmd.SysProcAttr.CreationFlags)
	}
	if relayCmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
		test.Fatalf("expected CREATE_NEW_PROCESS_GROUP in CreationFlags, got 0x%x", relayCmd.SysProcAttr.CreationFlags)
	}
	if relayCmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS != 0 {
		test.Fatalf("CREATE_NO_WINDOW must not be combined with DETACHED_PROCESS: 0x%x", relayCmd.SysProcAttr.CreationFlags)
	}

	probeCmd := exec.Command("git", "--version")
	configureHiddenChild(probeCmd)
	if probeCmd.SysProcAttr == nil || !probeCmd.SysProcAttr.HideWindow {
		test.Fatal("expected HideWindow=true for hidden child command")
	}
	if probeCmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		test.Fatalf("expected CREATE_NO_WINDOW for hidden child command, got 0x%x", probeCmd.SysProcAttr.CreationFlags)
	}
}
