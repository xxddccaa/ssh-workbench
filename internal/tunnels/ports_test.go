package tunnels

import (
	"context"
	"io"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

func TestParseSSOutput(test *testing.T) {
	raw := `LISTEN 0 4096 127.0.0.1:5173 0.0.0.0:* users:(("node",pid=1234,fd=21))
LISTEN 0 128 0.0.0.0:8080 0.0.0.0:* users:(("python3",pid=42,fd=3))
LISTEN 0 128 [::1]:5173 [::]:*
LISTEN 0 128 127.0.0.53%lo:53 0.0.0.0:*
`
	ports, supported := ParsePortDiscovery(raw)
	if !supported {
		test.Fatal("expected supported")
	}
	if len(ports) != 3 {
		test.Fatalf("expected 3 deduplicated ports, got %+v", ports)
	}
	if ports[0].Port != 53 || !ports[0].LocalOnly {
		test.Fatalf("unexpected port 53: %+v", ports[0])
	}
	if ports[1].Port != 5173 || ports[1].Process != "node" || !ports[1].LocalOnly {
		test.Fatalf("unexpected port 5173: %+v", ports[1])
	}
	if ports[2].Port != 8080 || ports[2].Process != "python3" || ports[2].LocalOnly {
		test.Fatalf("unexpected port 8080: %+v", ports[2])
	}
}

func TestParseProcNetTCP(test *testing.T) {
	raw := `__PROC_TCP__
  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 12345
   1: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 23456
   2: 0100007F:1F90 0100007F:ABCD 01 00000000:00000000 00:00000000 00000000  1000        0 34567
__PROC_TCP6__
   0: 00000000000000000000000001000000:1435 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 99
`
	ports, supported := ParsePortDiscovery(raw)
	if !supported || len(ports) != 3 {
		test.Fatalf("unexpected ports: supported=%v ports=%+v", supported, ports)
	}
	if ports[0].Port != 22 || ports[0].LocalOnly {
		test.Fatalf("expected 22 non-loopback: %+v", ports[0])
	}
	if ports[1].Port != 3000 || ports[1].BindAddr != "127.0.0.1" || !ports[1].LocalOnly {
		test.Fatalf("expected 3000 loopback: %+v", ports[1])
	}
	if ports[2].Port != 5173 || ports[2].BindAddr != "::1" || !ports[2].LocalOnly {
		test.Fatalf("expected 5173 IPv6 loopback: %+v", ports[2])
	}
}

func TestParseLsofOutputAndUnsupported(test *testing.T) {
	raw := `__LSOF__
COMMAND   PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME
node    12345   xd   21u  IPv6  0x123      0t0  TCP [::1]:3000 (LISTEN)
python3  9999   xd    3u  IPv4  0x456      0t0  TCP *:8000 (LISTEN)
`
	ports, supported := ParsePortDiscovery(raw)
	if !supported || len(ports) != 2 {
		test.Fatalf("unexpected lsof result: supported=%v ports=%+v", supported, ports)
	}
	if ports[0].Port != 3000 || ports[0].Process != "node" || !ports[0].LocalOnly {
		test.Fatalf("unexpected 3000: %+v", ports[0])
	}
	if ports[1].Port != 8000 || ports[1].Process != "python3" || ports[1].LocalOnly {
		test.Fatalf("unexpected 8000: %+v", ports[1])
	}
	if _, supported := ParsePortDiscovery("__UNSUPPORTED__"); supported {
		test.Fatal("expected unsupported")
	}
}

type stubTargets struct {
	target connections.Target
}

func (s stubTargets) Target(owner, _ string) (connections.Target, error) {
	t := s.target
	t.Owner = owner
	return t, nil
}

type stubTransport struct{}

func (stubTransport) Alive() bool { return true }

type stubSharedAdapter struct {
	ports  []ListeningPort
	target string
	done   chan struct{}
}

func (a *stubSharedAdapter) DiscoverPorts(context.Context, connections.Target) ([]ListeningPort, bool, error) {
	return append([]ListeningPort(nil), a.ports...), true, nil
}

func (a *stubSharedAdapter) OpenSharedForwarder(connections.Target) (Forwarder, error) {
	return &stubForwarder{addr: a.target, done: a.done}, nil
}

type stubForwarder struct {
	addr string
	done chan struct{}
}

func (f *stubForwarder) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, f.addr)
}
func (f *stubForwarder) Done() <-chan struct{} { return f.done }
func (f *stubForwarder) Close() error          { return nil }

