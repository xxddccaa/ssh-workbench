package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sshworkbench/internal/bootstrap"
)

func TestBuildAutostartSpecIncludesConfiguredFlags(t *testing.T) {
	directory := t.TempDir()
	config := bootstrap.Config{
		Listen:          "0.0.0.0:9000",
		DataDir:         directory,
		Auth:            true,
		AllowAgent:      true,
		DisableLocalSSH: true,
		MaxTerminals:    0,
		SessionTTL:      30 * time.Minute,
		VTScrollback:    500,
	}
	spec, err := buildAutostartSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(spec.Executable) {
		t.Fatalf("executable is not absolute: %s", spec.Executable)
	}
	want := []string{
		"serve",
		"--listen", "0.0.0.0:9000",
		"--data-dir", directory,
		"--auth",
		"--allow-agent",
		"--no-local-ssh",
		"--max-terminals", "0",
		"--session-ttl", "30m0s",
		"--vt-scrollback", "500",
	}
	if strings.Join(spec.Arguments, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("arguments mismatch:\n got: %q\nwant: %q", spec.Arguments, want)
	}
	programArguments := autostartProgramArguments(spec, true)
	tail := programArguments[len(programArguments)-2:]
	if tail[0] != "--foreground" || tail[1] != "--no-browser" {
		t.Fatalf("expected foreground and no-browser flags, got %q", tail)
	}
	backgroundArguments := autostartProgramArguments(spec, false)
	if backgroundArguments[len(backgroundArguments)-1] != "--no-browser" {
		t.Fatalf("expected trailing --no-browser, got %q", backgroundArguments)
	}
}

func TestBuildAutostartSpecResolvesRemotePaths(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	config := bootstrap.Config{
		Listen:  "0.0.0.0:443",
		DataDir: "relative-data",
		Remote:  true,
		Origin:  "https://example.com",
		TLSCert: "cert.pem",
		TLSKey:  "key.pem",
	}
	spec, err := buildAutostartSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	if spec.DataDir != filepath.Join(workingDirectory, "relative-data") {
		t.Fatalf("unexpected data directory: %s", spec.DataDir)
	}
	want := []string{
		"--remote",
		"--origin", "https://example.com",
		"--tls-cert", filepath.Join(workingDirectory, "cert.pem"),
		"--tls-key", filepath.Join(workingDirectory, "key.pem"),
	}
	joined := strings.Join(spec.Arguments, "\x00")
	if !strings.Contains(joined, strings.Join(want, "\x00")) {
		t.Fatalf("remote flags missing: %q", spec.Arguments)
	}
}

func TestBuildWindowsCommandLineQuotesArguments(t *testing.T) {
	line := buildWindowsCommandLine([]string{
		`C:\Program Files\sshw\sshw.exe`,
		"serve",
		"--data-dir",
		`C:\Users\Me\App Data`,
		`a"b`,
		`C:\path\`,
		`C:\Program Files\`,
		"",
	})
	want := `"C:\Program Files\sshw\sshw.exe" serve --data-dir "C:\Users\Me\App Data" "a\"b" C:\path\ "C:\Program Files\\" ""`
	if line != want {
		t.Fatalf("windows command line mismatch:\n got: %s\nwant: %s", line, want)
	}
}

func TestBuildAutostartSpecRejectsControlCharacters(t *testing.T) {
	directory := t.TempDir()
	cases := []struct {
		name  string
		setup func(*testing.T) bootstrap.Config
	}{
		{
			name: "newline in listen address",
			setup: func(*testing.T) bootstrap.Config {
				return bootstrap.Config{Listen: "127.0.0.1:8622\nExecStartPre=/bin/sh", DataDir: directory}
			},
		},
		{
			name: "carriage return in data directory",
			setup: func(*testing.T) bootstrap.Config {
				return bootstrap.Config{Listen: "127.0.0.1:8622", DataDir: filepath.Join(directory, "bad\rname")}
			},
		},
		{
			name: "nul in remote origin",
			setup: func(*testing.T) bootstrap.Config {
				return bootstrap.Config{
					Listen:  "127.0.0.1:8622",
					DataDir: directory,
					Remote:  true,
					Origin:  "https://example.com/\x00",
					TLSCert: "cert.pem",
					TLSKey:  "key.pem",
				}
			},
		},
		{
			name: "newline in environment value",
			setup: func(t *testing.T) bootstrap.Config {
				t.Setenv("PATH", "/usr/bin\nmalicious")
				return bootstrap.Config{Listen: "127.0.0.1:8622", DataDir: directory}
			},
		},
		{
			name: "carriage return in shell environment",
			setup: func(t *testing.T) bootstrap.Config {
				t.Setenv("SHELL", "/bin/zsh\rbad")
				return bootstrap.Config{Listen: "127.0.0.1:8622", DataDir: directory}
			},
		},
		{
			name: "trailing newline in PATH environment",
			setup: func(t *testing.T) bootstrap.Config {
				t.Setenv("PATH", "/usr/bin:/bin\n")
				return bootstrap.Config{Listen: "127.0.0.1:8622", DataDir: directory}
			},
		},
		{
			name: "leading carriage return in SHELL environment",
			setup: func(t *testing.T) bootstrap.Config {
				t.Setenv("SHELL", "\r/bin/zsh")
				return bootstrap.Config{Listen: "127.0.0.1:8622", DataDir: directory}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := buildAutostartSpec(testCase.setup(t)); err == nil {
				t.Fatal("expected control characters to be rejected")
			}
		})
	}
}

func TestValidateAutostartSpecRejectsEnvironmentKeysAndNUL(t *testing.T) {
	valid := autostartSpec{
		Executable:  "/usr/local/bin/sshw",
		Arguments:   []string{"serve", "--listen", "127.0.0.1:8622"},
		DataDir:     "/tmp/ssh-workbench",
		Environment: map[string]string{"PATH": "/usr/bin:/bin"},
	}
	if err := validateAutostartSpec(valid); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	for _, value := range []string{"bad\nkey", "bad\rkey", "bad\x00key"} {
		spec := valid
		spec.Environment = map[string]string{value: "ok"}
		if err := validateAutostartSpec(spec); err == nil {
			t.Fatalf("environment key %q was accepted", value)
		}
	}
	for _, value := range []string{"bad\nvalue", "bad\rvalue", "bad\x00value"} {
		spec := valid
		spec.Environment = map[string]string{"PATH": value}
		if err := validateAutostartSpec(spec); err == nil {
			t.Fatalf("environment value %q was accepted", value)
		}
	}
}
