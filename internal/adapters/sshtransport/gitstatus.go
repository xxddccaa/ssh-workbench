package sshtransport

import (
	"context"
	"io"
	"log/slog"
	"strings"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/files"
)

// ProbeGitStatus executes a read-only Git status check for directory. For SSH
// terminals it opens an isolated exec channel on the terminal's existing SSH
// lease so the interactive PTY is never touched; for local terminals it runs
// git directly without a shell when LocalFiles is enabled.
func (connector *Connector) ProbeGitStatus(ctx context.Context, target connections.Target, directory string) (files.GitProbeResult, error) {
	if target.Local {
		return connector.probeLocalGitStatus(ctx, directory)
	}
	if strings.ContainsAny(directory, "\x00\r\n") {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	if directory == "" {
		directory = "."
	}
	shared, ok := target.Shared.(*lease)
	if !ok || !shared.Alive() {
		return files.GitProbeResult{}, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开，无法读取 Git 状态。")
	}
	client := shared.current()
	if client == nil {
		return files.GitProbeResult{}, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开，无法读取 Git 状态。")
	}
	execCtx, cancel := context.WithTimeout(ctx, files.GitStatusTimeout)
	defer cancel()
	session, err := client.NewSession()
	if err != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	defer session.Close()
	stop := context.AfterFunc(execCtx, func() { _ = session.Close() })
	defer stop()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	if err := session.Start(files.BuildGitStatusCommand()); err != nil {
		_ = stdin.Close()
		// Remote servers may disallow exec (e.g. SFTP-only): degrade gracefully.
		return files.GitProbeResult{IsRepo: false}, nil
	}
	if _, err := io.WriteString(stdin, directory+"\n"); err != nil {
		_ = stdin.Close()
		return files.GitProbeResult{IsRepo: false}, nil
	}
	_ = stdin.Close()
	raw, _ := io.ReadAll(io.LimitReader(stdout, files.GitStatusOutputLimit+1))
	truncated := false
	if len(raw) > files.GitStatusOutputLimit {
		raw = raw[:files.GitStatusOutputLimit]
		truncated = true
		_ = session.Close()
	}
	_ = session.Wait()
	if execCtx.Err() != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	probe := files.ParseGitProbeOutput(raw)
	if probe.IsRepo && truncated {
		probe.Porcelain = files.MarkGitPorcelainTruncated(probe.Porcelain)
		slog.Warn("remote git status output truncated", "repoRoot", probe.RepoRoot, "limit", files.GitStatusOutputLimit)
	}
	return probe, nil
}