func TestSessionForwardsAutoFallbackAndRelay(test *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	echoPort := echo.Addr().(*net.TCPAddr).Port

	// Occupy echoPort locally? It already is occupied by `echo`, so Start with
	// localPort=0 must automatically fall back to another free loopback port!
	done := make(chan struct{})
	adapter := &stubSharedAdapter{
		ports:  []ListeningPort{{Port: echoPort, BindAddr: "127.0.0.1", Process: "echo", LocalOnly: true}},
		target: echo.Addr().String(),
		done:   done,
	}
	sf := NewSessionForwards(context.Background(), stubTargets{
		target: connections.Target{Host: hosts.Profile{ID: "h1", Name: "dev"}, Shared: stubTransport{}},
	}, adapter)
	defer sf.Close()

	started, err := sf.Start(context.Background(), "owner", "t1", echoPort, 0)
	if err != nil {
		test.Fatal(err)
	}
	if started.ListenPort == echoPort {
		test.Fatalf("expected fallback local port when %d is busy", echoPort)
	}
	client, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", "0"))
	if err == nil {
		client.Close()
	}
	conn, err := net.Dial("tcp", net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort)))
	if err != nil {
		test.Fatal(err)
	}
	_, _ = conn.Write([]byte("ping-forward"))
	buf := make([]byte, 12)
	if _, err := io.ReadFull(conn, buf); err != nil {
		test.Fatal(err)
	}
	conn.Close()
	if string(buf) != "ping-forward" {
		test.Fatalf("unexpected echo payload: %q", buf)
	}
	discovered, err := sf.Discover(context.Background(), "owner", "t1")
	if err != nil {
		test.Fatal(err)
	}
	if len(discovered.Ports) != 1 || discovered.Ports[0].ForwardID != started.ID || discovered.Ports[0].LocalPort != started.ListenPort {
		test.Fatalf("expected forward merged into discovery: %+v", discovered)
	}
	if len(sf.ListOwner("other")) != 0 {
		test.Fatal("expected other owner to see zero forwards")
	}
	if got := sf.ListOwner("owner"); len(got) != 1 || got[0].ID != started.ID {
		test.Fatalf("expected owner to list active forward, got %+v", got)
	}
	if err := sf.Stop("owner", "t1", started.ID); err != nil {
		test.Fatalf("stop active forward: %v", err)
	}
	if got := sf.ListOwner("owner"); len(got) != 0 {
		test.Fatalf("expected zero forwards after stop, got %+v", got)
	}

	// Closing the shared SSH transport stops an active session forward automatically.
	restarted, err := sf.Start(context.Background(), "owner", "t1", echoPort, 0)
	if err != nil {
		test.Fatal(err)
	}
	if got := sf.ListOwner("owner"); len(got) != 1 || got[0].ID != restarted.ID {
		test.Fatalf("expected restarted forward in owner list, got %+v", got)
	}
	close(done)
	deadline := time.Now().Add(2 * time.Second)
	for len(sf.ListOwner("owner")) != 0 {
		if time.Now().After(deadline) {
			test.Fatalf("expected forward to stop automatically when transport closes, got %+v", sf.ListOwner("owner"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestListenLocalWithFallbackStrategy(test *testing.T) {
	// Pick three adjacent free ports by probing base, base+1, and base+2.
	var first, second, third net.Listener
	var base int
	for range 30 {
		l1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			test.Fatal(err)
		}
		p := l1.Addr().(*net.TCPAddr).Port
		if p >= 65534 {
			_ = l1.Close()
			continue
		}
		l2, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p+1)))
		if err != nil {
			_ = l1.Close()
			continue
		}
		l3, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p+2)))
		if err != nil {
			_ = l1.Close()
			_ = l2.Close()
			continue
		}
		first, second, third, base = l1, l2, l3, p
		break
	}
	if first == nil || second == nil || third == nil {
		test.Fatal("failed to allocate three adjacent test ports")
	}
	test.Cleanup(func() { _ = first.Close() })
	test.Cleanup(func() { _ = second.Close() })
	test.Cleanup(func() { _ = third.Close() })

	// 0. Explicit requestedLocalPort while busy returns 409 port_in_use.
	if _, _, err := listenLocalWithFallback(base, base); err == nil || fault.As(err).Status != 409 {
		test.Fatalf("expected 409 port_in_use for explicit busy port, got %v", err)
	}

	// 1. All three occupied -> random fallback port (none of base, base+1, base+2).
	fallback, fallbackPort, err := listenLocalWithFallback(base, 0)
	if err != nil {
		test.Fatal(err)
	}
	fallback.Close()
	if fallbackPort == base || fallbackPort == base+1 || fallbackPort == base+2 || fallbackPort <= 0 {
		test.Fatalf("expected random port when %d-%d are busy, got %d", base, base+2, fallbackPort)
	}

	// 2. base and base+1 occupied, base+2 free -> increments to base+2.
	_ = third.Close()
	plusTwo, plusTwoPort, err := listenLocalWithFallback(base, 0)
	if err != nil {
		test.Fatal(err)
	}
	plusTwo.Close()
	if plusTwoPort != base+2 {
		test.Fatalf("expected +2 fallback port %d, got %d", base+2, plusTwoPort)
	}

	// 3. base occupied, base+1 free -> increments to base+1.
	_ = second.Close()
	plusOne, plusOnePort, err := listenLocalWithFallback(base, 0)
	if err != nil {
		test.Fatal(err)
	}
	plusOne.Close()
	if plusOnePort != base+1 {
		test.Fatalf("expected +1 fallback port %d, got %d", base+1, plusOnePort)
	}

	// 4. base free -> keeps matching base port.
	_ = first.Close()
	same, samePort, err := listenLocalWithFallback(base, 0)
	if err != nil {
		test.Fatal(err)
	}
	same.Close()
	if samePort != base {
		test.Fatalf("expected matching port %d, got %d", base, samePort)
	}

	// 5. Max port 65535 skips 65536/65537 and succeeds on either 65535 or a random port.
	maxListener, maxPort, err := listenLocalWithFallback(65535, 0)
	if err != nil {
		test.Fatal(err)
	}
	maxListener.Close()
	if maxPort < 1 || maxPort > 65535 {
		test.Fatalf("unexpected port for 65535 fallback: %d", maxPort)
	}
}

