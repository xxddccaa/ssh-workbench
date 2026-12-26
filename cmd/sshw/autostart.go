package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"sshworkbench/internal/adapters/platform"
	"sshworkbench/internal/bootstrap"
	"sshworkbench/internal/control"
	"sshworkbench/internal/terminals"
)

type autostartSpec struct {
	Executable  string
	Arguments   []string
	DataDir     string
	Environment map[string]string
}

type autostartState struct {
	Path      string
	Installed bool
	Loaded    bool
	PID       int
}

func autostartCommand(arguments []string, defaultDirectory string) error {
	if len(arguments) == 0 {
		return errors.New("usage: sshw autostart enable [serve flags] | disable | status")
	}
	switch arguments[0] {
	case "enable":
		return autostartEnable(arguments[1:], defaultDirectory)
	case "disable":
		return autostartDisable(arguments[1:])
	case "status":
		return autostartStatusCommand(arguments[1:], defaultDirectory)
	default:
		return fmt.Errorf("unknown autostart command %q (expected enable, disable or status)", arguments[0])
	}
}

func autostartEnable(arguments []string, defaultDirectory string) error {
	flags := flag.NewFlagSet("autostart enable", flag.ContinueOnError)
	var config bootstrap.Config
	var noBrowser, foreground bool
	registerServeFlags(flags, &config, &noBrowser, &foreground, defaultDirectory)
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}
	if config.DevOrigin != "" {
		return errors.New("autostart does not support --dev-origin")
	}
	config.Version = version
	if err := config.Validate(); err != nil {
		return err
	}
	spec, err := buildAutostartSpec(config)
	if err != nil {
		return err
	}
	path, err := installAutostart(spec)
	if err != nil {
		return err
	}
	fmt.Printf("已开启开机自启动：%s\n", path)
	if !autostartStartsNow() {
		fmt.Println("下次登录后自动启动。")
		return nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		response, running := runningServerStatus(spec.DataDir)
		if running {
			state, _ := queryAutostart()
			if state.PID > 0 && state.PID == response.PID {
				fmt.Printf("SSH Workbench 已由系统服务启动 (PID %d)\n", response.PID)
			} else {
				fmt.Printf("SSH Workbench 当前已在运行 (PID %d)，本次由现有进程提供服务；下次登录后由系统服务自动启动。\n", response.PID)
			}
			if response.Origin != "" {
				fmt.Printf("Open: %s\n", response.Origin)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("自启动配置已写入，但服务未在 10 秒内就绪；请查看日志：%s", filepath.Join(spec.DataDir, "sshw.log"))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func autostartDisable(arguments []string) error {
	flags := flag.NewFlagSet("autostart disable", flag.ContinueOnError)
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}
	path, removed, err := uninstallAutostart()
	if err != nil {
		return err
	}
	if !removed {
		fmt.Println("开机自启动原本未开启。")
		return nil
	}
	fmt.Printf("已关闭开机自启动：%s\n", path)
	return nil
}

func autostartStatusCommand(arguments []string, defaultDirectory string) error {
	flags := flag.NewFlagSet("autostart status", flag.ContinueOnError)
	directory := flags.String("data-dir", defaultDirectory, "private application data directory")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}
	state, err := queryAutostart()
	if err != nil {
		return err
	}
	if !state.Installed {
		fmt.Println("开机自启动：未开启")
	} else {
		fmt.Printf("开机自启动：已开启 (%s)\n", state.Path)
		switch {
		case state.Loaded && state.PID > 0:
			fmt.Printf("系统服务：已加载并运行 (PID %d)\n", state.PID)
		case state.Loaded:
			fmt.Println("系统服务：已加载，当前未运行")
		default:
			fmt.Println("系统服务：未加载（下次登录将自动加载）")
		}
	}
	if response, ok := runningServerStatus(*directory); ok {
		fmt.Printf("当前服务：运行中 (PID %d)\n", response.PID)
		if response.Origin != "" {
			fmt.Printf("Open: %s\n", response.Origin)
		}
	} else {
		fmt.Println("当前服务：未运行")
	}
	return nil
}

func buildAutostartSpec(config bootstrap.Config) (autostartSpec, error) {
	executable, err := os.Executable()
	if err != nil {
		return autostartSpec{}, err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(executable); resolveErr == nil {
		executable = resolved
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return autostartSpec{}, err
	}
	dataDir, err := filepath.Abs(config.DataDir)
	if err != nil {
		return autostartSpec{}, err
	}
	arguments := []string{"serve", "--listen", config.Listen, "--data-dir", dataDir}
	if config.Auth {
		arguments = append(arguments, "--auth")
	}
	if config.Remote {
		certificate, err := filepath.Abs(config.TLSCert)
		if err != nil {
			return autostartSpec{}, err
		}
		privateKey, err := filepath.Abs(config.TLSKey)
		if err != nil {
			return autostartSpec{}, err
		}
		arguments = append(arguments,
			"--remote",
			"--origin", config.Origin,
			"--tls-cert", certificate,
			"--tls-key", privateKey,
		)
	}
	if config.AllowAgent {
		arguments = append(arguments, "--allow-agent")
	}
	if config.DisableLocalSSH {
		arguments = append(arguments, "--no-local-ssh")
	}
	if config.MaxTerminals != terminals.DefaultMaxSessions {
		arguments = append(arguments, "--max-terminals", strconv.Itoa(config.MaxTerminals))
	}
	if config.SessionTTL != 0 {
		arguments = append(arguments, "--session-ttl", config.SessionTTL.String())
	}
	if config.VTScrollback != terminals.DefaultVTScrollback {
		arguments = append(arguments, "--vt-scrollback", strconv.Itoa(config.VTScrollback))
	}
	environment, err := autostartEnvironment()
	if err != nil {
		return autostartSpec{}, err
	}
	spec := autostartSpec{
		Executable:  executable,
		Arguments:   arguments,
		DataDir:     dataDir,
		Environment: environment,
	}
	if err := validateAutostartSpec(spec); err != nil {
		return autostartSpec{}, err
	}
	return spec, nil
}

func validateAutostartSpec(spec autostartSpec) error {
	if err := validateAutostartValue("executable", spec.Executable); err != nil {
		return err
	}
	if err := validateAutostartValue("data directory", spec.DataDir); err != nil {
		return err
	}
	for index, argument := range spec.Arguments {
		if err := validateAutostartValue(fmt.Sprintf("argument %d", index+1), argument); err != nil {
			return err
		}
	}
	for _, key := range sortedAutostartKeys(spec.Environment) {
		if err := validateAutostartValue("environment variable name", key); err != nil {
			return err
		}
		if err := validateAutostartValue(fmt.Sprintf("environment variable %q value", key), spec.Environment[key]); err != nil {
			return err
		}
	}
	return nil
}

func validateAutostartValue(field, value string) error {
	if strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("%s must not contain NUL, carriage return, or newline control characters", field)
	}
	return nil
}

func autostartEnvironment() (map[string]string, error) {
	environment := map[string]string{}
	rawPath := os.Getenv("PATH")
	if err := validateAutostartValue(`environment variable "PATH" value`, rawPath); err != nil {
		return nil, err
	}
	path := strings.TrimSpace(rawPath)
	if path == "" {
		path = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	environment["PATH"] = path
	rawShell := os.Getenv("SHELL")
	if err := validateAutostartValue(`environment variable "SHELL" value`, rawShell); err != nil {
		return nil, err
	}
	if shell := strings.TrimSpace(rawShell); shell != "" {
		environment["SHELL"] = shell
	}
	return environment, nil
}

func autostartProgramArguments(spec autostartSpec, foreground bool) []string {
	arguments := make([]string, 0, len(spec.Arguments)+3)
	arguments = append(arguments, spec.Executable)
	arguments = append(arguments, spec.Arguments...)
	if foreground {
		arguments = append(arguments, "--foreground")
	}
	arguments = append(arguments, "--no-browser")
	return arguments
}

func sortedAutostartKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func runningServerStatus(directory string) (control.Response, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	connection, err := platform.DialControl(ctx, directory)
	if err != nil {
		return control.Response{}, false
	}
	response, err := control.Call(connection, control.Request{Command: "status"})
	if err != nil {
		return control.Response{}, false
	}
	return response, true
}

func buildWindowsCommandLine(arguments []string) string {
	quoted := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		quoted = append(quoted, quoteWindowsArgument(argument))
	}
	return strings.Join(quoted, " ")
}

func quoteWindowsArgument(argument string) string {
	if argument == "" {
		return `""`
	}
	if !strings.ContainsAny(argument, " \t\n\v\"") {
		return argument
	}
	var builder strings.Builder
	builder.WriteByte('"')
	backslashes := 0
	for _, character := range argument {
		switch character {
		case '\\':
			backslashes++
		case '"':
			builder.WriteString(strings.Repeat(`\`, backslashes*2+1))
			builder.WriteRune(character)
			backslashes = 0
		default:
			if backslashes > 0 {
				builder.WriteString(strings.Repeat(`\`, backslashes))
				backslashes = 0
			}
			builder.WriteRune(character)
		}
	}
	if backslashes > 0 {
		builder.WriteString(strings.Repeat(`\`, backslashes*2))
	}
	builder.WriteByte('"')
	return builder.String()
}
