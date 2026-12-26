package sshtransport

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
	"sshworkbench/internal/tunnels"
)

const (
	compressedForwardReadyTimeout  = 6 * time.Second
	compressedForwardShutdownGrace = 500 * time.Millisecond
	compressedForwardCloseTimeout  = 2 * time.Second
	compressedForwardBindAttempts  = 2
)

// OpenSessionForwarder prefers a local OpenSSH -C -N -L relay (negotiating
// zlib@openssh.com streaming compression, which golang.org/x/crypto/ssh does
// not implement) whenever LocalFiles is enabled and non-interactive host-key
// verified auth succeeds. Otherwise it falls back transparently to the shared
// in-process SSH transport.
func (connector *Connector) OpenSessionForwarder(ctx context.Context, target connections.Target, remotePort int) (tunnels.Forwarder, error) {
	if connector.options.LocalFiles {
		if relay, ok := connector.tryOpenCompressedForwarder(ctx, target, remotePort); ok {
			return relay, nil
		}
	}
	return connector.OpenSharedForwarder(target)
}

func isSafeSSHArgValue(value string) bool {
	if value == "" || strings.HasPrefix(value, "-") {
		return false
	}
	return !strings.ContainsAny(value, "\x00\r\n")
}

func isSafeSSHHostToken(value string) bool {
	if !isSafeSSHArgValue(value) {
		return false
	}
	return !strings.ContainsAny(value, " \t")
}

func buildCompressedSSHArgs(target connections.Target, relayPort, remotePort int) ([]string, bool) {
	return buildCompressedSSHArgsWithAgent(target, relayPort, remotePort, true)
}

func buildCompressedSSHArgsWithAgent(target connections.Target, relayPort, remotePort int, allowAgent bool) ([]string, bool) {
	if target.Local || len(target.Hops()) != 1 {
		return nil, false
	}
	// Inline credentials and multiple identity files cannot be reproduced by
	// the system ssh subprocess, so BatchMode=yes would only time out; fall
	// back to the in-process Go SSH transport instead.
	if target.Host.AuthMode == hosts.AuthPassword || target.Host.AuthMode == hosts.AuthKeyboardInteractive ||
		target.Credentials.Password != "" || target.Credentials.PrivateKey != "" || target.Credentials.Passphrase != "" {
		return nil, false
	}
	if len(target.Host.IdentityFiles) > 1 {
		return nil, false
	}
	if relayPort < 1 || relayPort > 65535 || remotePort < 1 || remotePort > 65535 {
		return nil, false
	}
	forwardSpec := net.JoinHostPort("127.0.0.1", strconv.Itoa(relayPort)) + ":" + net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "Compression=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "LogLevel=DEBUG1",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-N",
		"-L", forwardSpec,
	}
	if !allowAgent {
		args = append(args, "-o", "IdentityAgent=none")
	}
	if strings.HasPrefix(target.Host.ID, "sshcfg:") {
		alias := strings.TrimPrefix(target.Host.ID, "sshcfg:")
		if !isSafeSSHHostToken(alias) {
			return nil, false
		}
		return append(args, "--", alias), true
	}
	if !isSafeSSHHostToken(target.Host.Hostname) {
		return nil, false
	}
	if target.Host.Port < 1 || target.Host.Port > 65535 {
		return nil, false
	}
	args = append(args, "-p", strconv.Itoa(target.Host.Port))
	if target.Host.Username != "" {
		if !isSafeSSHHostToken(target.Host.Username) {
			return nil, false
		}
		args = append(args, "-l", target.Host.Username)
	}
	if target.Host.IdentityFile != "" {
		if !isSafeSSHArgValue(target.Host.IdentityFile) {
			return nil, false
		}
		args = append(args, "-i", target.Host.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	if target.Host.ProxyCommand != "" {
		if !isSafeSSHArgValue(target.Host.ProxyCommand) {
			return nil, false
		}
		args = append(args, "-o", "ProxyCommand="+target.Host.ProxyCommand)
	}
	return append(args, "--", target.Host.Hostname), true
}

// compressedForwardChildEnv returns the environment for the ssh subprocess.
// When the server-side SSH agent is not allowed, SSH_AUTH_SOCK is removed so
// the subprocess cannot silently authenticate with the parent's agent.
func compressedForwardChildEnv(base []string, allowAgent bool) []string {
	if allowAgent {
		return nil
	}
	env := make([]string, 0, len(base))
	for _, entry := range base {
		key, _, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(key, "SSH_AUTH_SOCK") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func isCompressedForwardReadyLine(line string, relayPort int) bool {
	if strings.Contains(line, "Entering interactive session") {
		return true
	}
	if !strings.Contains(line, "Local forwarding listening on") {
		return false
	}
	needle := "port " + strconv.Itoa(relayPort)
	index := strings.Index(line, needle)
	if index < 0 {
		return false
	}
	after := index + len(needle)
	return after == len(line) || line[after] < '0' || line[after] > '9'
}

func isCompressedForwardBindFailure(line string) bool {
	return strings.Contains(line, "Cannot listen to port") ||
		strings.Contains(line, "Address already in use") ||
		strings.Contains(line, "Could not request local forwarding")
}

func (connector *Connector) tryOpenCompressedForwarder(ctx context.Context, target connections.Target, remotePort int) (tunnels.Forwarder, bool) {
	shared, ok := target.Shared.(*lease)
	if !ok || !shared.Alive() {
		return nil, false
	}
	// Fast-path skip when a non-sshcfg host is only trusted in sshw's TOFU DB
	// and has no entry in ~/.ssh/known_hosts (StrictHostKeyChecking=yes would
	// always fail, so avoid spawning a doomed ssh subprocess).
	if !strings.HasPrefix(target.Host.ID, "sshcfg:") && len(systemKnownHostKeyFormats(target.Host, nil)) == 0 {
		return nil, false
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, false
	}
	for attempt := 0; attempt < compressedForwardBindAttempts; attempt++ {
		forwarder, retryBind := startCompressedForwardAttemptWithOptions(ctx, shared, sshPath, target, remotePort, connector.options.AllowAgent)
		if forwarder != nil {
			return forwarder, true
		}
		if !retryBind {
			return nil, false
		}
	}
	return nil, false
}

func startCompressedForwardAttempt(ctx context.Context, shared *lease, sshPath string, target connections.Target, remotePort int) (tunnels.Forwarder, bool) {
	return startCompressedForwardAttemptWithOptions(ctx, shared, sshPath, target, remotePort, true)
}

func startCompressedForwardAttemptWithOptions(ctx context.Context, shared *lease, sshPath string, target connections.Target, remotePort int, allowAgent bool) (tunnels.Forwarder, bool) {
	probeListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, false
	}
	relayPort := probeListener.Addr().(*net.TCPAddr).Port
	_ = probeListener.Close()

	args, ok := buildCompressedSSHArgsWithAgent(target, relayPort, remotePort, allowAgent)
	if !ok {
		return nil, false
	}
	cmd := exec.Command(sshPath, args...)
	configureChildProcessGroup(cmd)
	cmd.Stdin = nil
	// Leave Stdout nil so os/exec connects the child directly to the null
	// device. Assigning io.Discard would create a copy pipe that a descendant
	// holding stdout open could keep blocking cmd.Wait().
	cmd.Env = compressedForwardChildEnv(os.Environ(), allowAgent)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, false
	}
	if err := cmd.Start(); err != nil {
		return nil, false
	}

	relayAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(relayPort))
	forwarder := &compressedForwarder{
		cmd:       cmd,
		relayAddr: relayAddr,
		dialer:    net.Dialer{Timeout: 5 * time.Second},
		closed:    make(chan struct{}),
		exited:    make(chan struct{}),
		stderr:    stderr,
	}

	ready := make(chan struct{})
	var readyOnce sync.Once
	var bindFailed atomic.Bool
	go func() {
		// Drain stderr completely before cmd.Wait() (required by os/exec
		// StderrPipe contract) so debug output never blocks and bindFailed is
		// guaranteed to be observed before exited closes.
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 4096), 64*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if isCompressedForwardBindFailure(line) {
				bindFailed.Store(true)
			}
			if isCompressedForwardReadyLine(line, relayPort) {
				readyOnce.Do(func() { close(ready) })
			}
		}
		_, _ = io.Copy(io.Discard, stderr)
		_ = cmd.Wait()
		close(forwarder.exited)
		forwarder.markClosed()
	}()

	timer := time.NewTimer(compressedForwardReadyTimeout)
	defer timer.Stop()
	select {
	case <-ready:
		go func() {
			select {
			case <-shared.closed:
				_ = forwarder.Close()
			case <-forwarder.closed:
			}
		}()
		return forwarder, false
	case <-forwarder.exited:
		return nil, bindFailed.Load()
	case <-shared.closed:
		_ = forwarder.Close()
		return nil, false
	case <-ctx.Done():
		_ = forwarder.Close()
		return nil, false
	case <-timer.C:
		_ = forwarder.Close()
		return nil, false
	}
}

