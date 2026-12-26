package tunnels

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

func TestTunnelsOnlyListenOnLoopback(test *testing.T) {
	valid := Spec{Name: "数据库", HostID: "h", ListenHost: "127.0.0.1", ListenPort: 15432, TargetHost: "db.internal", TargetPort: 5432}
	if err := Validate(valid); err != nil {
		test.Fatal(err)
	}
	for _, listen := range []string{"0.0.0.0", "::", "192.168.1.2", "localhost", ""} {
		candidate := valid
		candidate.ListenHost = listen
		if Validate(candidate) == nil {
			test.Errorf("listen host %q accepted", listen)
		}
	}
	for _, target := range []string{"", "a b", "user@host", "host/path", "fe80::1%eth0", "not:ipv6"} {
		candidate := valid
		candidate.TargetHost = target
		if Validate(candidate) == nil {
			test.Errorf("target %q accepted", target)
		}
	}
	candidate := valid
	candidate.ListenPort = 0
	if Validate(candidate) == nil {
		test.Error("port 0 accepted")
	}
}

type mockForwarder struct {
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
	dial   func(context.Context, string, string) (net.Conn, error)
}

func newMockForwarder(dial func(context.Context, string, string) (net.Conn, error)) *mockForwarder {
	return &mockForwarder{done: make(chan struct{}), dial: dial}
}

func (f *mockForwarder) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if f.dial != nil {
		return f.dial(ctx, network, address)
	}
	return nil, errors.New("not configured")
}

func (f *mockForwarder) Done() <-chan struct{} { return f.done }

func (f *mockForwarder) drop() {
	f.once.Do(func() { close(f.done) })
}

func (f *mockForwarder) Close() error {
	f.closed.Store(true)
	f.drop()
	return nil
}

type mockConnector struct {
	mu      sync.Mutex
	calls   int
	targets []connections.Target
	open    func(ctx context.Context, attempt int, target connections.Target) (Forwarder, error)
}

func (c *mockConnector) OpenForwarder(ctx context.Context, target connections.Target) (Forwarder, error) {
	c.mu.Lock()
	c.calls++
	attempt := c.calls
	c.targets = append(c.targets, target)
	fn := c.open
	c.mu.Unlock()
	return fn(ctx, attempt, target)
}

func (c *mockConnector) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *mockConnector) targetAt(index int) connections.Target {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.targets[index]
}

type mockInteraction struct{}

func (mockInteraction) ConfirmHostKey(context.Context, connections.Prompt) error {
	return errors.New("unexpected prompt")
}

func (mockInteraction) Respond(context.Context, connections.Prompt) ([]string, error) {
	return nil, errors.New("unexpected challenge")
}

type mockSharedTransport struct{}

func (mockSharedTransport) Alive() bool { return true }

func pipeEcho(test *testing.T, label string) func(context.Context, string, string) (net.Conn, error) {
	test.Helper()
	return func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 128)
			n, err := server.Read(buf)
			if err != nil {
				return
			}
			_, _ = server.Write([]byte(label + ":" + string(buf[:n])))
		}()
		return client, nil
	}
}

func roundTrip(test *testing.T, addr, payload string) string {
	test.Helper()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		test.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(payload)); err != nil {
		test.Fatalf("write %s: %v", addr, err)
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		test.Fatalf("read %s: %v", addr, err)
	}
	return string(data)
}

func waitForCondition(test *testing.T, timeout time.Duration, desc string, fn func() bool) {
	test.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	test.Fatalf("timed out waiting for %s", desc)
}

func assertListenerClosed(test *testing.T, addr string) {
	test.Helper()
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		test.Fatalf("expected listener %s to be closed", addr)
	}
}