type recordingForwarder struct {
	mu    sync.Mutex
	addrs []string
	done  chan struct{}
	dial  func(ctx context.Context, network, address string) (net.Conn, error)
}

func (f *recordingForwarder) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	f.mu.Lock()
	f.addrs = append(f.addrs, address)
	f.mu.Unlock()
	return f.dial(ctx, network, address)
}

func (f *recordingForwarder) dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.addrs...)
}

func (f *recordingForwarder) Done() <-chan struct{} { return f.done }
func (f *recordingForwarder) Close() error          { return nil }

type recordingAdapter struct {
	ports     []ListeningPort
	forwarder Forwarder
}

func (a *recordingAdapter) DiscoverPorts(context.Context, connections.Target) ([]ListeningPort, bool, error) {
	return append([]ListeningPort(nil), a.ports...), true, nil
}

func (a *recordingAdapter) OpenSharedForwarder(connections.Target) (Forwarder, error) {
	return a.forwarder, nil
}

type sessionForwardRecordingAdapter struct {
	ports            []ListeningPort
	sharedForwarder  Forwarder
	sessionForwarder Forwarder
	sharedCalls      atomic.Int64
	sessionCalls     atomic.Int64
}

func (a *sessionForwardRecordingAdapter) DiscoverPorts(context.Context, connections.Target) ([]ListeningPort, bool, error) {
	return append([]ListeningPort(nil), a.ports...), true, nil
}

func (a *sessionForwardRecordingAdapter) OpenSharedForwarder(connections.Target) (Forwarder, error) {
	a.sharedCalls.Add(1)
	return a.sharedForwarder, nil
}

func (a *sessionForwardRecordingAdapter) OpenSessionForwarder(context.Context, connections.Target, int) (Forwarder, error) {
	a.sessionCalls.Add(1)
	return a.sessionForwarder, nil
}

func pipeEchoConn(payloadPrefix string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		buf := make([]byte, 128)
		n, err := server.Read(buf)
		if err != nil {
			return
		}
		_, _ = server.Write([]byte(payloadPrefix + string(buf[:n])))
	}()
	return client, nil
}

func TestSessionForwardsFallbackToIPv6Loopback(test *testing.T) {
	cases := []struct {
		name       string
		refusedErr error
	}{
		{name: "fault tunnel_target_refused", refusedErr: fault.New(502, "tunnel_target_refused", "refused")},
		{name: "raw syscall ECONNREFUSED", refusedErr: syscall.ECONNREFUSED},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			const remotePort = 5173
			ipv4Addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
			ipv6Addr := net.JoinHostPort("::1", strconv.Itoa(remotePort))
			fwd := &recordingForwarder{
				done: make(chan struct{}),
				dial: func(_ context.Context, _, address string) (net.Conn, error) {
					if address == ipv4Addr {
						return nil, tc.refusedErr
					}
					return pipeEchoConn("v6:")
				},
			}
			sf := NewSessionForwards(context.Background(), stubTargets{
				target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
			}, &recordingAdapter{forwarder: fwd})
			defer sf.Close()

			started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
			if err != nil {
				test.Fatal(err)
			}
			localAddr := net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort))
			if got := roundTrip(test, localAddr, "vite"); got != "v6:vite" {
				test.Fatalf("expected v6:vite, got %q", got)
			}
			gotDials := fwd.dialed()
			if len(gotDials) != 2 || gotDials[0] != ipv4Addr || gotDials[1] != ipv6Addr {
				test.Fatalf("expected [%s %s], got %v", ipv4Addr, ipv6Addr, gotDials)
			}
			waitForCondition(test, 2*time.Second, "byte counters incremented", func() bool {
				list := sf.ListOwner("owner")
				return len(list) == 1 && list[0].BytesSent > 0 && list[0].BytesReceived > 0
			})
			// Subsequent connections should reuse the learned IPv6 preference directly.
			if got := roundTrip(test, localAddr, "hmr"); got != "v6:hmr" {
				test.Fatalf("expected v6:hmr, got %q", got)
			}
			gotDials = fwd.dialed()
			if len(gotDials) != 3 || gotDials[2] != ipv6Addr {
				test.Fatalf("expected third dial straight to %s, got %v", ipv6Addr, gotDials)
			}
		})
	}
}

