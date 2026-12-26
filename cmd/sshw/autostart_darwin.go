//go:build darwin

package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const launchAgentLabel = "com.sshworkbench.sshw"

func autostartStartsNow() bool { return true }

func launchAgentPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist"), nil
}

func launchdDomain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func launchdService() string {
	return launchdDomain() + "/" + launchAgentLabel
}

func installAutostart(spec autostartSpec) (string, error) {
	plistPath, err := launchAgentPlistPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(spec.DataDir, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0755); err != nil {
		return "", fmt.Errorf("create LaunchAgents directory: %w", err)
	}
	if err := ensurePrivateLogFile(filepath.Join(spec.DataDir, "sshw.log")); err != nil {
		return "", fmt.Errorf("prepare log file: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	data, err := renderLaunchAgentPlist(spec, home)
	if err != nil {
		return "", err
	}
	if err := installLaunchAgentPlist(plistPath, data, defaultLaunchAgentOperations()); err != nil {
		return "", err
	}
	return plistPath, nil
}

type launchAgentOperations struct {
	lint    func(path string) error
	run     func(arguments ...string) (string, error)
	rename  func(oldPath, newPath string) error
	restore func(plistPath string, content []byte, mode os.FileMode) error
}

func defaultLaunchAgentOperations() launchAgentOperations {
	return launchAgentOperations{
		lint: func(path string) error {
			output, err := exec.Command("plutil", "-lint", path).CombinedOutput()
			if err != nil {
				return fmt.Errorf("invalid LaunchAgent plist: %s: %w", strings.TrimSpace(string(output)), err)
			}
			return nil
		},
		run:     runLaunchctl,
		rename:  os.Rename,
		restore: restoreLaunchAgentPlist,
	}
}

func ensurePrivateLogFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := openPrivateLogFile(path)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return fmt.Errorf("log path is not a regular file: %s", path)
	}
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func openPrivateLogFile(path string) (*os.File, error) {
	noFollow := syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	file, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	if err == nil {
		return file, nil
	}
	if isSymbolicLinkOpenError(err) {
		return nil, fmt.Errorf("log path must not be a symbolic link: %s", path)
	}
	if !errors.Is(err, os.ErrPermission) && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|noFollow, 0600)
	if err == nil {
		return file, nil
	}
	if isSymbolicLinkOpenError(err) {
		return nil, fmt.Errorf("log path must not be a symbolic link: %s", path)
	}
	return nil, err
}

func isSymbolicLinkOpenError(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK)
}

func installLaunchAgentPlist(plistPath string, data []byte, operations launchAgentOperations) error {
	var (
		backup     []byte
		backupMode = os.FileMode(0644)
	)
	if info, err := os.Stat(plistPath); err == nil {
		content, readErr := os.ReadFile(plistPath)
		if readErr != nil {
			return readErr
		}
		backup = content
		backupMode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(plistPath), ".sshw-*.plist")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(0644); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := operations.lint(temporaryPath); err != nil {
		return err
	}
	rollbackNotReplaced := func() error {
		if backup != nil {
			if output, err := operations.run("bootstrap", launchdDomain(), plistPath); err != nil {
				return fmt.Errorf("reload previous LaunchAgent: %s: %w", output, err)
			}
		}
		return nil
	}
	rollbackReplaced := func() error {
		if backup != nil {
			if err := operations.restore(plistPath, backup, backupMode); err != nil {
				return fmt.Errorf("restore previous LaunchAgent plist: %w", err)
			}
			if output, err := operations.run("bootstrap", launchdDomain(), plistPath); err != nil {
				return fmt.Errorf("reload previous LaunchAgent: %s: %w", output, err)
			}
			return nil
		}
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove new LaunchAgent plist: %w", err)
		}
		return nil
	}
	_, _ = operations.run("bootout", launchdService())
	if err := operations.rename(temporaryPath, plistPath); err != nil {
		if rollbackErr := rollbackNotReplaced(); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return err
	}
	if output, err := operations.run("enable", launchdService()); err != nil {
		installErr := fmt.Errorf("launchctl enable failed: %s: %w", output, err)
		if rollbackErr := rollbackReplaced(); rollbackErr != nil {
			return errors.Join(installErr, rollbackErr)
		}
		return installErr
	}
	if output, err := operations.run("bootstrap", launchdDomain(), plistPath); err != nil {
		installErr := fmt.Errorf("launchctl bootstrap failed: %s: %w", output, err)
		if rollbackErr := rollbackReplaced(); rollbackErr != nil {
			return errors.Join(installErr, rollbackErr)
		}
		return installErr
	}
	return nil
}