func TestTunnelReconnectsPreservingListenerAndStripsInteraction(test *testing.T) {
	first := newMockForwarder(pipeEcho(test, "f1"))
	second := newMockForwarder(pipeEcho(test, "f2"))
	connector := &mockConnector{
		open: func(_ context.Context, attempt int, _ connections.Target) (Forwarder, error) {
			switch attempt {
			case 1:
				return first, nil
			case 2:
				return nil, fault.New(502, "ssh_unreachable", "temporary outage")
			case 3:
				return second, nil
			default:
				return nil, errors.New("unexpected attempt")
			}
		},
	}
	service := New(context.Background(), nil, connector)
	service.reconnectBackoff = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	defer service.Close()

	spec := Spec{ID: "t-reconnect", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	listenAddr := listener.Addr().String()
	target := connections.Target{
		Owner:       "owner",
		Host:        hosts.Profile{ID: "h1", Hostname: "example.internal", Port: 22, AuthMode: hosts.AuthAuto},
		Credentials: connections.Credentials{Password: "secret"},
		Interaction: mockInteraction{},
		Shared:      mockSharedTransport{},
	}
	status, err := service.Start(context.Background(), "owner", spec, listener, target)
	if err != nil {
		test.Fatal(err)
	}
	if status.State != StateRunning || status.Listen != listenAddr {
		test.Fatalf("unexpected initial status: %+v", status)
	}
	if got := roundTrip(test, listenAddr, "hello"); got != "f1:hello" {
		test.Fatalf("expected f1:hello, got %q", got)
	}

	first.drop()
	waitForCondition(test, 2*time.Second, "reconnect to succeed", func() bool {
		st := service.status(spec.ID)
		return connector.callCount() == 3 && st.State == StateRunning && st.Error == nil
	})
	if !first.closed.Load() {
		test.Fatal("expected dropped forwarder to be closed")
	}
	for i := 1; i < connector.callCount(); i++ {
		rt := connector.targetAt(i)
		if rt.Interaction != nil || rt.Shared != nil {
			test.Fatalf("reconnect attempt %d retained Interaction=%v Shared=%v", i+1, rt.Interaction != nil, rt.Shared != nil)
		}
	}
	st := service.status(spec.ID)
	if st.Listen != listenAddr {
		test.Fatalf("listener address changed from %s to %s", listenAddr, st.Listen)
	}
	if got := roundTrip(test, listenAddr, "world"); got != "f2:world" {
		test.Fatalf("expected f2:world after reconnect, got %q", got)
	}
	waitForCondition(test, 2*time.Second, "byte counters incremented", func() bool {
		st := service.status(spec.ID)
		return st.BytesSent > 0 && st.BytesReceived > 0
	})
}

func TestTunnelStopsImmediatelyOnNonRecoverableReconnectError(test *testing.T) {
	cases := []struct {
		name string
		err  *fault.Error
	}{
		{name: "401 auth failed", err: fault.New(401, "ssh_auth_failed", "auth failed")},
		{name: "409 host key changed", err: fault.New(409, "host_key_changed", "host key changed")},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			first := newMockForwarder(nil)
			connector := &mockConnector{
				open: func(_ context.Context, attempt int, _ connections.Target) (Forwarder, error) {
					if attempt == 1 {
						return first, nil
					}
					return nil, tc.err
				},
			}
			service := New(context.Background(), nil, connector)
			service.reconnectBackoff = []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
			defer service.Close()

			spec := Spec{ID: "t-nonrec", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				test.Fatal(err)
			}
			listenAddr := listener.Addr().String()
			target := connections.Target{Host: hosts.Profile{ID: "h1", AuthMode: hosts.AuthKey}}
			if _, err := service.Start(context.Background(), "owner", spec, listener, target); err != nil {
				test.Fatal(err)
			}
			service.mu.Lock()
			active := service.runtimes[spec.ID]
			service.mu.Unlock()

			first.drop()
			select {
			case <-active.done:
			case <-time.After(2 * time.Second):
				test.Fatal("tunnel did not stop on non-recoverable reconnect error")
			}
			if got := connector.callCount(); got != 2 {
				test.Fatalf("expected exactly 2 OpenForwarder calls (initial + 1 failed retry), got %d", got)
			}
			st := service.status(spec.ID)
			if st.State != StateFailed || st.Error == nil || st.Error.Code != tc.err.Code {
				test.Fatalf("unexpected failed status: %+v", st)
			}
			assertListenerClosed(test, listenAddr)
		})
	}
}

