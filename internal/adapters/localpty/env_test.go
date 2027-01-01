package localpty

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestBuildLocalEnvOverridesTerminalVars(test *testing.T) {
	base := []string{"PATH=/usr/bin", "Term=dumb", "COLORTERM=24bit", "TERM=vt100", "colorterm=none", "HOME=/home/u"}

	unixEnv := buildLocalEnv(base, false)
	wantUnix := []string{"PATH=/usr/bin", "Term=dumb", "colorterm=none", "HOME=/home/u", "TERM=xterm-256color", "COLORTERM=truecolor"}
	if !slices.Equal(unixEnv, wantUnix) {
		test.Fatalf("unix env = %v, want %v", unixEnv, wantUnix)
	}

	winEnv := buildLocalEnv(base, true)
	wantWin := []string{"PATH=/usr/bin", "HOME=/home/u", "TERM=xterm-256color", "COLORTERM=truecolor"}
	if !slices.Equal(winEnv, wantWin) {
		test.Fatalf("windows env = %v, want %v", winEnv, wantWin)
	}
}

func TestClampConPTYCoord(test *testing.T) {
	if x, y := clampConPTYCoord(24, 80); x != 80 || y != 24 {
		test.Fatalf("got (%d, %d), want (80, 24)", x, y)
	}
	if x, y := clampConPTYCoord(0, -5); x != 80 || y != 24 {
		test.Fatalf("non-positive fallback got (%d, %d), want (80, 24)", x, y)
	}
	if x, y := clampConPTYCoord(40000, 50000); x != 32767 || y != 32767 {
		test.Fatalf("overflow clamp got (%d, %d), want (32767, 32767)", x, y)
	}
}

func TestWindowsShellArgs(test *testing.T) {
	for _, shell := range []string{`C:\Program Files\PowerShell\7\pwsh.exe`, `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, "PWSH.EXE"} {
		if got := windowsShellArgs(shell); !slices.Equal(got, []string{"-NoLogo"}) {
			test.Fatalf("windowsShellArgs(%q) = %v, want [-NoLogo]", shell, got)
		}
	}
	for _, shell := range []string{`C:\Windows\System32\cmd.exe`, `C:\Program Files\Git\bin\bash.exe`} {
		if got := windowsShellArgs(shell); len(got) != 0 {
			test.Fatalf("windowsShellArgs(%q) = %v, want empty", shell, got)
		}
	}
}

func TestEncodeWindowsEnvBlock(test *testing.T) {
	block, err := encodeWindowsEnvBlock([]string{
		"TERM=xterm-256color",
		"alpha=1",
		"=C:=C:\\Users\\demo",
		"Beta=中文",
	})
	if err != nil {
		test.Fatalf("encodeWindowsEnvBlock failed: %v", err)
	}
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		test.Fatalf("expected double-NUL termination, got tail %v", block[max(0, len(block)-4):])
	}
	decoded := string(utf16.Decode(block[:len(block)-2]))
	parts := strings.Split(decoded, "\x00")
	want := []string{"=C:=C:\\Users\\demo", "alpha=1", "Beta=中文", "TERM=xterm-256color"}
	if !slices.Equal(parts, want) {
		test.Fatalf("decoded env entries = %v, want %v", parts, want)
	}

	empty, err := encodeWindowsEnvBlock(nil)
	if err != nil || !slices.Equal(empty, []uint16{0, 0}) {
		test.Fatalf("empty env block = %v, err=%v", empty, err)
	}

	if _, err := encodeWindowsEnvBlock([]string{"BAD=a\x00b"}); err == nil {
		test.Fatal("expected error for entry containing NUL byte")
	}
}
