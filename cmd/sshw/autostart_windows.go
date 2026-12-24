//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows/registry"
)

const (
	windowsRunKeyPath  = `Software\Microsoft\Windows\CurrentVersion\Run`
	windowsRunValue    = "SSHWorkbench"
	windowsRunLocation = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run\SSHWorkbench`
)

func autostartStartsNow() bool { return false }

func installAutostart(spec autostartSpec) (string, error) {
	if err := os.MkdirAll(spec.DataDir, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, windowsRunKeyPath, registry.SET_VALUE)
	if err != nil {
		return "", err
	}
	defer key.Close()
	commandLine := buildWindowsCommandLine(autostartProgramArguments(spec, false))
	if err := key.SetStringValue(windowsRunValue, commandLine); err != nil {
		return "", err
	}
	return windowsRunLocation, nil
}

func uninstallAutostart() (string, bool, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, windowsRunKeyPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return windowsRunLocation, false, nil
	}
	if err != nil {
		return windowsRunLocation, false, err
	}
	defer key.Close()
	removed := false
	if _, _, err := key.GetStringValue(windowsRunValue); err == nil {
		removed = true
	}
	if err := key.DeleteValue(windowsRunValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return windowsRunLocation, removed, err
	}
	return windowsRunLocation, removed, nil
}

func queryAutostart() (autostartState, error) {
	state := autostartState{Path: windowsRunLocation}
	key, err := registry.OpenKey(registry.CURRENT_USER, windowsRunKeyPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	defer key.Close()
	if _, _, err := key.GetStringValue(windowsRunValue); err == nil {
		state.Installed = true
		state.Loaded = true
	}
	return state, nil
}