func TestTunnelDoesNotReconnectWhenRequiresUser(test *testing.T) {
	first := newMockForwarder(nil)
	connector := &mockConnector{
		open: func(_ context.Context, attempt int, _ connections.Target) (Forwarder, error) {
			if attempt == 1 {
				return first, nil
			}
			return nil, errors.New("should not retry interactive host")
		},
	}
	service := New(context.Background(), nil, connector)
	service.reconnectBackoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	defer service.Close()

	spec := Spec{ID: "t-interactive", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	listenAddr := listener.Addr().String()
	target := connections.Target{
		Host:        hosts.Profile{ID: "h1", AuthMode: hosts.AuthKeyboardInteractive},
		Interaction: mockInteraction{},
	}
	if _, err := service.Start(context.Background(), "owner", spec, listener, target); err != nil {
		test.Fatal(err)
	}
	service.mu.Lock()
	active := service.runtimes[spec.ID]
	service.mu.Unlock()

	first.drop()
	select {
	case <-active.done:
	case <-time.After(2 * time.Second):
		test.Fatal("interactive tunnel did not stop after disconnect")
	}
	if got := connector.callCount(); got != 1 {
		test.Fatalf("expected no reconnect attempts for RequiresUser target, got %d calls", got)
	}
	st := service.status(spec.ID)
	if st.State != StateFailed || st.Error == nil || st.Error.Code != "tunnel_transport_closed" {
		test.Fatalf("unexpected status: %+v", st)
	}
	assertListenerClosed(test, listenAddr)
}

func TestTunnelManualStopCancelsReconnectBackoffAndLateDial(test *testing.T) {
	test.Run("stop during backoff sleep exits immediately", func(test *testing.T) {
		first := newMockForwarder(nil)
		connector := &mockConnector{
			open: func(_ context.Context, attempt int, _ connections.Target) (Forwarder, error) {
				if attempt == 1 {
					return first, nil
				}
				return nil, errors.New("should not dial after stop")
			},
		}
		service := New(context.Background(), nil, connector)
		service.reconnectBackoff = []time.Duration{5 * time.Second}
		defer service.Close()

		spec := Spec{ID: "t-stop-backoff", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			test.Fatal(err)
		}
		listenAddr := listener.Addr().String()
		target := connections.Target{Host: hosts.Profile{ID: "h1", AuthMode: hosts.AuthKey}}
		if _, err := service.Start(context.Background(), "owner", spec, listener, target); err != nil {
			test.Fatal(err)
		}
		service.mu.Lock()
		active := service.runtimes[spec.ID]
		service.mu.Unlock()

		first.drop()
		waitForCondition(test, 2*time.Second, "reconnecting status", func() bool {
			st := service.status(spec.ID)
			return st.State == StateRunning && st.Error != nil
		})
		startStop := time.Now()
		if err := service.Stop(spec.ID); err != nil {
			test.Fatal(err)
		}
		select {
		case <-active.done:
		case <-time.After(500 * time.Millisecond):
			test.Fatal("manual stop did not finish promptly")
		}
		if elapsed := time.Since(startStop); elapsed > 500*time.Millisecond {
			test.Fatalf("stop waited too long: %v", elapsed)
		}
		if got := connector.callCount(); got != 1 {
			test.Fatalf("expected no retry dial after stop during backoff, got %d calls", got)
		}
		if st := service.status(spec.ID); st.State != StateStopped {
			test.Fatalf("expected stopped state after manual stop, got %+v", st)
		}
		assertListenerClosed(test, listenAddr)
	})

	test.Run("stop during in-flight reconnect closes late forwarder", func(test *testing.T) {
		first := newMockForwarder(nil)
		late := newMockForwarder(nil)
		inDial := make(chan struct{})
		releaseDial := make(chan struct{})
		var dialCanceled atomic.Bool
		connector := &mockConnector{
			open: func(ctx context.Context, attempt int, _ connections.Target) (Forwarder, error) {
				if attempt == 1 {
					return first, nil
				}
				close(inDial)
				<-releaseDial
				if ctx.Err() != nil {
					dialCanceled.Store(true)
				}
				return late, nil
			},
		}
		service := New(context.Background(), nil, connector)
		service.reconnectBackoff = []time.Duration{5 * time.Millisecond}
		defer service.Close()

		spec := Spec{ID: "t-stop-dial", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			test.Fatal(err)
		}
		if _, err := service.Start(context.Background(), "owner", spec, listener, connections.Target{Host: hosts.Profile{ID: "h1", AuthMode: hosts.AuthKey}}); err != nil {
			test.Fatal(err)
		}

		first.drop()
		select {
		case <-inDial:
		case <-time.After(2 * time.Second):
			test.Fatal("reconnect dial never started")
		}
		if err := service.Stop(spec.ID); err != nil {
			test.Fatal(err)
		}
		close(releaseDial)
		waitForCondition(test, 2*time.Second, "late forwarder closed", func() bool {
			return dialCanceled.Load() && late.closed.Load()
		})
	})
}

func TestTunnelReconnectExhaustsBackoffAndFails(test *testing.T) {
	first := newMockForwarder(nil)
	connector := &mockConnector{
		open: func(_ context.Context, attempt int, _ connections.Target) (Forwarder, error) {
			if attempt == 1 {
				return first, nil
			}
			return nil, fault.New(502, "ssh_unreachable", "still offline")
		},
	}
	service := New(context.Background(), nil, connector)
	service.reconnectBackoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	defer service.Close()

	spec := Spec{ID: "t-exhaust", Name: "db", HostID: "h1", ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: 5432}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	listenAddr := listener.Addr().String()
	if _, err := service.Start(context.Background(), "owner", spec, listener, connections.Target{Host: hosts.Profile{ID: "h1", AuthMode: hosts.AuthKey}}); err != nil {
		test.Fatal(err)
	}
	service.mu.Lock()
	active := service.runtimes[spec.ID]
	service.mu.Unlock()

	first.drop()
	select {
	case <-active.done:
	case <-time.After(2 * time.Second):
		test.Fatal("tunnel did not stop after exhausting backoff")
	}
	if got := connector.callCount(); got != 3 {
		test.Fatalf("expected 3 total calls (initial + 2 retries), got %d", got)
	}
	st := service.status(spec.ID)
	if st.State != StateFailed || st.Error == nil || st.Error.Code != "ssh_unreachable" {
		test.Fatalf("unexpected status after exhausting backoff: %+v", st)
	}
	assertListenerClosed(test, listenAddr)
}
