package sshtransport

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

// TestMain doubles as the fake ssh subprocess for
// TestCompressedForwarderReapsExitedAfterCloseTimeout: with
// SSHW_TEST_FAKE_SSH_MODE=relay the test binary acts as the relay process and
// starts a descendant in its own process group; with =descendant it holds the
// inherited stdout and stderr descriptors open until the test kills it.
func TestMain(main *testing.M) {
	switch os.Getenv("SSHW_TEST_FAKE_SSH_MODE") {
	case "relay":
		runFakeSSHRelay()
	case "descendant":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(main.Run())
}

func runFakeSSHRelay() {
	descendant := exec.Command(os.Args[0], "descendant")
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "SSHW_TEST_FAKE_SSH_MODE=") {
			continue
		}
		env = append(env, entry)
	}
	descendant.Env = append(env, "SSHW_TEST_FAKE_SSH_MODE=descendant")
	descendant.Stdin = nil
	descendant.Stdout = os.Stdout
	descendant.Stderr = os.Stderr
	// Explicitly move the descendant into its own process group so it
	// survives termination of the relay's process group while keeping the
	// inherited stdout/stderr descriptors open.
	configureChildProcessGroup(descendant)
	if err := descendant.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh relay: start descendant: %v\n", err)
		os.Exit(2)
	}
	if err := os.WriteFile(os.Getenv("SSHW_TEST_DESCENDANT_PID"), []byte(strconv.Itoa(descendant.Process.Pid)+"\n"), 0600); err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh relay: record descendant pid: %v\n", err)
		os.Exit(3)
	}
	fmt.Fprintln(os.Stderr, "debug1: Entering interactive session.")
	time.Sleep(time.Minute)
	os.Exit(0)
}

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
			{
				Host:        hosts.Profile{ID: "inline-key", Hostname: "1.2.3.4", Port: 22, Username: "root", AuthMode: hosts.AuthAuto},
				Credentials: connections.Credentials{PrivateKey: "-----BEGIN OPENSSH PRIVATE KEY-----"},
			},
			{
				Host:        hosts.Profile{ID: "inline-passphrase", Hostname: "1.2.3.4", Port: 22, Username: "root", AuthMode: hosts.AuthKey},
				Credentials: connections.Credentials{Passphrase: "secret"},
			},
			{
				Host: hosts.Profile{
					ID:            "multi-identity",
					Hostname:      "1.2.3.4",
					Port:          22,
					Username:      "root",
					AuthMode:      hosts.AuthKey,
					IdentityFiles: []string{"/home/u/.ssh/id_ed25519", "/home/u/.ssh/id_rsa"},
				},
			},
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

func TestBuildCompressedSSHArgsWithAgentOption(test *testing.T) {
	target := connections.Target{Host: hosts.Profile{
		ID:            "single-identity",
		Hostname:      "example.internal",
		Port:          2222,
		Username:      "deploy",
		AuthMode:      hosts.AuthKey,
		IdentityFiles: []string{"/home/u/.ssh/id_ed25519"},
	}}
	if _, ok := buildCompressedSSHArgs(target, 54321, 8125); !ok {
		test.Fatal("expected host with a single IdentityFiles entry to remain eligible")
	}

	args, ok := buildCompressedSSHArgsWithAgent(target, 54321, 8125, false)
	if !ok {
		test.Fatal("expected valid args with agent disallowed")
	}
	foundIdentityOption := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-o" && args[i+1] == "IdentityAgent=none" {
			foundIdentityOption = true
		}
	}
	if !foundIdentityOption {
		test.Fatalf("missing IdentityAgent=none in %v", args)
	}
	if len(args) < 2 || args[len(args)-2] != "--" || args[len(args)-1] != "example.internal" {
		test.Fatalf("IdentityAgent option must precede destination: %v", args)
	}

	allowArgs, ok := buildCompressedSSHArgsWithAgent(target, 54321, 8125, true)
	if !ok {
		test.Fatal("expected valid args with agent allowed")
	}
	for i := 0; i+1 < len(allowArgs); i++ {
		if allowArgs[i] == "-o" && allowArgs[i+1] == "IdentityAgent=none" {
			test.Fatalf("unexpected IdentityAgent=none when agent allowed: %v", allowArgs)
		}
	}
}

