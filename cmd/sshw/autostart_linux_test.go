//go:build linux

package main

import (
	"os"
	"path/filepath"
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
		"line1\nline2": `"line1\nline2"`,
		"carriage\r":   `"carriage\r"`,
		"nul\x00byte":  `"nul\x00byte"`,
	}
	for input, want := range cases {
		if got := systemdQuoteArgument(input); got != want {
			t.Fatalf("systemdQuoteArgument(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRenderSystemdUnitRejectsControlCharacters(t *testing.T) {
	base := autostartSpec{
		Executable:  "/home/me/bin/sshw",
		Arguments:   []string{"serve", "--listen", "127.0.0.1:8622"},
		DataDir:     "/home/me/.local/share/ssh-workbench",
		Environment: map[string]string{"PATH": "/usr/bin:/bin"},
	}
	cases := []struct {
		name string
		spec autostartSpec
		home string
	}{
		{
			name: "newline in argument",
			spec: func() autostartSpec {
				spec := base
				spec.Arguments = []string{"serve", "--listen", "127.0.0.1:8622\nExecStartPre=/bin/sh"}
				return spec
			}(),
			home: "/home/me",
		},
		{
			name: "carriage return in environment value",
			spec: func() autostartSpec {
				spec := base
				spec.Environment = map[string]string{"PATH": "/usr/bin\r/bin"}
				return spec
			}(),
			home: "/home/me",
		},
		{
			name: "nul in environment key",
			spec: func() autostartSpec {
				spec := base
				spec.Environment = map[string]string{"PA\x00TH": "/usr/bin"}
				return spec
			}(),
			home: "/home/me",
		},
		{
			name: "newline in working directory",
			spec: base,
			home: "/home/me\nbad",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := renderSystemdUnit(testCase.spec, testCase.home); err == nil {
				t.Fatal("expected control characters to be rejected")
			}
		})
	}
}

func TestWriteSystemdUnitFileUsesPrivatePermissions(t *testing.T) {
	directory := t.TempDir()
	unitPath := filepath.Join(directory, "sshw.service")
	content := []byte("[Unit]\nDescription=SSH Workbench\n")
	if err := writeSystemdUnitFile(unitPath, content); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("unit file mode = %o, want 600", mode)
	}
	got, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("unit content = %q, want %q", got, content)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sshw.service" {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}
