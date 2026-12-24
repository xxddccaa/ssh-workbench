//go:build darwin

package main

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRenderLaunchAgentPlist(t *testing.T) {
	spec := autostartSpec{
		Executable: "/Applications/My App/sshw",
		Arguments: []string{
			"serve",
			"--listen", "127.0.0.1:8622",
			"--data-dir", "/Users/me/Library/Application Support/ssh-workbench",
		},
		DataDir: "/Users/me/Library/Application Support/ssh-workbench",
		Environment: map[string]string{
			"PATH":  "/opt/homebrew/bin:/usr/bin",
			"SHELL": "/bin/zsh",
		},
	}
	data, err := renderLaunchAgentPlist(spec, "/Users/me")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"<string>com.sshworkbench.sshw</string>",
		"<string>/Applications/My App/sshw</string>",
		"<string>--foreground</string>",
		"<string>--no-browser</string>",
		"<string>/Users/me</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		"<string>/Users/me/Library/Application Support/ssh-workbench/sshw.log</string>",
		"<key>PATH</key>",
		"<string>/bin/zsh</string>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("plist missing %q:\n%s", want, text)
		}
	}
	decoder := xml.NewDecoder(strings.NewReader(text))
	for {
		if _, err := decoder.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("plist is not well-formed XML: %v", err)
		}
	}
}

func TestParseLaunchdPID(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   int
	}{
		{name: "dictionary", output: "{\n\t\"PID\" = 5678;\n};", want: 5678},
		{name: "print", output: "gui/501/com.sshworkbench.sshw = {\n\tpid = 4321\n}", want: 4321},
		{name: "legacy", output: "1234\t0\tcom.sshworkbench.sshw", want: 1234},
		{name: "not running legacy", output: "-\t0\tcom.sshworkbench.sshw", want: 0},
		{name: "not running dictionary", output: "{\n\t\"LastExitStatus\" = 0;\n};", want: 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := parseLaunchdPID(testCase.output); got != testCase.want {
				t.Fatalf("parseLaunchdPID(%q) = %d, want %d", testCase.output, got, testCase.want)
			}
		})
	}
}
