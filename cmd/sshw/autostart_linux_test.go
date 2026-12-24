//go:build linux

package main

import (
	"strings"
	"testing"
)

func TestRenderSystemdUnitQuotesPaths(t *testing.T) {
	spec := autostartSpec{
		Executable: "/home/me/bin/sshw",
		Arguments: []string{
			"serve",
			"--listen", "127.0.0.1:8622",
			"--data-dir", "/home/me/My Data",
		},
		DataDir: "/home/me/My Data",
		Environment: map[string]string{
			"PATH":  "/usr/bin:/bin",
			"SHELL": "/bin/zsh",
		},
	}
	data, err := renderSystemdUnit(spec, "/home/me")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		`ExecStart=/home/me/bin/sshw serve --listen 127.0.0.1:8622 --data-dir "/home/me/My Data" --foreground --no-browser`,
		`WorkingDirectory=/home/me`,
		`Environment=PATH=/usr/bin:/bin`,
		`Environment=SHELL=/bin/zsh`,
		`WantedBy=default.target`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("unit missing %q:\n%s", want, text)
		}
	}
}

func TestSystemdQuoteArgument(t *testing.T) {
	cases := map[string]string{
		"plain":        "plain",
		"with space":   `"with space"`,
		"a$b":          `"a$$b"`,
		"100%":         `"100%%"`,
		"":             `""`,
		`quote"inside`: `"quote\"inside"`,
	}
	for input, want := range cases {
		if got := systemdQuoteArgument(input); got != want {
			t.Fatalf("systemdQuoteArgument(%q) = %q, want %q", input, got, want)
		}
	}
}