func TestSessionForwardsPrefersDiscoveredIPv6BindAddr(test *testing.T) {
	const remotePort = 5174
	ipv4Addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
	ipv6Addr := net.JoinHostPort("::1", strconv.Itoa(remotePort))

	test.Run("dials discovered ::1 first", func(test *testing.T) {
		fwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address != ipv6Addr {
					return nil, fault.New(502, "tunnel_target_refused", "unexpected ipv4")
				}
				return pipeEchoConn("ok:")
			},
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, &recordingAdapter{
			ports:     []ListeningPort{{Port: remotePort, BindAddr: "::1", Process: "node", LocalOnly: true}},
			forwarder: fwd,
		})
		defer sf.Close()

		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
		if err != nil {
			test.Fatal(err)
		}
		localAddr := net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort))
		if got := roundTrip(test, localAddr, "next"); got != "ok:next" {
			test.Fatalf("expected ok:next, got %q", got)
		}
		gotDials := fwd.dialed()
		if len(gotDials) != 1 || gotDials[0] != ipv6Addr {
			test.Fatalf("expected single dial to %s, got %v", ipv6Addr, gotDials)
		}
		sf.CloseOwner("owner")
		sf.mu.Lock()
		remaining := len(sf.discovered)
		sf.mu.Unlock()
		if remaining != 0 {
			test.Fatalf("expected CloseOwner to clear discovered cache, got %d entries", remaining)
		}
	})

	test.Run("falls back from discovered ::1 to 127.0.0.1 when refused", func(test *testing.T) {
		fwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address == ipv6Addr {
					return nil, fault.New(502, "tunnel_target_refused", "refused")
				}
				return pipeEchoConn("v4:")
			},
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, &recordingAdapter{
			ports:     []ListeningPort{{Port: remotePort, BindAddr: "::1", Process: "node", LocalOnly: true}},
			forwarder: fwd,
		})
		defer sf.Close()

		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
		if err != nil {
			test.Fatal(err)
		}
		localAddr := net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort))
		if got := roundTrip(test, localAddr, "api"); got != "v4:api" {
			test.Fatalf("expected v4:api, got %q", got)
		}
		gotDials := fwd.dialed()
		if len(gotDials) != 2 || gotDials[0] != ipv6Addr || gotDials[1] != ipv4Addr {
			test.Fatalf("expected [%s %s], got %v", ipv6Addr, ipv4Addr, gotDials)
		}
	})
}

func TestSessionForwardsNoFallbackOnTransportClosedOrContextCancel(test *testing.T) {
	test.Run("terminal_transport_closed does not retry", func(test *testing.T) {
		fwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(context.Context, string, string) (net.Conn, error) {
				return nil, fault.New(409, "terminal_transport_closed", "closed")
			},
		}
		r := &sessionForwardRuntime{remotePort: 3000, forwarder: fwd}
		conn, err := dialSessionRemote(context.Background(), r)
		if conn != nil {
			_ = conn.Close()
		}
		if fault.As(err).Code != "terminal_transport_closed" {
			test.Fatalf("expected terminal_transport_closed, got %v", err)
		}
		if got := fwd.dialed(); len(got) != 1 {
			test.Fatalf("expected 1 dial attempt, got %v", got)
		}
	})

	test.Run("closed forwarder Done channel does not retry", func(test *testing.T) {
		done := make(chan struct{})
		fwd := &recordingForwarder{
			done: done,
			dial: func(context.Context, string, string) (net.Conn, error) {
				close(done)
				return nil, fault.New(502, "tunnel_target_refused", "refused")
			},
		}
		r := &sessionForwardRuntime{remotePort: 3000, forwarder: fwd}
		conn, err := dialSessionRemote(context.Background(), r)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			test.Fatal("expected dial error")
		}
		if got := fwd.dialed(); len(got) != 1 {
			test.Fatalf("expected 1 dial attempt when forwarder done is closed, got %v", got)
		}
	})

	test.Run("cancelled context does not retry", func(test *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(context.Context, string, string) (net.Conn, error) {
				cancel()
				return nil, fault.New(502, "tunnel_target_refused", "refused")
			},
		}
		r := &sessionForwardRuntime{remotePort: 3000, forwarder: fwd}
		conn, err := dialSessionRemote(ctx, r)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			test.Fatal("expected dial error")
		}
		if got := fwd.dialed(); len(got) != 1 {
			test.Fatalf("expected 1 dial attempt when context canceled, got %v", got)
		}
	})
}

