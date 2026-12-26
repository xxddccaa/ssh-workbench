//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const systemdUnitName = "sshw.service"

func autostartStartsNow() bool { return true }

func systemdUnitPath() (string, error) {
	configDirectory, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDirectory, "systemd", "user", systemdUnitName), nil
}

func runSystemctl(arguments ...string) (string, error) {
	commandArguments := append([]string{"--user"}, arguments...)
	output, err := exec.Command("systemctl", commandArguments...).CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func installAutostart(spec autostartSpec) (string, error) {
	unitPath, err := systemdUnitPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(spec.DataDir, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0755); err != nil {
		return "", fmt.Errorf("create systemd user directory: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	data, err := renderSystemdUnit(spec, home)
	if err != nil {
		return "", err
	}
	if err := writeSystemdUnitFile(unitPath, data); err != nil {
		return "", err
	}
	if output, err := runSystemctl("daemon-reload"); err != nil {
		return "", fmt.Errorf("systemctl --user daemon-reload failed: %s: %w", output, err)
	}
	if output, err := runSystemctl("enable", systemdUnitName); err != nil {
		return "", fmt.Errorf("systemctl --user enable failed: %s: %w", output, err)
	}
	if output, err := runSystemctl("restart", systemdUnitName); err != nil {
		return "", fmt.Errorf("systemctl --user restart failed: %s: %w", output, err)
	}
	return unitPath, nil
}

func writeSystemdUnitFile(unitPath string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(unitPath), ".sshw-*.service")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, unitPath)
}

func uninstallAutostart() (string, bool, error) {
	unitPath, err := systemdUnitPath()
	if err != nil {
		return "", false, err
	}
	removed := false
	if _, statErr := os.Stat(unitPath); statErr == nil {
		removed = true
	}
	_, _ = runSystemctl("disable", "--now", systemdUnitName)
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return unitPath, removed, err
	}
	_, _ = runSystemctl("daemon-reload")
	return unitPath, removed, nil
}

func queryAutostart() (autostartState, error) {
	unitPath, err := systemdUnitPath()
	if err != nil {
		return autostartState{}, err
	}
	state := autostartState{Path: unitPath}
	if _, statErr := os.Stat(unitPath); statErr == nil {
		state.Installed = true
	}
	if !state.Installed {
		return state, nil
	}
	if output, err := runSystemctl("is-enabled", systemdUnitName); err == nil && output == "enabled" {
		state.Loaded = true
	}
	if output, err := runSystemctl("show", "-p", "MainPID", "--value", systemdUnitName); err == nil {
		if pid, convErr := strconv.Atoi(output); convErr == nil && pid > 0 {
			state.Loaded = true
			state.PID = pid
		}
	}
	return state, nil
}

func renderSystemdUnit(spec autostartSpec, home string) ([]byte, error) {
	if err := validateAutostartSpec(spec); err != nil {
		return nil, err
	}
	if err := validateAutostartValue("working directory", home); err != nil {
		return nil, err
	}
	programArguments := autostartProgramArguments(spec, true)
	quoted := make([]string, 0, len(programArguments))
	for _, argument := range programArguments {
		quoted = append(quoted, systemdQuoteArgument(argument))
	}
	var builder strings.Builder
	builder.WriteString("[Unit]\n")
	builder.WriteString("Description=SSH Workbench\n")
	builder.WriteString("After=default.target\n\n")
	builder.WriteString("[Service]\n")
	builder.WriteString("Type=simple\n")
	builder.WriteString("ExecStart=")
	builder.WriteString(strings.Join(quoted, " "))
	builder.WriteString("\n")
	builder.WriteString("WorkingDirectory=")
	builder.WriteString(systemdQuoteArgument(home))
	builder.WriteString("\n")
	builder.WriteString("Restart=on-failure\n")
	builder.WriteString("RestartSec=5\n")
	for _, key := range sortedAutostartKeys(spec.Environment) {
		builder.WriteString("Environment=")
		builder.WriteString(systemdQuoteArgument(key + "=" + spec.Environment[key]))
		builder.WriteString("\n")
	}
	builder.WriteString("\n[Install]\n")
	builder.WriteString("WantedBy=default.target\n")
	return []byte(builder.String()), nil
}

func systemdQuoteArgument(argument string) string {
	if argument == "" {
		return `""`
	}
	if !strings.ContainsAny(argument, " \t\n\r\"'\\;$%\x00") {
		return argument
	}
	replacer := strings.NewReplacer(
		"\\", "\\\\",
		"\x00", `\x00`,
		"\n", `\n`,
		"\r", `\r`,
		"\"", "\\\"",
		"$", "$$",
		"%", "%%",
	)
	return `"` + replacer.Replace(argument) + `"`
}