func TestCompressedForwardChildEnvFiltersAgentOnly(test *testing.T) {
	base := []string{"PATH=/usr/bin", "SSH_AUTH_SOCK=/tmp/agent.sock", "HOME=/home/u", "ssh_auth_sock=/tmp/other.sock", "SSH_AUTH_SOCK="}
	filtered := compressedForwardChildEnv(base, false)
	want := []string{"PATH=/usr/bin", "HOME=/home/u"}
	if !slices.Equal(filtered, want) {
		test.Fatalf("filtered environment = %v, want %v", filtered, want)
	}
	if len(base) != 5 || base[1] != "SSH_AUTH_SOCK=/tmp/agent.sock" {
		test.Fatalf("input environment was mutated: %v", base)
	}
	if inherited := compressedForwardChildEnv(base, true); inherited != nil {
		test.Fatalf("allowAgent=true should inherit parent environment, got %v", inherited)
	}
}

func TestCompressedForwarderAgentIsolation(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("POSIX shell fixture")
	}
	cases := []struct {
		name            string
		allowAgent      bool
		wantAgentState  string
		wantIdentityOpt bool
	}{
		{name: "agent disallowed strips env and sets IdentityAgent=none", allowAgent: false, wantAgentState: "absent", wantIdentityOpt: true},
		{name: "agent allowed keeps environment and default agent", allowAgent: true, wantAgentState: "match", wantIdentityOpt: false},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			dir := test.TempDir()
			agentCapture := filepath.Join(dir, "agent.txt")
			argsCapture := filepath.Join(dir, "args.txt")
			script := filepath.Join(dir, "ssh")
			content := "#!/bin/sh\n" +
				"if [ \"${SSH_AUTH_SOCK-}\" = \"/tmp/sshw-agent.sock\" ]; then\n" +
				"  printf 'match\\n' > \"$SSHW_TEST_AGENT_CAPTURE\"\n" +
				"elif [ -n \"${SSH_AUTH_SOCK-}\" ]; then\n" +
				"  printf 'other\\n' > \"$SSHW_TEST_AGENT_CAPTURE\"\n" +
				"else\n" +
				"  printf 'absent\\n' > \"$SSHW_TEST_AGENT_CAPTURE\"\n" +
				"fi\n" +
				"printf '%s\\n' \"$@\" > \"$SSHW_TEST_ARGS_CAPTURE\"\n" +
				"printf 'debug1: Entering interactive session.\\n' >&2\n" +
				"exec sleep 30\n"
			if err := os.WriteFile(script, []byte(content), 0755); err != nil {
				test.Fatal(err)
			}
			test.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			test.Setenv("SSH_AUTH_SOCK", "/tmp/sshw-agent.sock")
			test.Setenv("SSHW_TEST_AGENT_CAPTURE", agentCapture)
			test.Setenv("SSHW_TEST_ARGS_CAPTURE", argsCapture)

			connector := &Connector{options: Options{AllowAgent: tc.allowAgent}}
			shared := &lease{closed: make(chan struct{})}
			target := connections.Target{
				Host:   hosts.Profile{ID: "sshcfg:alias", Hostname: "10.0.0.9", Port: 22, AuthMode: hosts.AuthAuto},
				Shared: shared,
			}
			forwarder, ok := connector.tryOpenCompressedForwarder(context.Background(), target, 8080)
			if !ok || forwarder == nil {
				test.Fatal("expected compressed forwarder using fake ssh")
			}
			defer forwarder.Close()

			agentData, err := os.ReadFile(agentCapture)
			if err != nil {
				test.Fatalf("fake ssh did not capture agent state: %v", err)
			}
			gotAgentState := strings.TrimSpace(string(agentData))
			if gotAgentState != tc.wantAgentState {
				test.Fatalf("SSH_AUTH_SOCK state = %q, want %q", gotAgentState, tc.wantAgentState)
			}
			argsData, err := os.ReadFile(argsCapture)
			if err != nil {
				test.Fatalf("fake ssh did not capture args: %v", err)
			}
			gotIdentityOpt := strings.Contains(string(argsData), "IdentityAgent=none")
			if gotIdentityOpt != tc.wantIdentityOpt {
				test.Fatalf("IdentityAgent=none present=%v, want %v\n%s", gotIdentityOpt, tc.wantIdentityOpt, argsData)
			}
		})
	}
}