func TestSessionForwardsSessionForwardAdapterIPv6Preference(test *testing.T) {
	test.Run("skips OpenSessionForwarder for discovered ::1", func(test *testing.T) {
		const remotePort = 5175
		ipv6Addr := net.JoinHostPort("::1", strconv.Itoa(remotePort))
		sharedFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address != ipv6Addr {
					return nil, fault.New(502, "tunnel_target_refused", "unexpected address")
				}
				return pipeEchoConn("shared-v6:")
			},
		}
		sessionFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(context.Context, string, string) (net.Conn, error) {
				return pipeEchoConn("session-v4:")
			},
		}
		adapter := &sessionForwardRecordingAdapter{
			ports:            []ListeningPort{{Port: remotePort, BindAddr: "::1", Process: "node", LocalOnly: true}},
			sharedForwarder:  sharedFwd,
			sessionForwarder: sessionFwd,
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, adapter)
		defer sf.Close()

		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
		if err != nil {
			test.Fatal(err)
		}
		if got := adapter.sessionCalls.Load(); got != 0 {
			test.Fatalf("expected OpenSessionForwarder to be skipped for ::1, got %d calls", got)
		}
		if got := adapter.sharedCalls.Load(); got != 1 {
			test.Fatalf("expected OpenSharedForwarder to be called once for ::1, got %d calls", got)
		}
		localAddr := net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort))
		if got := roundTrip(test, localAddr, "vite"); got != "shared-v6:vite" {
			test.Fatalf("expected shared-v6:vite, got %q", got)
		}
		if gotDials := sharedFwd.dialed(); len(gotDials) != 1 || gotDials[0] != ipv6Addr {
			test.Fatalf("expected single shared dial to %s, got %v", ipv6Addr, gotDials)
		}
		if gotDials := sessionFwd.dialed(); len(gotDials) != 0 {
			test.Fatalf("expected no session forwarder dials, got %v", gotDials)
		}
	})

	test.Run("uses OpenSessionForwarder for discovered 127.0.0.1", func(test *testing.T) {
		const remotePort = 5176
		ipv4Addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
		sharedFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(context.Context, string, string) (net.Conn, error) {
				return pipeEchoConn("shared:")
			},
		}
		sessionFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address != ipv4Addr {
					return nil, fault.New(502, "tunnel_target_refused", "unexpected address")
				}
				return pipeEchoConn("session-v4:")
			},
		}
		adapter := &sessionForwardRecordingAdapter{
			ports:            []ListeningPort{{Port: remotePort, BindAddr: "127.0.0.1", Process: "node", LocalOnly: true}},
			sharedForwarder:  sharedFwd,
			sessionForwarder: sessionFwd,
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, adapter)
		defer sf.Close()

		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
		if err != nil {
			test.Fatal(err)
		}
		if got := adapter.sessionCalls.Load(); got != 1 {
			test.Fatalf("expected OpenSessionForwarder to be called once for 127.0.0.1, got %d calls", got)
		}
		if got := adapter.sharedCalls.Load(); got != 0 {
			test.Fatalf("expected OpenSharedForwarder not to be called for 127.0.0.1, got %d calls", got)
		}
		localAddr := net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort))
		if got := roundTrip(test, localAddr, "api"); got != "session-v4:api" {
			test.Fatalf("expected session-v4:api, got %q", got)
		}
		if gotDials := sessionFwd.dialed(); len(gotDials) != 1 || gotDials[0] != ipv4Addr {
			test.Fatalf("expected single session dial to %s, got %v", ipv4Addr, gotDials)
		}
		if gotDials := sharedFwd.dialed(); len(gotDials) != 0 {
			test.Fatalf("expected no shared forwarder dials, got %v", gotDials)
		}
	})
}

