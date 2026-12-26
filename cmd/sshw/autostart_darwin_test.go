//go:build darwin

package main

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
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

func TestRenderLaunchAgentPlistRejectsControlCharacters(t *testing.T) {
	base := autostartSpec{
		Executable:  "/Applications/sshw",
		Arguments:   []string{"serve", "--listen", "127.0.0.1:8622"},
		DataDir:     "/Users/me/Library/Application Support/ssh-workbench",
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
				spec.Arguments = []string{"serve", "--listen", "127.0.0.1:8622\nbad"}
				return spec
			}(),
			home: "/Users/me",
		},
		{
			name: "carriage return in environment value",
			spec: func() autostartSpec {
				spec := base
				spec.Environment = map[string]string{"PATH": "/usr/bin\r/bin"}
				return spec
			}(),
			home: "/Users/me",
		},
		{
			name: "nul in home directory",
			spec: base,
			home: "/Users/me\x00evil",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := renderLaunchAgentPlist(testCase.spec, testCase.home); err == nil {
				t.Fatal("expected control characters to be rejected")
			}
		})
	}
}

func TestEnsurePrivateLogFile(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "missing-parent", "sshw.log")
	if err := ensurePrivateLogFile(nested); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(nested)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("created log mode = %o, want 600", mode)
	}

	existing := filepath.Join(root, "existing.log")
	if err := os.WriteFile(existing, []byte("keep-log-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateLogFile(existing); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("tightened log mode = %o, want 600", mode)
	}
	content, err := os.ReadFile(existing)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "keep-log-content" {
		t.Fatalf("log content changed: %q", content)
	}

	readOnly := filepath.Join(root, "readonly.log")
	if err := os.WriteFile(readOnly, []byte("readonly-log-content"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnly, 0400); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateLogFile(readOnly); err != nil {
		t.Fatalf("tighten read-only log failed: %v", err)
	}
	info, err = os.Stat(readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("read-only log mode = %o, want 600", mode)
	}
	content, err = os.ReadFile(readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "readonly-log-content" {
		t.Fatalf("read-only log content changed: %q", content)
	}

	writeOnly := filepath.Join(root, "writeonly.log")
	if err := os.WriteFile(writeOnly, []byte("writeonly-log-content"), 0200); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writeOnly, 0200); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateLogFile(writeOnly); err != nil {
		t.Fatalf("tighten write-only log failed: %v", err)
	}
	info, err = os.Stat(writeOnly)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("write-only log mode = %o, want 600", mode)
	}
	content, err = os.ReadFile(writeOnly)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "writeonly-log-content" {
		t.Fatalf("write-only log content changed: %q", content)
	}

	symlinkTarget := filepath.Join(root, "symlink-target.log")
	if err := os.WriteFile(symlinkTarget, []byte("symlink-target-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(symlinkTarget, 0644); err != nil {
		t.Fatal(err)
	}
	symlinkLog := filepath.Join(root, "sshw.log")
	if err := os.Symlink(symlinkTarget, symlinkLog); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateLogFile(symlinkLog); err == nil {
		t.Fatal("expected symbolic link log path to be rejected")
	}
	info, err = os.Lstat(symlinkLog)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("log path is no longer a symbolic link: %v", info.Mode())
	}
	info, err = os.Stat(symlinkTarget)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0644 {
		t.Fatalf("symlink target mode changed to %o, want 644", mode)
	}
	content, err = os.ReadFile(symlinkTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "symlink-target-content" {
		t.Fatalf("symlink target content changed: %q", content)
	}

	danglingTarget := filepath.Join(root, "missing-symlink-target.log")
	danglingLog := filepath.Join(root, "dangling.log")
	if err := os.Symlink(danglingTarget, danglingLog); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateLogFile(danglingLog); err == nil {
		t.Fatal("expected dangling symbolic link log path to be rejected")
	}
	if _, err := os.Lstat(danglingTarget); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling symlink target should not be created, stat err = %v", err)
	}
}