func TestCompressedForwarderReapsExitedAfterCloseTimeout(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("POSIX process-group fixture")
	}
	executable, err := os.Executable()
	if err != nil {
		test.Fatal(err)
	}
	dir := test.TempDir()
	pidFile := filepath.Join(dir, "descendant.pid")
	if err := os.Symlink(executable, filepath.Join(dir, "ssh")); err != nil {
		test.Fatal(err)
	}
	test.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	test.Setenv("SSHW_TEST_FAKE_SSH_MODE", "relay")
	test.Setenv("SSHW_TEST_DESCENDANT_PID", pidFile)

	connector := &Connector{}
	shared := &lease{closed: make(chan struct{})}
	target := connections.Target{
		Host:   hosts.Profile{ID: "sshcfg:alias", Hostname: "10.0.0.9", Port: 22, AuthMode: hosts.AuthAuto},
		Shared: shared,
	}
	raw, ok := connector.tryOpenCompressedForwarder(context.Background(), target, 8080)
	if !ok || raw == nil {
		test.Fatal("expected compressed forwarder using fake ssh")
	}
	forwarder, ok := raw.(*compressedForwarder)
	if !ok {
		test.Fatalf("unexpected forwarder type %T", raw)
	}
	defer forwarder.Close()

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		test.Fatalf("fake ssh did not record descendant pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		test.Fatalf("invalid descendant pid %q: %v", pidBytes, err)
	}
	descendant, err := os.FindProcess(pid)
	if err != nil {
		test.Fatalf("find descendant process %d: %v", pid, err)
	}
	test.Cleanup(func() {
		_ = descendant.Kill()
		_, _ = descendant.Wait()
	})
	if err := descendant.Signal(syscall.Signal(0)); err != nil {
		test.Fatalf("descendant %d is not running before Close: %v", pid, err)
	}
	select {
	case <-forwarder.exited:
		test.Fatal("relay exited before Close; fixture never exercised the close timeout")
	default:
	}

	// Keep the test quick while still exercising the bounded Close timeout:
	// the descendant lives in its own process group and keeps the inherited
	// stdout/stderr descriptors open after the relay process is killed.
	forwarder.closeTimeout = 200 * time.Millisecond
	closeStart := time.Now()
	if err := forwarder.Close(); err != nil {
		test.Fatal(err)
	}
	elapsed := time.Since(closeStart)
	if elapsed < forwarder.closeTimeout {
		test.Fatalf("Close returned after %v, before the %v timeout: the descendant did not hold the relay's descriptors", elapsed, forwarder.closeTimeout)
	}
	if elapsed > 3*time.Second {
		test.Fatalf("Close took too long: %v", elapsed)
	}
	if err := descendant.Signal(syscall.Signal(0)); err != nil {
		test.Fatalf("descendant %d did not survive relay termination: %v", pid, err)
	}
	select {
	case <-forwarder.exited:
	case <-time.After(2 * time.Second):
		test.Fatal("exited channel stayed open after Close; inherited stdout/stderr blocked cmd.Wait")
	}
	if forwarder.cmd.ProcessState == nil {
		test.Fatal("relay process was not reaped after exited closed")
	}
}

func TestCompressedForwarderCloseIsBoundedWhenExitedNeverCloses(test *testing.T) {
	fwd := &compressedForwarder{
		closed:       make(chan struct{}),
		exited:       make(chan struct{}),
		closeTimeout: 80 * time.Millisecond,
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		_ = fwd.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		test.Fatal("Close blocked forever waiting for exited channel")
	}
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		test.Fatalf("Close returned before bounded timeout: %v", elapsed)
	}
	select {
	case <-fwd.Done():
	default:
		test.Fatal("Close did not mark forwarder done after timeout")
	}

	exited := make(chan struct{})
	close(exited)
	quick := &compressedForwarder{closed: make(chan struct{}), exited: exited, closeTimeout: time.Second}
	quickStart := time.Now()
	if err := quick.Close(); err != nil {
		test.Fatal(err)
	}
	if elapsed := time.Since(quickStart); elapsed > 500*time.Millisecond {
		test.Fatalf("Close waited after exited was already closed: %v", elapsed)
	}
}