func TestNormalizePortsDualStackPreservesBindings(test *testing.T) {
	cases := []struct {
		name      string
		lines     [2]string
		wantAddr  string
		wantLocal bool
		wantBinds []string
		wantProc  string
	}{
		{
			name: "loopback v4 and v6",
			lines: [2]string{
				`LISTEN 0 128 [::1]:5173 [::]:*`,
				`LISTEN 0 4096 127.0.0.1:5173 0.0.0.0:* users:(("node",pid=1234,fd=21))`,
			},
			wantAddr:  "127.0.0.1",
			wantLocal: true,
			wantBinds: []string{"127.0.0.1", "::1"},
			wantProc:  "node",
		},
		{
			name: "wildcard v4 and v6",
			lines: [2]string{
				`LISTEN 0 128 [::]:8080 [::]:*`,
				`LISTEN 0 128 0.0.0.0:8080 0.0.0.0:* users:(("python3",pid=42,fd=3))`,
			},
			wantAddr:  "0.0.0.0",
			wantLocal: false,
			wantBinds: []string{"0.0.0.0", "::"},
			wantProc:  "python3",
		},
		{
			name: "loopback v4 and wildcard v6",
			lines: [2]string{
				`LISTEN 0 128 127.0.0.1:9000 0.0.0.0:* users:(("api",pid=9,fd=4))`,
				`LISTEN 0 128 [::]:9000 [::]:*`,
			},
			wantAddr:  "::",
			wantLocal: false,
			wantBinds: []string{"127.0.0.1", "::"},
			wantProc:  "api",
		},
	}

	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			forward, ok := ParsePortDiscovery(tc.lines[0] + "\n" + tc.lines[1] + "\n")
			if !ok || len(forward) != 1 {
				test.Fatalf("forward parse failed: ok=%v ports=%+v", ok, forward)
			}
			reverse, ok := ParsePortDiscovery(tc.lines[1] + "\n" + tc.lines[0] + "\n")
			if !ok || len(reverse) != 1 {
				test.Fatalf("reverse parse failed: ok=%v ports=%+v", ok, reverse)
			}
			if !reflect.DeepEqual(forward, reverse) {
				test.Fatalf("order-dependent normalizePorts result: forward=%+v reverse=%+v", forward, reverse)
			}
			got := forward[0]
			if got.BindAddr != tc.wantAddr || got.LocalOnly != tc.wantLocal || got.Process != tc.wantProc || !reflect.DeepEqual(got.bindAddrs, tc.wantBinds) {
				test.Fatalf("got %+v, want addr=%q localOnly=%v proc=%q binds=%v", got, tc.wantAddr, tc.wantLocal, tc.wantProc, tc.wantBinds)
			}
		})
	}
}