func restoreLaunchAgentPlist(plistPath string, content []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(plistPath), ".sshw-restore-*.plist")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, plistPath)
}

func uninstallAutostart() (string, bool, error) {
	plistPath, err := launchAgentPlistPath()
	if err != nil {
		return "", false, err
	}
	removed := false
	if _, statErr := os.Stat(plistPath); statErr == nil {
		removed = true
	}
	_, _ = runLaunchctl("bootout", launchdService())
	if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return plistPath, removed, err
	}
	return plistPath, removed, nil
}

func queryAutostart() (autostartState, error) {
	plistPath, err := launchAgentPlistPath()
	if err != nil {
		return autostartState{}, err
	}
	state := autostartState{Path: plistPath}
	if _, statErr := os.Stat(plistPath); statErr == nil {
		state.Installed = true
	}
	if !state.Installed {
		return state, nil
	}
	if output, err := runLaunchctl("list", launchAgentLabel); err == nil {
		state.Loaded = true
		state.PID = parseLaunchdPID(output)
	}
	return state, nil
}

func runLaunchctl(arguments ...string) (string, error) {
	output, err := exec.Command("launchctl", arguments...).CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

var launchdPIDExpression = regexp.MustCompile(`(?m)(?:"PID"\s*=\s*|pid\s*=\s*)(\d+)`)

func parseLaunchdPID(output string) int {
	if matches := launchdPIDExpression.FindStringSubmatch(output); len(matches) == 2 {
		if pid, err := strconv.Atoi(matches[1]); err == nil {
			return pid
		}
	}
	fields := strings.Fields(output)
	if len(fields) > 0 && fields[0] != "-" {
		if pid, err := strconv.Atoi(fields[0]); err == nil {
			return pid
		}
	}
	return 0
}

func renderLaunchAgentPlist(spec autostartSpec, home string) ([]byte, error) {
	if err := validateAutostartSpec(spec); err != nil {
		return nil, err
	}
	if err := validateAutostartValue("home directory", home); err != nil {
		return nil, err
	}
	programArguments := autostartProgramArguments(spec, true)
	logPath := filepath.Join(spec.DataDir, "sshw.log")
	var buffer bytes.Buffer
	buffer.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	buffer.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	buffer.WriteString("<plist version=\"1.0\">\n")
	buffer.WriteString("<dict>\n")
	if err := writePlistString(&buffer, "  ", "Label", launchAgentLabel); err != nil {
		return nil, err
	}
	buffer.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, argument := range programArguments {
		if err := writePlistString(&buffer, "    ", "", argument); err != nil {
			return nil, err
		}
	}
	buffer.WriteString("  </array>\n")
	if err := writePlistString(&buffer, "  ", "WorkingDirectory", home); err != nil {
		return nil, err
	}
	buffer.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	buffer.WriteString("  <key>KeepAlive</key>\n  <dict>\n    <key>SuccessfulExit</key>\n    <false/>\n  </dict>\n")
	buffer.WriteString("  <key>ThrottleInterval</key>\n  <integer>10</integer>\n")
	buffer.WriteString("  <key>ProcessType</key>\n  <string>Background</string>\n")
	if err := writePlistString(&buffer, "  ", "StandardOutPath", logPath); err != nil {
		return nil, err
	}
	if err := writePlistString(&buffer, "  ", "StandardErrorPath", logPath); err != nil {
		return nil, err
	}
	if len(spec.Environment) > 0 {
		buffer.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
		for _, key := range sortedAutostartKeys(spec.Environment) {
			if err := writePlistString(&buffer, "    ", key, spec.Environment[key]); err != nil {
				return nil, err
			}
		}
		buffer.WriteString("  </dict>\n")
	}
	buffer.WriteString("</dict>\n</plist>\n")
	return buffer.Bytes(), nil
}

func writePlistString(buffer *bytes.Buffer, indent, key, value string) error {
	if key != "" {
		buffer.WriteString(indent)
		buffer.WriteString("<key>")
		if err := xml.EscapeText(buffer, []byte(key)); err != nil {
			return err
		}
		buffer.WriteString("</key>\n")
	}
	buffer.WriteString(indent)
	buffer.WriteString("<string>")
	if err := xml.EscapeText(buffer, []byte(value)); err != nil {
		return err
	}
	buffer.WriteString("</string>\n")
	return nil
}
