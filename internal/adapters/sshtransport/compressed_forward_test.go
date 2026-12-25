package sshtransport

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

func TestBuildCompressedSSHArgs(test *testing.T) {
	test.Run("sshcfg alias uses OpenSSH config with compression and strict safety flags", func(test *testing.T) {
		target := connections.Target{
			Host: hosts.Profile{
				ID:       "sshcfg:aliyun_ip_swift",
				Hostname: "10.50.0.184",
				Port:     22,
				Username: "root",
				AuthMode: hosts.AuthAuto,
			},
		}
		args, ok := buildCompressedSSHArgs(target, 54321, 8125)
		if !ok {
			test.Fatal("expected valid args for sshcfg alias")
		}
		for _, want := range []string{
			"BatchMode=yes",
			"StrictHostKeyChecking=yes",
			"ControlMaster=no",
			"ControlPath=none",
			"Compression=yes",
			"ExitOnForwardFailure=yes",
			"LogLevel=DEBUG1",
			"127.0.0.1:54321:127.0.0.1:8125",
			"--",
			"aliyun_ip_swift",
		} {
			if !slices.Contains(args, want) {
				test.Fatalf("missing arg %q in %v", want, args)
			}
		}
	})

	test.Run("saved key host passes explicit port, user, identity file, and proxy command", func(test *testing.T) {
		target := connections.Target{
			Host: hosts.Profile{
				ID:           "host-1",
				Hostname:     "example.internal",
				Port:         2222,
				Username:     "deploy",
				AuthMode:     hosts.AuthKey,
				IdentityFile: "/home/u/.ssh/id_ed25519",
				ProxyCommand: "nc %h %p",
			},
		}
		args, ok := buildCompressedSSHArgs(target, 54322, 3000)
		if !ok {
			test.Fatal("expected valid args for saved host")
		}
		for _, want := range []string{"-p", "2222", "-l", "deploy", "-i", "/home/u/.ssh/id_ed25519", "IdentitiesOnly=yes", "ProxyCommand=nc %h %p", "example.internal"} {
			if !slices.Contains(args, want) {
				test.Fatalf("missing arg %q in %v", want, args)
			}
		}
	})

	test.Run("rejects password, interactive, multi-hop, local, and unsafe tokens", func(test *testing.T) {
		cases := []connections.Target{
			{Local: true, Host: hosts.Profile{ID: "local:shell"}},
			{Host: hosts.Profile{ID: "h1", Hostname: "1.2.3.4", Port: 22, AuthMode: hosts.AuthPassword}},
			{Host: hosts.Profile{ID: "h2", Hostname: "1.2.3.4", Port: 22, AuthMode: hosts.AuthKeyboardInteractive}},
			{
				Host:        hosts.Profile{ID: "sshcfg:pw-alias", Hostname: "1.2.3.4", Port: 22, AuthMode: hosts.AuthAuto},
				Credentials: connections.Credentials{Password: "secret"},
			},
			{
				Host:        hosts.Profile{ID: "saved-pw-auto", Hostname: "1.2.3.4", Port: 22, Username: "root", AuthMode: hosts.AuthAuto},
				Credentials: connections.Credentials{Password: "secret"},
			},
			{
				Host:        hosts.Profile{ID: "saved-pw-key", Hostname: "1.2.3.4", Port: 22, Username: "root", AuthMode: hosts.AuthKey},
				Credentials: connections.Credentials{Password: "secret"},
			},
			{
				Host: hosts.Profile{ID: "h3", Hostname: "1.2.3.4", Port: 22, AuthMode: hosts.AuthKey},
				Jump: &connections.Hop{Host: hosts.Profile{ID: "jump", Hostname: "5.6.7.8", Port: 22}},
			},
			{Host: hosts.Profile{ID: "sshcfg:-oProxyCommand=bad", Hostname: "1.2.3.4", Port: 22, AuthMode: hosts.AuthAuto}},
			{Host: hosts.Profile{ID: "h4", Hostname: "1.2.3.4", Port: 22, Username: "bad user", AuthMode: hosts.AuthKey}},
			{Host: hosts.Profile{ID: "h5", Hostname: "1.2.3.4", Port: 22, IdentityFile: "/tmp/a\nb", AuthMode: hosts.AuthKey}},
		}
		for i, target := range cases {
			if args, ok := buildCompressedSSHArgs(target, 54323, 8080); ok {
				test.Fatalf("case %d unexpectedly accepted: %v", i, args)
			}
		}
	})

	test.Run("detects OpenSSH DEBUG1 readiness for exact relayPort and bind failure lines", func(test *testing.T) {
		for _, readyLine := range []string{
			"debug1: Local forwarding listening on 127.0.0.1 port 54321.",
			"debug1: Entering interactive session.",
		} {
			if !isCompressedForwardReadyLine(readyLine, 54321) {
				test.Fatalf("missed ready line: %q", readyLine)
			}
		}
		for _, otherLine := range []string{
			"debug1: Local forwarding listening on 127.0.0.1 port 8080.",
			"debug1: Local forwarding listening on 127.0.0.1 port 543210.",
		} {
			if isCompressedForwardReadyLine(otherLine, 54321) {
				test.Fatalf("falsely matched unrelated port line: %q", otherLine)
			}
		}
		for _, failLine := range []string{
			"bind [127.0.0.1]:54321: Address already in use",
			"channel_setup_fwd_listener_tcpip: cannot listen to port: 54321\nCannot listen to port: 54321",
			"Error: remote port forwarding failed / Could not request local forwarding.",
		} {
			if !isCompressedForwardBindFailure(failLine) {
				test.Fatalf("missed bind failure line: %q", failLine)
			}
		}
	})

	test.Run("Windows ProxyCommand quoting, bounded stderr tail, and sh -c port discovery", func(test *testing.T) {
		if got, err := shellQuoteForOS("a b", "windows"); err != nil || got != `"a b"` {
			test.Fatalf("unexpected windows space quote: %q %v", got, err)
		}
		for _, bad := range []string{"a%TEMP%", `a"b`, "a&calc", "a\nb"} {
			if got, err := shellQuoteForOS(bad, "windows"); err == nil {
				test.Fatalf("accepted unsafe windows target %q -> %q", bad, got)
			}
		}
		if got, err := shellQuoteForOS("a'b", "linux"); err != nil || got != `'a'\''b'` {
			test.Fatalf("unexpected posix quote: %q %v", got, err)
		}
		var buf boundedStderr
		for i := 0; i < 20; i++ {
			_, _ = buf.Write([]byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ\n"))
		}
		if len(buf.String()) > proxyStderrLimit {
			test.Fatalf("boundedStderr exceeded limit: %d", len(buf.String()))
		}
		if !strings.HasPrefix(portDiscoveryScript, "sh -c '") || strings.Contains(portDiscoveryScript, "\n") {
			test.Fatalf("portDiscoveryScript must be a single-line sh -c script for fish/csh/tcsh compatibility")
		}
	})
}

func TestCompressedForwarderRejectsIPv6Target(test *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()

	var accepted atomic.Int64
	acceptedCh := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			select {
			case acceptedCh <- struct{}{}:
			default:
			}
			_ = conn.Close()
		}
	}()

	fwd := &compressedForwarder{
		relayAddr: listener.Addr().String(),
		dialer:    net.Dialer{Timeout: time.Second},
		closed:    make(chan struct{}),
		exited:    make(chan struct{}),
	}

	for _, addr := range []string{"[::1]:5173", "[::]:8080", "[fe80::1%en0]:3000"} {
		conn, err := fwd.DialContext(context.Background(), "tcp", addr)
		if conn != nil {
			_ = conn.Close()
			test.Fatalf("expected IPv6 target %q to be rejected", addr)
		}
		problem := fault.As(err)
		if problem == nil || problem.Code != "tunnel_target_refused" {
			test.Fatalf("expected tunnel_target_refused for %q, got %v", addr, err)
		}
	}
	if got := accepted.Load(); got != 0 {
		test.Fatalf("expected zero relay connections for IPv6 targets, got %d", got)
	}

	conn, err := fwd.DialContext(context.Background(), "tcp", "127.0.0.1:5173")
	if err != nil {
		test.Fatalf("expected IPv4 target to dial relay, got %v", err)
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-acceptedCh:
	case <-timer.C:
		_ = conn.Close()
		test.Fatal("timed out waiting for relay listener to accept IPv4 connection")
	}
	_ = conn.Close()
	_ = listener.Close()
	<-done
	if got := accepted.Load(); got != 1 {
		test.Fatalf("expected exactly one relay connection for IPv4 target, got %d", got)
	}
}