func TestSessionForwardsCompressedGateAndDualStack(test *testing.T) {
	test.Run("undiscovered port uses shared forwarder and falls back to IPv6", func(test *testing.T) {
		const remotePort = 5201
		ipv4Addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
		ipv6Addr := net.JoinHostPort("::1", strconv.Itoa(remotePort))
		sharedFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address == ipv4Addr {
					return nil, fault.New(502, "tunnel_target_refused", "refused")
				}
				return pipeEchoConn("v6:")
			},
		}
		adapter := &sessionForwardRecordingAdapter{
			sharedForwarder:  sharedFwd,
			sessionForwarder: &recordingForwarder{done: make(chan struct{})},
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, adapter)
		defer sf.Close()

		started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
		if err != nil {
			test.Fatal(err)
		}
		if adapter.sessionCalls.Load() != 0 || adapter.sharedCalls.Load() != 1 {
			test.Fatalf("expected shared only, got session=%d shared=%d", adapter.sessionCalls.Load(), adapter.sharedCalls.Load())
		}
		if got := roundTrip(test, net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort)), "hi"); got != "v6:hi" {
			test.Fatalf("expected v6:hi, got %q", got)
		}
		if gotDials := sharedFwd.dialed(); len(gotDials) != 2 || gotDials[0] != ipv4Addr || gotDials[1] != ipv6Addr {
			test.Fatalf("expected [%s %s], got %v", ipv4Addr, ipv6Addr, gotDials)
		}
	})

	test.Run("lsof wildcard star uses shared forwarder and falls back to IPv6", func(test *testing.T) {
		ports, ok := ParsePortDiscovery("__LSOF__\nCOMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME\npython3 999 xd 3u IPv6 0x1 0t0 TCP *:8000 (LISTEN)\n")
		if !ok || len(ports) != 1 {
			test.Fatalf("unexpected lsof parse: ok=%v ports=%+v", ok, ports)
		}
		ipv4Addr := "127.0.0.1:8000"
		ipv6Addr := "[::1]:8000"
		sharedFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				if address == ipv4Addr {
					return nil, fault.New(502, "tunnel_target_refused", "refused")
				}
				return pipeEchoConn("star-v6:")
			},
		}
		adapter := &sessionForwardRecordingAdapter{
			ports:            ports,
			sharedForwarder:  sharedFwd,
			sessionForwarder: &recordingForwarder{done: make(chan struct{})},
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, adapter)
		defer sf.Close()

		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		started, err := sf.Start(context.Background(), "owner", "t1", 8000, 0)
		if err != nil {
			test.Fatal(err)
		}
		if adapter.sessionCalls.Load() != 0 || adapter.sharedCalls.Load() != 1 {
			test.Fatalf("expected shared only for *, got session=%d shared=%d", adapter.sessionCalls.Load(), adapter.sharedCalls.Load())
		}
		if got := roundTrip(test, net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort)), "ok"); got != "star-v6:ok" {
			test.Fatalf("expected star-v6:ok, got %q", got)
		}
		if gotDials := sharedFwd.dialed(); len(gotDials) != 2 || gotDials[0] != ipv4Addr || gotDials[1] != ipv6Addr {
			test.Fatalf("expected [%s %s], got %v", ipv4Addr, ipv6Addr, gotDials)
		}
	})

	for _, bind := range []string{"::1", "::"} {
		test.Run("IPv6-only "+bind+" uses shared forwarder and prefers IPv6", func(test *testing.T) {
			const remotePort = 5202
			ipv6Addr := net.JoinHostPort("::1", strconv.Itoa(remotePort))
			sharedFwd := &recordingForwarder{
				done: make(chan struct{}),
				dial: func(_ context.Context, _, address string) (net.Conn, error) {
					if address != ipv6Addr {
						return nil, fault.New(502, "tunnel_target_refused", "unexpected ipv4")
					}
					return pipeEchoConn("only-v6:")
				},
			}
			adapter := &sessionForwardRecordingAdapter{
				ports:            []ListeningPort{{Port: remotePort, BindAddr: bind}},
				sharedForwarder:  sharedFwd,
				sessionForwarder: &recordingForwarder{done: make(chan struct{})},
			}
			sf := NewSessionForwards(context.Background(), stubTargets{
				target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
			}, adapter)
			defer sf.Close()

			if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
				test.Fatal(err)
			}
			started, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0)
			if err != nil {
				test.Fatal(err)
			}
			if adapter.sessionCalls.Load() != 0 || adapter.sharedCalls.Load() != 1 {
				test.Fatalf("expected shared only for %s, got session=%d shared=%d", bind, adapter.sessionCalls.Load(), adapter.sharedCalls.Load())
			}
			if got := roundTrip(test, net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort)), "x"); got != "only-v6:x" {
				test.Fatalf("expected only-v6:x, got %q", got)
			}
			if gotDials := sharedFwd.dialed(); len(gotDials) != 1 || gotDials[0] != ipv6Addr {
				test.Fatalf("expected single dial to %s, got %v", ipv6Addr, gotDials)
			}
		})
	}

	test.Run("non-127.0.0.1 address 127.0.0.53 uses shared forwarder", func(test *testing.T) {
		const remotePort = 5203
		sharedFwd := &recordingForwarder{
			done: make(chan struct{}),
			dial: func(context.Context, string, string) (net.Conn, error) { return pipeEchoConn("shared:") },
		}
		adapter := &sessionForwardRecordingAdapter{
			ports:            []ListeningPort{{Port: remotePort, BindAddr: "127.0.0.53", LocalOnly: true}},
			sharedForwarder:  sharedFwd,
			sessionForwarder: &recordingForwarder{done: make(chan struct{})},
		}
		sf := NewSessionForwards(context.Background(), stubTargets{
			target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
		}, adapter)
		defer sf.Close()
		if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
			test.Fatal(err)
		}
		if _, err := sf.Start(context.Background(), "owner", "t1", remotePort, 0); err != nil {
			test.Fatal(err)
		}
		if adapter.sessionCalls.Load() != 0 || adapter.sharedCalls.Load() != 1 {
			test.Fatalf("expected shared only for 127.0.0.53, got session=%d shared=%d", adapter.sessionCalls.Load(), adapter.sharedCalls.Load())
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
		port int
		want []string
	}{
		{name: "explicit 0.0.0.0", raw: "LISTEN 0 128 0.0.0.0:5204 0.0.0.0:*\n", port: 5204, want: []string{"0.0.0.0"}},
		{name: "dual stack 127.0.0.1 then ::1", raw: "LISTEN 0 128 127.0.0.1:5205 0.0.0.0:*\nLISTEN 0 128 [::1]:5205 [::]:*\n", port: 5205, want: []string{"127.0.0.1", "::1"}},
		{name: "dual stack ::1 then 127.0.0.1", raw: "LISTEN 0 128 [::1]:5206 [::]:*\nLISTEN 0 128 127.0.0.1:5206 0.0.0.0:*\n", port: 5206, want: []string{"127.0.0.1", "::1"}},
		{name: "dual stack 127.0.0.1 then :: keeps session forwarder", raw: "LISTEN 0 128 127.0.0.1:5207 0.0.0.0:*\nLISTEN 0 128 [::]:5207 [::]:*\n", port: 5207, want: []string{"127.0.0.1", "::"}},
	} {
		test.Run(tc.name, func(test *testing.T) {
			ports, ok := ParsePortDiscovery(tc.raw)
			if !ok || len(ports) != 1 {
				test.Fatalf("parse failed: ok=%v ports=%+v", ok, ports)
			}
			sessionFwd := &recordingForwarder{
				done: make(chan struct{}),
				dial: func(_ context.Context, _, address string) (net.Conn, error) {
					wantAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(tc.port))
					if address != wantAddr {
						return nil, fault.New(502, "tunnel_target_refused", "expected ipv4")
					}
					return pipeEchoConn("session:")
				},
			}
			adapter := &sessionForwardRecordingAdapter{
				ports:            ports,
				sharedForwarder:  &recordingForwarder{done: make(chan struct{})},
				sessionForwarder: sessionFwd,
			}
			sf := NewSessionForwards(context.Background(), stubTargets{
				target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
			}, adapter)
			defer sf.Close()
			if _, err := sf.Discover(context.Background(), "owner", "t1"); err != nil {
				test.Fatal(err)
			}
			sf.mu.Lock()
			cached := append([]string(nil), sf.discoveredBindsLocked("owner", "t1", tc.port)...)
			sf.mu.Unlock()
			if !reflect.DeepEqual(cached, tc.want) {
				test.Fatalf("cached binds=%v, want %v", cached, tc.want)
			}
			started, err := sf.Start(context.Background(), "owner", "t1", tc.port, 0)
			if err != nil {
				test.Fatal(err)
			}
			if adapter.sessionCalls.Load() != 1 || adapter.sharedCalls.Load() != 0 {
				test.Fatalf("expected session forwarder for %s, got session=%d shared=%d", tc.name, adapter.sessionCalls.Load(), adapter.sharedCalls.Load())
			}
			if got := roundTrip(test, net.JoinHostPort(started.ListenHost, strconv.Itoa(started.ListenPort)), "ok"); got != "session:ok" {
				test.Fatalf("expected session:ok, got %q", got)
			}
		})
	}
}