func TestInstallLaunchAgentPlistRollsBackOnFailure(t *testing.T) {
	const oldPlist = "old-plist-content"
	const newPlist = "new-plist-content"
	for _, failStep := range []string{"rename", "enable", "bootstrap"} {
		t.Run(failStep, func(t *testing.T) {
			directory := t.TempDir()
			plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
			if err := os.WriteFile(plistPath, []byte(oldPlist), 0644); err != nil {
				t.Fatal(err)
			}
			var commands []string
			bootstrapAttempts := 0
			restoreCalls := 0
			operations := launchAgentOperations{
				lint: func(string) error { return nil },
				run: func(arguments ...string) (string, error) {
					command := arguments[0]
					commands = append(commands, command)
					switch command {
					case "bootstrap":
						bootstrapAttempts++
						if failStep == "bootstrap" && bootstrapAttempts == 1 {
							return "bootstrap rejected", errors.New("bootstrap boom")
						}
					case "enable":
						if failStep == "enable" {
							return "enable rejected", errors.New("enable boom")
						}
					}
					return "", nil
				},
				rename: func(oldPath, newPath string) error {
					if failStep == "rename" {
						return errors.New("rename boom")
					}
					return os.Rename(oldPath, newPath)
				},
				restore: func(plistPath string, content []byte, mode os.FileMode) error {
					restoreCalls++
					return restoreLaunchAgentPlist(plistPath, content, mode)
				},
			}
			if err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations); err == nil {
				t.Fatal("expected install failure")
			}
			content, err := os.ReadFile(plistPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != oldPlist {
				t.Fatalf("plist was not rolled back: %q", content)
			}
			info, err := os.Stat(plistPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0644 {
				t.Fatalf("restored plist mode = %o, want 644", mode)
			}
			entries, err := os.ReadDir(directory)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != filepath.Base(plistPath) {
				t.Fatalf("temporary files left behind: %v", entries)
			}
			lastCommand := commands[len(commands)-1]
			if lastCommand != "bootstrap" {
				t.Fatalf("expected rollback bootstrap, commands: %v", commands)
			}
			if failStep == "rename" {
				if len(commands) != 2 || commands[0] != "bootout" {
					t.Fatalf("unexpected commands for rename failure: %v", commands)
				}
				if restoreCalls != 0 {
					t.Fatalf("rename failure should reload the untouched plist without rewriting it, restore called %d times", restoreCalls)
				}
			} else if restoreCalls != 1 {
				t.Fatalf("expected one plist restore after %s failure, got %d", failStep, restoreCalls)
			}
		})
	}

	t.Run("no previous plist removes failed install", func(t *testing.T) {
		directory := t.TempDir()
		plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
		operations := launchAgentOperations{
			lint: func(string) error { return nil },
			run: func(arguments ...string) (string, error) {
				if arguments[0] == "enable" {
					return "enable rejected", errors.New("enable boom")
				}
				return "", nil
			},
			rename:  os.Rename,
			restore: restoreLaunchAgentPlist,
		}
		if err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations); err == nil {
			t.Fatal("expected install failure")
		}
		if _, err := os.Stat(plistPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected failed plist to be removed, stat err = %v", err)
		}
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("temporary files left behind: %v", entries)
		}
	})

	t.Run("success replaces plist", func(t *testing.T) {
		directory := t.TempDir()
		plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
		if err := os.WriteFile(plistPath, []byte(oldPlist), 0644); err != nil {
			t.Fatal(err)
		}
		var commands []string
		operations := launchAgentOperations{
			lint: func(string) error { return nil },
			run: func(arguments ...string) (string, error) {
				commands = append(commands, arguments[0])
				return "", nil
			},
			rename:  os.Rename,
			restore: restoreLaunchAgentPlist,
		}
		if err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(content) != newPlist {
			t.Fatalf("plist content = %q, want %q", content, newPlist)
		}
		if strings.Join(commands, ",") != "bootout,enable,bootstrap" {
			t.Fatalf("unexpected commands: %v", commands)
		}
	})

	t.Run("rename failure reports reload failure", func(t *testing.T) {
		directory := t.TempDir()
		plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
		if err := os.WriteFile(plistPath, []byte(oldPlist), 0644); err != nil {
			t.Fatal(err)
		}
		var commands []string
		operations := launchAgentOperations{
			lint: func(string) error { return nil },
			run: func(arguments ...string) (string, error) {
				commands = append(commands, arguments[0])
				if arguments[0] == "bootstrap" {
					return "reload rejected", errors.New("reload boom")
				}
				return "", nil
			},
			rename: func(string, string) error { return errors.New("rename boom") },
			restore: func(string, []byte, os.FileMode) error {
				return errors.New("restore must not run when the plist was not replaced")
			},
		}
		err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations)
		if err == nil {
			t.Fatal("expected install failure")
		}
		if !strings.Contains(err.Error(), "rename boom") || !strings.Contains(err.Error(), "reload previous LaunchAgent") {
			t.Fatalf("expected combined rename and reload errors, got %v", err)
		}
		content, readErr := os.ReadFile(plistPath)
		if readErr != nil || string(content) != oldPlist {
			t.Fatalf("old plist should remain untouched: %q, %v", content, readErr)
		}
		if strings.Join(commands, ",") != "bootout,bootstrap" {
			t.Fatalf("unexpected commands: %v", commands)
		}
	})

	t.Run("enable rollback restore failure is reported", func(t *testing.T) {
		directory := t.TempDir()
		plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
		if err := os.WriteFile(plistPath, []byte(oldPlist), 0644); err != nil {
			t.Fatal(err)
		}
		var commands []string
		operations := launchAgentOperations{
			lint: func(string) error { return nil },
			run: func(arguments ...string) (string, error) {
				commands = append(commands, arguments[0])
				if arguments[0] == "enable" {
					return "enable rejected", errors.New("enable boom")
				}
				return "", nil
			},
			rename: os.Rename,
			restore: func(string, []byte, os.FileMode) error {
				return errors.New("restore boom")
			},
		}
		err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations)
		if err == nil {
			t.Fatal("expected install failure")
		}
		for _, want := range []string{"enable boom", "restore previous LaunchAgent plist", "restore boom"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
		if strings.Join(commands, ",") != "bootout,enable" {
			t.Fatalf("unexpected commands after failed restore: %v", commands)
		}
	})

	t.Run("bootstrap rollback reload failure is reported", func(t *testing.T) {
		directory := t.TempDir()
		plistPath := filepath.Join(directory, "com.sshworkbench.sshw.plist")
		if err := os.WriteFile(plistPath, []byte(oldPlist), 0644); err != nil {
			t.Fatal(err)
		}
		operations := launchAgentOperations{
			lint: func(string) error { return nil },
			run: func(arguments ...string) (string, error) {
				if arguments[0] == "bootstrap" {
					return "bootstrap rejected", errors.New("bootstrap boom")
				}
				return "", nil
			},
			rename:  os.Rename,
			restore: restoreLaunchAgentPlist,
		}
		err := installLaunchAgentPlist(plistPath, []byte(newPlist), operations)
		if err == nil {
			t.Fatal("expected install failure")
		}
		for _, want := range []string{"launchctl bootstrap failed", "reload previous LaunchAgent"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err, want)
			}
		}
		content, readErr := os.ReadFile(plistPath)
		if readErr != nil || string(content) != oldPlist {
			t.Fatalf("old plist was not restored: %q, %v", content, readErr)
		}
	})
}
