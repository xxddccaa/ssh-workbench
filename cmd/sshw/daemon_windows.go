//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"sshworkbench/internal/adapters/platform"
	"sshworkbench/internal/ident"
)

const daemonReadyFileEnv = "SSHW_READY_FILE"

func initDaemonChild() (func(daemonMessage), bool) {
	isChild := os.Getenv(daemonChildEnv) == "1"
	readyPath := os.Getenv(daemonReadyFileEnv)
	_ = os.Unsetenv(daemonChildEnv)
	_ = os.Unsetenv(daemonReadyFileEnv)
	if !isChild {
		return nil, false
	}
	var once sync.Once
	return func(message daemonMessage) {
		once.Do(func() {
			if readyPath == "" {
				return
			}
			data, err := json.Marshal(message)
			if err != nil {
				return
			}
			tmpPath := readyPath + ".tmp"
			if err := os.WriteFile(tmpPath, data, 0600); err != nil {
				return
			}
			_ = os.Rename(tmpPath, readyPath)
		})
	}, true
}

func spawnDaemon(dataDir string, arguments []string) (daemonMessage, int, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return daemonMessage{}, 0, "", err
	}
	logFile, logPath, err := openLogFile(dataDir)
	if err != nil {
		return daemonMessage{}, 0, "", err
	}
	defer logFile.Close()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return daemonMessage{}, 0, "", err
	}
	defer devNull.Close()

	readyPath := filepath.Join(dataDir, "ready-"+ident.New()+".json")
	defer os.Remove(readyPath)
	defer os.Remove(readyPath + ".tmp")

	cmd := exec.Command(executable, arguments...)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(filteredEnv(os.Environ(), daemonChildEnv, daemonReadyFileEnv), daemonChildEnv+"=1", daemonReadyFileEnv+"="+readyPath)
	platform.DetachCommand(cmd)

	if err := cmd.Start(); err != nil {
		return daemonMessage{}, 0, "", err
	}
	pid := cmd.Process.Pid
	// Acquire an independent Windows process handle for non-blocking exit
	// polling so we never race cmd.Wait() against cmd.Process.Release().
	probeHandle, openErr := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if openErr == nil {
		defer windows.CloseHandle(probeHandle)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Release()
		}
	}()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(readyPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			var message daemonMessage
			if err := json.Unmarshal(raw, &message); err != nil {
				return daemonMessage{}, pid, logPath, fmt.Errorf("解析后台服务状态失败：%w", err)
			}
			return message, pid, logPath, nil
		}
		if openErr == nil {
			status, waitErr := windows.WaitForSingleObject(probeHandle, 0)
			if waitErr == nil && status == windows.WAIT_OBJECT_0 {
				if raw, err := os.ReadFile(readyPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
					var message daemonMessage
					if jsonErr := json.Unmarshal(raw, &message); jsonErr == nil {
						return message, pid, logPath, nil
					}
				}
				var exitCode uint32
				if codeErr := windows.GetExitCodeProcess(probeHandle, &exitCode); codeErr == nil && exitCode != 0 {
					return daemonMessage{}, pid, logPath, fmt.Errorf("后台服务启动失败（退出码 %d），请查看日志：%s", exitCode, logPath)
				}
				return daemonMessage{}, pid, logPath, fmt.Errorf("后台服务启动失败，请查看日志：%s", logPath)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return daemonMessage{}, pid, logPath, fmt.Errorf("等待后台服务就绪超时，请查看日志：%s", logPath)
}