func TestSessionForwardsEvictTerminal(test *testing.T) {
	adapter := &recordingAdapter{
		ports:     []ListeningPort{{Port: 5173, BindAddr: "127.0.0.1", LocalOnly: true}},
		forwarder: &recordingForwarder{done: make(chan struct{})},
	}
	sf := NewSessionForwards(context.Background(), stubTargets{
		target: connections.Target{Host: hosts.Profile{ID: "h1"}, Shared: stubTransport{}},
	}, adapter)
	defer sf.Close()

	for _, entry := range [][2]string{{"owner1", "t1"}, {"owner1", "t2"}, {"owner2", "t1"}, {"owner3", "t1"}} {
		if _, err := sf.Discover(context.Background(), entry[0], entry[1]); err != nil {
			test.Fatal(err)
		}
	}

	// Empty terminalID is a no-op.
	sf.EvictTerminal("owner1", "")
	sf.mu.Lock()
	count := len(sf.discovered)
	sf.mu.Unlock()
	if count != 4 {
		test.Fatalf("expected empty terminalID eviction to be a no-op, got %d entries", count)
	}

	// Exact (owner, terminalID) eviction leaves other terminals and owners intact.
	sf.EvictTerminal("owner1", "t1")
	sf.mu.Lock()
	_, hasO1T1 := sf.discovered[sessionKey{owner: "owner1", terminalID: "t1"}]
	_, hasO1T2 := sf.discovered[sessionKey{owner: "owner1", terminalID: "t2"}]
	_, hasO2T1 := sf.discovered[sessionKey{owner: "owner2", terminalID: "t1"}]
	_, hasO3T1 := sf.discovered[sessionKey{owner: "owner3", terminalID: "t1"}]
	sf.mu.Unlock()
	if hasO1T1 || !hasO1T2 || !hasO2T1 || !hasO3T1 {
		test.Fatalf("unexpected cache state after targeted eviction: o1t1=%v o1t2=%v o2t1=%v o3t1=%v", hasO1T1, hasO1T2, hasO2T1, hasO3T1)
	}

	// Empty owner evicts all remaining entries for terminalID without touching other terminals.
	sf.EvictTerminal("", "t1")
	sf.mu.Lock()
	_, hasO1T2 = sf.discovered[sessionKey{owner: "owner1", terminalID: "t2"}]
	remaining := len(sf.discovered)
	sf.mu.Unlock()
	if !hasO1T2 || remaining != 1 {
		test.Fatalf("unexpected cache state after ownerless eviction: remaining=%d hasO1T2=%v", remaining, hasO1T2)
	}

	// Concurrent Discover and EvictTerminal must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		id := "race-" + strconv.Itoa(i%3)
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_, _ = sf.Discover(context.Background(), "owner-race", id)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if j%2 == 0 {
					sf.EvictTerminal("owner-race", id)
				} else {
					sf.EvictTerminal("", id)
				}
			}
		}()
	}
	wg.Wait()
}
