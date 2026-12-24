package sshtransport

import (
	"bytes"
	"context"
	"io"
	"net"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/tunnels"
)

const portDiscoveryLimit = 256 * 1024

// Fixed, read-only single-line script executed via `sh -c '...'` in an isolated
// SSH exec channel so the user's interactive PTY shell is never touched and
// non-POSIX login shells (fish, csh, tcsh — where newlines inside single quotes
// are a syntax error) execute the POSIX script cleanly.
const portDiscoveryScript = `sh -c 'if command -v ss >/dev/null 2>&1; then ss -tlnpH 2>/dev/null || ss -tlnH 2>/dev/null; elif [ -r /proc/net/tcp ]; then echo "__PROC_TCP__"; cat /proc/net/tcp 2>/dev/null; [ -r /proc/net/tcp6 ] && echo "__PROC_TCP6__" && cat /proc/net/tcp6 2>/dev/null; elif command -v lsof >/dev/null 2>&1; then echo "__LSOF__"; lsof -nP -iTCP -sTCP:LISTEN 2>/dev/null; else echo "__UNSUPPORTED__"; fi'`

// DiscoverPorts lists TCP listening sockets on the remote host by running a
// read-only command over a fresh exec channel on the terminal's SSH transport.
func (connector *Connector) DiscoverPorts(ctx context.Context, target connections.Target) ([]tunnels.ListeningPort, bool, error) {
	shared, ok := target.Shared.(*lease)
	if !ok || !shared.Alive() {
		return nil, false, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开，无法探测端口。")
	}
	client := shared.current()
	if client == nil {
		return nil, false, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开，无法探测端口。")
	}
	execCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	session, err := client.NewSession()
	if err != nil {
		return nil, false, fault.New(502, "port_discovery_failed", "无法在远端开启端口探测通道。")
	}
	defer session.Close()
	stop := context.AfterFunc(execCtx, func() { _ = session.Close() })
	defer stop()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return nil, false, fault.New(502, "port_discovery_failed", "无法读取远端端口列表。")
	}
	if err := session.Start(portDiscoveryScript); err != nil {
		return nil, false, fault.New(502, "port_discovery_unsupported", "远端不允许执行只读端口探测命令。")
	}
	raw, _ := io.ReadAll(io.LimitReader(stdout, portDiscoveryLimit))
	_ = session.Wait()
	if execCtx.Err() != nil {
		return nil, false, fault.New(504, "port_discovery_timeout", "远端端口探测超时。")
	}
	if bytes.Contains(raw, []byte("__UNSUPPORTED__")) {
		return nil, false, nil
	}
	ports, supported := tunnels.ParsePortDiscovery(string(raw))
	return ports, supported, nil
}

// OpenSharedForwarder wraps an existing terminal's SSH lease without taking
// ownership of it: Close() is a no-op so stopping a session forward never
// closes the terminal.
func (connector *Connector) OpenSharedForwarder(target connections.Target) (tunnels.Forwarder, error) {
	shared, ok := target.Shared.(*lease)
	if !ok || !shared.Alive() {
		return nil, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开，无法建立转发。")
	}
	return &sharedForwarder{transport: shared}, nil
}

type sharedForwarder struct {
	transport *lease
}

func (f *sharedForwarder) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	client := f.transport.current()
	if client == nil {
		return nil, fault.New(409, "terminal_transport_closed", "终端 SSH 连接已断开。")
	}
	connection, err := client.DialContext(ctx, network, address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fault.New(502, "tunnel_target_refused", "SSH 主机无法连接该远端端口。")
	}
	return connection, nil
}

func (f *sharedForwarder) Done() <-chan struct{} { return f.transport.closed }
func (f *sharedForwarder) Close() error          { return nil }
