package sshtransport

import (
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const proxyStderrLimit = 1024

func expandProxyCommand(command, hostname string, port int, username string) string {
	expanded, err := expandProxyCommandStrict(command, hostname, port, username, runtime.GOOS)
	if err != nil {
		return ""
	}
	return expanded
}

func expandProxyCommandStrict(command, hostname string, port int, username, goos string) (string, error) {
	if strings.ContainsAny(command, "\r\n\x00") || strings.ContainsAny(hostname, "\r\n\x00") || strings.ContainsAny(username, "\r\n\x00") {
		return "", fmt.Errorf("proxy command or target contains control characters")
	}
	quotedHost, err := shellQuoteForOS(hostname, goos)
	if err != nil {
		return "", err
	}
	quotedUser, err := shellQuoteForOS(username, goos)
	if err != nil {
		return "", err
	}
	portText := strconv.Itoa(port)
	var out strings.Builder
	for i := 0; i < len(command); i++ {
		if command[i] != '%' || i+1 >= len(command) {
			out.WriteByte(command[i])
			continue
		}
		i++
		switch command[i] {
		case '%':
			out.WriteByte('%')
		case 'h':
			out.WriteString(quotedHost)
		case 'p':
			out.WriteString(portText)
		case 'r':
			out.WriteString(quotedUser)
		default:
			out.WriteByte('%')
			out.WriteByte(command[i])
		}
	}
	return out.String(), nil
}

func shellQuote(value string) string {
	quoted, err := shellQuoteForOS(value, runtime.GOOS)
	if err != nil {
		return ""
	}
	return quoted
}

func shellQuoteForOS(value, goos string) (string, error) {
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("unsafe control character in proxy target")
	}
	if value == "" {
		if goos == "windows" {
			return `""`, nil
		}
		return "''", nil
	}
	safe := true
	for _, r := range value {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') &&
			r != '.' && r != '_' && r != '-' && r != ':' && r != '@' {
			safe = false
			break
		}
	}
	if safe {
		return value, nil
	}
	if goos == "windows" {
		// Under cmd.exe /C, %VAR%, quotes, and shell operators cannot be
		// reliably escaped inside a single command string without expansion.
		if strings.ContainsAny(value, `%"&|<>^!`) {
			return "", fmt.Errorf("unsafe Windows cmd metacharacter in proxy target")
		}
		return `"` + value + `"`, nil
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", nil
}

// boundedStderr captures up to proxyStderrLimit bytes of the latest ProxyCommand
// stderr output without ever blocking the child process.
type boundedStderr struct {
	mu  sync.Mutex
	buf []byte
}

func (b *boundedStderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= proxyStderrLimit {
		b.buf = append(b.buf[:0], p[len(p)-proxyStderrLimit:]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > proxyStderrLimit {
		overflow := len(b.buf) - proxyStderrLimit
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:proxyStderrLimit]
	}
	return len(p), nil
}

func (b *boundedStderr) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

func dialProxyCommand(ctx context.Context, command, hostname string, port int, username string) (net.Conn, error) {
	expanded, err := expandProxyCommandStrict(command, hostname, port, username, runtime.GOOS)
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/C", expanded)
	} else {
		cmd = exec.Command("sh", "-c", expanded)
	}
	configureChildProcessGroup(cmd)
	stderr := &boundedStderr{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("proxy command start: %w", err)
	}
	conn := &proxyConn{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
		addr:   proxyAddr(net.JoinHostPort(hostname, strconv.Itoa(port))),
	}
	stop := context.AfterFunc(ctx, func() {
		// Only close during dial if the dial context itself is cancelled or times out before handshake finishes.
		// After dial returns, the caller stops this hook and lease owns conn.Close().
		conn.Close()
	})
	conn.stopDialHook = stop
	return conn, nil
}

type proxyAddr string

func (a proxyAddr) Network() string { return "proxycommand" }
func (a proxyAddr) String() string  { return string(a) }

type proxyConn struct {
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdout       io.ReadCloser
	stderr       *boundedStderr
	addr         net.Addr
	stopDialHook func() bool
	closeOnce    sync.Once
}

func (c *proxyConn) detachDialContext() {
	if c.stopDialHook != nil {
		c.stopDialHook()
	}
}

func (c *proxyConn) stderrTail() string {
	if c.stderr == nil {
		return ""
	}
	return c.stderr.String()
}

func (c *proxyConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *proxyConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }
func (c *proxyConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		// Signal the process group before calling cmd.Wait() so the PID cannot
		// be reaped and reused before the initial SIGTERM is sent.
		signalProcessGroupTerm(c.cmd)
		exited := make(chan struct{})
		go func() {
			_ = c.cmd.Wait()
			close(exited)
		}()
		killProcessGroupAfterGrace(c.cmd, exited, 150*time.Millisecond)
		<-exited
	})
	return nil
}
func (c *proxyConn) LocalAddr() net.Addr              { return proxyAddr("local") }
func (c *proxyConn) RemoteAddr() net.Addr             { return c.addr }
func (c *proxyConn) SetDeadline(time.Time) error      { return nil }
func (c *proxyConn) SetReadDeadline(time.Time) error  { return nil }
func (c *proxyConn) SetWriteDeadline(time.Time) error { return nil }