type compressedForwarder struct {
	cmd          *exec.Cmd
	relayAddr    string
	dialer       net.Dialer
	closed       chan struct{}
	exited       chan struct{}
	stderr       io.ReadCloser
	closeTimeout time.Duration
	markOnce     sync.Once
	closeOnce    sync.Once
}

func (f *compressedForwarder) markClosed() {
	f.markOnce.Do(func() {
		close(f.closed)
	})
}

func (f *compressedForwarder) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	if address != "" {
		if host, _, err := net.SplitHostPort(address); err == nil {
			trimmed := strings.Trim(strings.TrimSpace(host), "[]")
			if zone := strings.IndexByte(trimmed, '%'); zone >= 0 {
				trimmed = trimmed[:zone]
			}
			if ip := net.ParseIP(trimmed); ip != nil && ip.To4() == nil {
				return nil, fault.New(502, "tunnel_target_refused", "compressed IPv4 forwarder does not target IPv6")
			}
		}
	}
	return f.dialer.DialContext(ctx, "tcp", f.relayAddr)
}

func (f *compressedForwarder) Done() <-chan struct{} {
	return f.closed
}

func (f *compressedForwarder) Close() error {
	f.closeOnce.Do(func() {
		timeout := compressedForwardCloseTimeout
		if f.closeTimeout > 0 {
			timeout = f.closeTimeout
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		terminateProcessGroup(f.cmd, f.exited, compressedForwardShutdownGrace)
		select {
		case <-f.exited:
		case <-timer.C:
			select {
			case <-f.exited:
			default:
				// A grandchild that inherited the stderr pipe can keep the reader
				// open after the ssh process is gone; release the forwarder at a
				// bounded deadline instead of blocking Close forever.
				slog.Warn("compressed forward process did not exit before close timeout; releasing", "timeout", timeout)
				if f.stderr != nil {
					_ = f.stderr.Close()
				}
			}
		}
		f.markClosed()
	})
	return nil
}
