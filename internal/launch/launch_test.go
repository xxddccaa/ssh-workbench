package launch

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
	"sshworkbench/internal/terminals"
	"sshworkbench/internal/tunnels"
)

type memHostRepo struct {
	mu      sync.Mutex
	items   map[string]hosts.Profile
	saveErr error
	getErr  error
	saved   []hosts.Profile
}

func newMemHostRepo() *memHostRepo {
	return &memHostRepo{items: make(map[string]hosts.Profile)}
}

func (r *memHostRepo) put(p hosts.Profile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[p.ID] = p
}

func (r *memHostRepo) get(id string) hosts.Profile {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.items[id]
}

func (r *memHostRepo) ListHosts(context.Context) ([]hosts.Profile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]hosts.Profile, 0, len(r.items))
	for _, p := range r.items {
		out = append(out, p)
	}
	return out, nil
}

func (r *memHostRepo) GetHost(_ context.Context, id string) (hosts.Profile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return hosts.Profile{}, r.getErr
	}
	p, ok := r.items[id]
	if !ok {
		return hosts.Profile{}, fault.New(404, "host_not_found", "主机不存在。")
	}
	return p, nil
}

func (r *memHostRepo) PutHost(_ context.Context, p hosts.Profile) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.saveErr != nil {
		return r.saveErr
	}
	r.items[p.ID] = p
	r.saved = append(r.saved, p)
	return nil
}

func (r *memHostRepo) DeleteHost(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, id)
	return nil
}

type stubVault struct {
	mu            sync.Mutex
	saved         map[string]connections.Credentials
	resolveErr    error
	rememberID    string
	rememberErr   error
	resolveCalls  []string
	rememberCalls int
}

func newStubVault() *stubVault {
	return &stubVault{saved: make(map[string]connections.Credentials), rememberID: "saved-cred-id"}
}

func (v *stubVault) Resolve(_ context.Context, id string) (connections.Credentials, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.resolveCalls = append(v.resolveCalls, id)
	if v.resolveErr != nil {
		return connections.Credentials{}, v.resolveErr
	}
	creds, ok := v.saved[id]
	if !ok {
		return connections.Credentials{}, fault.New(404, "credential_not_found", "凭据不存在。")
	}
	return creds, nil
}

func (v *stubVault) Remember(_ context.Context, label string, creds connections.Credentials) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rememberCalls++
	if v.rememberErr != nil {
		return "", v.rememberErr
	}
	v.saved[v.rememberID] = creds
	return v.rememberID, nil
}

func (v *stubVault) resolved() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.resolveCalls...)
}

func (v *stubVault) remembered() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.rememberCalls
}

type stubSSHConfig struct {
	mu        sync.Mutex
	lastAlias string
	profile   hosts.Profile
	jumps     []hosts.Profile
	err       error
	calls     int
}

func (s *stubSSHConfig) ResolveHost(alias string) (hosts.Profile, []hosts.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastAlias = alias
	if s.err != nil {
		return hosts.Profile{}, nil, s.err
	}
	return s.profile, append([]hosts.Profile(nil), s.jumps...), nil
}

type stubShell struct {
	outR   *io.PipeReader
	outW   *io.PipeWriter
	errR   *io.PipeReader
	errW   *io.PipeWriter
	inR    *io.PipeReader
	inW    *io.PipeWriter
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newStubShell() *stubShell {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	inR, inW := io.Pipe()
	return &stubShell{outR: outR, outW: outW, errR: errR, errW: errW, inR: inR, inW: inW, done: make(chan struct{})}
}

func (s *stubShell) Stdout() io.Reader                { return s.outR }
func (s *stubShell) Stderr() io.Reader                { return s.errR }
func (s *stubShell) Input() io.Writer                 { return s.inW }
func (s *stubShell) Resize(int, int) error            { return nil }
func (s *stubShell) Transport() connections.Transport { return nil }
func (s *stubShell) Wait() terminals.Exit {
	<-s.done
	code := 0
	return terminals.Exit{Code: &code}
}
func (s *stubShell) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		_ = s.outW.Close()
		_ = s.errW.Close()
		_ = s.inW.Close()
		_ = s.inR.Close()
		close(s.done)
	})
	return nil
}

type stubTerminalConnector struct {
	mu        sync.Mutex
	calls     int
	target    connections.Target
	lastShell *stubShell
	openErr   error
	openHook  func(context.Context, connections.Target)
}

func (c *stubTerminalConnector) OpenTerminal(ctx context.Context, target connections.Target, rows, cols int) (terminals.Shell, error) {
	c.mu.Lock()
	c.calls++
	c.target = target
	openErr := c.openErr
	hook := c.openHook
	c.mu.Unlock()
	if hook != nil {
		hook(ctx, target)
	}
	if openErr != nil {
		return nil, openErr
	}
	shell := newStubShell()
	c.mu.Lock()
	c.lastShell = shell
	c.mu.Unlock()
	return shell, nil
}

func (c *stubTerminalConnector) last() (int, connections.Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.target
}

type memTunnelRepo struct {
	mu    sync.Mutex
	items map[string]tunnels.Spec
}

func newMemTunnelRepo() *memTunnelRepo {
	return &memTunnelRepo{items: make(map[string]tunnels.Spec)}
}

func (r *memTunnelRepo) ListTunnels(context.Context) ([]tunnels.Spec, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]tunnels.Spec, 0, len(r.items))
	for _, s := range r.items {
		out = append(out, s)
	}
	return out, nil
}

func (r *memTunnelRepo) GetTunnel(_ context.Context, id string) (tunnels.Spec, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.items[id]
	if !ok {
		return tunnels.Spec{}, fault.New(404, "tunnel_not_found", "隧道不存在。")
	}
	return s, nil
}

func (r *memTunnelRepo) PutTunnel(_ context.Context, s tunnels.Spec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[s.ID] = s
	return nil
}

func (r *memTunnelRepo) DeleteTunnel(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, id)
	return nil
}

type stubForwarder struct {
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newStubForwarder() *stubForwarder {
	return &stubForwarder{done: make(chan struct{})}
}

func (f *stubForwarder) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not used")
}
func (f *stubForwarder) Done() <-chan struct{} { return f.done }
func (f *stubForwarder) Close() error {
	f.once.Do(func() {
		f.closed.Store(true)
		close(f.done)
	})
	return nil
}

type stubTunnelConnector struct {
	mu            sync.Mutex
	calls         int
	target        connections.Target
	lastForwarder *stubForwarder
	openErr       error
	openHook      func(context.Context, connections.Target)
}

func (c *stubTunnelConnector) OpenForwarder(ctx context.Context, target connections.Target) (tunnels.Forwarder, error) {
	c.mu.Lock()
	c.calls++
	c.target = target
	openErr := c.openErr
	hook := c.openHook
	c.mu.Unlock()
	if hook != nil {
		hook(ctx, target)
	}
	if openErr != nil {
		return nil, openErr
	}
	forwarder := newStubForwarder()
	c.mu.Lock()
	c.lastForwarder = forwarder
	c.mu.Unlock()
	return forwarder, nil
}

func (c *stubTunnelConnector) last() (int, connections.Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.target
}

type harness struct {
	cancel      context.CancelFunc
	hostRepo    *memHostRepo
	vault       *stubVault
	attempts    *connections.Attempts
	termConn    *stubTerminalConnector
	termSvc     *terminals.Service
	tunnelRepo  *memTunnelRepo
	tunnelConn  *stubTunnelConnector
	tunnelSvc   *tunnels.Service
	sshCfg      *stubSSHConfig
	service     *Service
}

func newHarness(t *testing.T, sshConfig SSHConfigResolver, localTerminal bool) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	hostRepo := newMemHostRepo()
	v := newStubVault()
	attempts := connections.NewAttempts(ctx)
	termConn := &stubTerminalConnector{}
	termSvc := terminals.New(ctx, termConn)
	tunnelRepo := newMemTunnelRepo()
	tunnelConn := &stubTunnelConnector{}
	tunnelSvc := tunnels.New(ctx, tunnelRepo, tunnelConn)
	t.Cleanup(func() {
		termSvc.Close()
		tunnelSvc.Close()
		cancel()
	})
	var sshStub *stubSSHConfig
	if s, ok := sshConfig.(*stubSSHConfig); ok {
		sshStub = s
	}
	svc := New(hosts.New(hostRepo), v, attempts, termSvc, tunnelSvc, sshConfig, localTerminal)
	return &harness{
		cancel:     cancel,
		hostRepo:   hostRepo,
		vault:      v,
		attempts:   attempts,
		termConn:   termConn,
		termSvc:    termSvc,
		tunnelRepo: tunnelRepo,
		tunnelConn: tunnelConn,
		tunnelSvc:  tunnelSvc,
		sshCfg:     sshStub,
		service:    svc,
	}
}

func waitAttempt(t *testing.T, attempts *connections.Attempts, owner, id string) connections.Attempt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var after int64
	for {
		view, err := attempts.Wait(ctx, owner, id, after)
		if err != nil {
			t.Fatalf("wait attempt %s: %v", id, err)
		}
		if view.State == connections.AttemptConnected || view.State == connections.AttemptFailed || view.State == connections.AttemptCancelled {
			return view
		}
		after = view.Version
	}
}

func faultCode(err error) string {
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem.Code
	}
	return ""
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func baseHost(id, name string) hosts.Profile {
	return hosts.Profile{
		ID:       id,
		Name:     name,
		Hostname: name + ".internal",
		Port:     22,
		Username: "ops",
		AuthMode: hosts.AuthPassword,
		Color:    "teal",
	}
}

func waitUntil(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTerminalInvalidSizeFailsBeforeTargetResolution(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &stubSSHConfig{}, true)
	for _, size := range []struct{ rows, cols int }{{0, 80}, {501, 80}, {24, 1}, {24, 1001}} {
		if _, err := h.service.Terminal(context.Background(), "owner", Request{HostID: "sshcfg:missing", Rows: size.rows, Cols: size.cols}); faultCode(err) != "invalid_terminal_size" {
			t.Fatalf("size (%d,%d) got %v, want invalid_terminal_size", size.rows, size.cols, err)
		}
	}
	if h.sshCfg.calls != 0 || len(h.vault.resolved()) != 0 {
		t.Fatalf("expected zero target/vault calls on invalid size")
	}
}

func TestTerminalQuickConnectAndLocalHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("QuickConnect defaults and validation", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		if _, err := h.service.Terminal(ctx, "owner", Request{QuickConnect: &QuickConnect{Hostname: ""}, Rows: 24, Cols: 80}); faultCode(err) != "invalid_host" {
			t.Fatalf("expected invalid_host for empty hostname, got %v", err)
		}
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			QuickConnect:  &QuickConnect{Hostname: "quick.internal"},
			Rows:          24,
			Cols:          80,
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "should-not-remember",
		})
		if err != nil {
			t.Fatalf("QuickConnect failed: %v", err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, target := h.termConn.last()
		if target.Host.Port != 22 || target.Host.AuthMode != hosts.AuthAuto || target.Host.Username == "" {
			t.Fatalf("expected QuickConnect defaults, got %+v", target.Host)
		}
		if target.Host.Name != target.Host.Username+"@quick.internal" {
			t.Fatalf("unexpected default name %q", target.Host.Name)
		}
		if h.vault.remembered() != 0 {
			t.Fatalf("QuickConnect must not call Vault.Remember")
		}
		res := view.Result.(Result)
		res.Release()
		if len(h.termSvc.List("owner")) != 0 {
			t.Fatalf("expected terminal removed after Release")
		}
	})

	t.Run("LocalHostID disabled and enabled", func(t *testing.T) {
		t.Parallel()
		disabled := newHarness(t, nil, false)
		if _, err := disabled.service.Terminal(ctx, "owner", Request{HostID: connections.LocalHostID, Rows: 24, Cols: 80}); faultCode(err) != "local_terminal_disabled" {
			t.Fatalf("expected local_terminal_disabled, got %v", err)
		}

		enabled := newHarness(t, nil, true)
		attempt, err := enabled.service.Terminal(ctx, "owner", Request{HostID: connections.LocalHostID, Rows: 24, Cols: 80, RememberLabel: "nope"})
		if err != nil {
			t.Fatalf("local terminal failed: %v", err)
		}
		view := waitAttempt(t, enabled.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, target := enabled.termConn.last()
		if !target.Local || target.Host.ID != connections.LocalHostID {
			t.Fatalf("expected local target, got %+v", target)
		}
		if enabled.vault.remembered() != 0 || len(enabled.vault.resolved()) != 0 {
			t.Fatalf("local terminal must not invoke vault")
		}
	})
}

func TestTerminalSSHConfigResolutionAndHopCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("nil sshConfig returns ssh_config_disabled", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		if _, err := h.service.Terminal(ctx, "owner", Request{HostID: "sshcfg:app", Rows: 24, Cols: 80}); faultCode(err) != "ssh_config_disabled" {
			t.Fatalf("expected ssh_config_disabled, got %v", err)
		}
	})

	t.Run("sshConfig error propagates", func(t *testing.T) {
		t.Parallel()
		stub := &stubSSHConfig{err: fault.New(404, "ssh_config_host_not_found", "missing")}
		h := newHarness(t, stub, false)
		if _, err := h.service.Terminal(ctx, "owner", Request{HostID: "sshcfg:app", Rows: 24, Cols: 80}); faultCode(err) != "ssh_config_host_not_found" {
			t.Fatalf("expected ssh_config_host_not_found, got %v", err)
		}
	})

	t.Run("single jump falls back to JumpCredentials", func(t *testing.T) {
		t.Parallel()
		j1 := baseHost("sshcfg:bastion", "bastion")
		stub := &stubSSHConfig{profile: baseHost("sshcfg:app", "app"), jumps: []hosts.Profile{j1}}
		h := newHarness(t, stub, false)
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:          "sshcfg:app",
			Rows:            24,
			Cols:            80,
			JumpCredentials: connections.Credentials{Password: "jump-pw"},
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, target := h.termConn.last()
		if len(target.Jumps) != 1 || target.Jump != &target.Jumps[0] || target.Jumps[0].Credentials.Password != "jump-pw" {
			t.Fatalf("unexpected single jump target: %+v", target)
		}
	})

	t.Run("multi-hop uses HopCredentials without JumpCredentials fallback", func(t *testing.T) {
		t.Parallel()
		j1 := baseHost("sshcfg:j1", "j1")
		j2 := baseHost("sshcfg:j2", "j2")
		stub := &stubSSHConfig{profile: baseHost("sshcfg:app", "app"), jumps: []hosts.Profile{j1, j2}}
		h := newHarness(t, stub, false)
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:          "sshcfg:app",
			Rows:            24,
			Cols:            80,
			JumpCredentials: connections.Credentials{Password: "ignored-single"},
			HopCredentials: map[string]connections.Credentials{
				"sshcfg:j1": {Password: "j1-pw"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, target := h.termConn.last()
		if len(target.Jumps) != 2 || target.Jumps[0].Credentials.Password != "j1-pw" || !target.Jumps[1].Credentials.Empty() {
			t.Fatalf("unexpected multi-hop credentials: %+v", target.Jumps)
		}
	})
}

func TestTerminalPersistedHostCredentialMatrix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name         string
		credID       string
		useSaved     bool
		provided     connections.Credentials
		resolveErr   error
		wantErrCode  string
		wantResolved bool
		wantPass     string
	}{
		{
			name:         "UseSaved resolves vault credential",
			credID:       "cred-1",
			useSaved:     true,
			wantResolved: true,
			wantPass:     "from-vault",
		},
		{
			name:         "vault locked fails before dial",
			credID:       "cred-1",
			useSaved:     true,
			resolveErr:   fault.New(423, "vault_locked", "locked"),
			wantErrCode:  "vault_locked",
			wantResolved: true,
		},
		{
			name:         "provided credentials override vault",
			credID:       "cred-1",
			useSaved:     true,
			provided:     connections.Credentials{Password: "from-request"},
			wantResolved: false,
			wantPass:     "from-request",
		},
		{
			name:         "UseSaved false skips vault",
			credID:       "cred-1",
			useSaved:     false,
			wantResolved: false,
		},
		{
			name:         "empty CredentialID skips vault",
			credID:       "",
			useSaved:     true,
			wantResolved: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil, false)
			p := baseHost("host-1", "app")
			p.CredentialID = tc.credID
			h.hostRepo.put(p)
			h.vault.saved["cred-1"] = connections.Credentials{Password: "from-vault"}
			h.vault.resolveErr = tc.resolveErr

			attempt, err := h.service.Terminal(ctx, "owner", Request{
				HostID:      "host-1",
				Rows:        24,
				Cols:        80,
				Credentials: tc.provided,
				UseSaved:    tc.useSaved,
			})
			if tc.wantErrCode != "" {
				if faultCode(err) != tc.wantErrCode {
					t.Fatalf("got err %v, want %q", err, tc.wantErrCode)
				}
				calls, _ := h.termConn.last()
				if calls != 0 {
					t.Fatalf("expected connector not called on vault error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			view := waitAttempt(t, h.attempts, "owner", attempt.ID)
			if view.State != connections.AttemptConnected {
				t.Fatalf("expected connected, got %+v", view)
			}
			gotResolved := len(h.vault.resolved()) > 0
			if gotResolved != tc.wantResolved {
				t.Fatalf("resolved=%v want %v", gotResolved, tc.wantResolved)
			}
			_, target := h.termConn.last()
			if target.Credentials.Password != tc.wantPass {
				t.Fatalf("got pass %q, want %q", target.Credentials.Password, tc.wantPass)
			}
		})
	}

	t.Run("missing persisted host returns error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		if _, err := h.service.Terminal(ctx, "owner", Request{HostID: "nope", Rows: 24, Cols: 80}); faultCode(err) != "host_not_found" {
			t.Fatalf("expected host_not_found, got %v", err)
		}
	})
}

func TestTerminalJumpChainOrderingAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("multi-hop reverses dial order and resolves per-hop creds", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		j1 := baseHost("j1", "j1")
		j1.CredentialID = "c-j1"
		j2 := baseHost("j2", "j2")
		j2.JumpHostID = "j1"
		j3 := baseHost("j3", "j3")
		j3.JumpHostID = "j2"
		target := baseHost("t", "target")
		target.JumpHostID = "j3"
		for _, p := range []hosts.Profile{j1, j2, j3, target} {
			h.hostRepo.put(p)
		}
		h.vault.saved["c-j1"] = connections.Credentials{Password: "j1-vault"}

		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:   "t",
			Rows:     24,
			Cols:     80,
			UseSaved: true,
			HopCredentials: map[string]connections.Credentials{
				"j2": {Password: "j2-req"},
			},
			JumpCredentials: connections.Credentials{Password: "ignored-in-multihop"},
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, got := h.termConn.last()
		if len(got.Jumps) != 3 || got.Jump != &got.Jumps[0] {
			t.Fatalf("expected 3 hops with Jump=&Jumps[0], got %+v", got)
		}
		if got.Jumps[0].Host.ID != "j1" || got.Jumps[0].Credentials.Password != "j1-vault" {
			t.Fatalf("unexpected hop[0]: %+v", got.Jumps[0])
		}
		if got.Jumps[1].Host.ID != "j2" || got.Jumps[1].Credentials.Password != "j2-req" {
			t.Fatalf("unexpected hop[1]: %+v", got.Jumps[1])
		}
		if got.Jumps[2].Host.ID != "j3" || !got.Jumps[2].Credentials.Empty() {
			t.Fatalf("unexpected hop[2]: %+v", got.Jumps[2])
		}
	})

	t.Run("single jump falls back to JumpCredentials", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		j := baseHost("j", "jump")
		target := baseHost("t", "target")
		target.JumpHostID = "j"
		h.hostRepo.put(j)
		h.hostRepo.put(target)
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:          "t",
			Rows:            24,
			Cols:            80,
			JumpCredentials: connections.Credentials{Password: "single-jump"},
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		_, got := h.termConn.last()
		if len(got.Jumps) != 1 || got.Jumps[0].Credentials.Password != "single-jump" {
			t.Fatalf("unexpected single hop: %+v", got.Jumps)
		}
	})

	t.Run("jump cycle depth exceeded and missing errors", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			setup    func(*memHostRepo)
			wantCode string
		}{
			{
				name: "self cycle",
				setup: func(r *memHostRepo) {
					p := baseHost("t", "target")
					p.JumpHostID = "t"
					r.put(p)
				},
				wantCode: "jump_cycle",
			},
			{
				name: "indirect cycle",
				setup: func(r *memHostRepo) {
					a := baseHost("t", "target")
					a.JumpHostID = "b"
					b := baseHost("b", "b")
					b.JumpHostID = "t"
					r.put(a)
					r.put(b)
				},
				wantCode: "jump_cycle",
			},
			{
				name: "depth exceeded 5 hops",
				setup: func(r *memHostRepo) {
					prev := ""
					for i := 1; i <= 5; i++ {
						id := "j" + strconv.Itoa(i)
						j := baseHost(id, id)
						j.JumpHostID = prev
						r.put(j)
						prev = id
					}
					target := baseHost("t", "target")
					target.JumpHostID = prev
					r.put(target)
				},
				wantCode: "jump_depth_exceeded",
			},
			{
				name: "missing jump host",
				setup: func(r *memHostRepo) {
					target := baseHost("t", "target")
					target.JumpHostID = "gone"
					r.put(target)
				},
				wantCode: "jump_host_missing",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t, nil, false)
				tc.setup(h.hostRepo)
				if _, err := h.service.Terminal(ctx, "owner", Request{HostID: "t", Rows: 24, Cols: 80}); faultCode(err) != tc.wantCode {
					t.Fatalf("got err %v, want %q", err, tc.wantCode)
				}
			})
		}
	})

	t.Run("jump vault locked stops dial", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		j := baseHost("j", "jump")
		j.CredentialID = "cj"
		target := baseHost("t", "target")
		target.JumpHostID = "j"
		h.hostRepo.put(j)
		h.hostRepo.put(target)
		h.vault.resolveErr = fault.New(423, "vault_locked", "locked")
		if _, err := h.service.Terminal(ctx, "owner", Request{HostID: "t", Rows: 24, Cols: 80, UseSaved: true}); faultCode(err) != "vault_locked" {
			t.Fatalf("expected vault_locked, got %v", err)
		}
	})
}

func TestTerminalMarkUsedRememberWarningsReleaseAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("zero Result.Release is safe", func(t *testing.T) {
		t.Parallel()
		(Result{}).Release()
	})

	t.Run("persisted connect marks used and remembers credential", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:        "h1",
			Rows:          24,
			Cols:          80,
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "web-pw",
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		res := view.Result.(Result)
		if res.Warning != "" || res.Terminal == nil {
			t.Fatalf("unexpected result: %+v", res)
		}
		updated := h.hostRepo.get("h1")
		if updated.LastUsedAt == nil || updated.CredentialID != "saved-cred-id" {
			t.Fatalf("expected LastUsedAt and CredentialID updated, got %+v", updated)
		}
		res.Release()
		if len(h.termSvc.List("owner")) != 0 {
			t.Fatal("expected terminal removed after Release")
		}
	})

	t.Run("vault remember error becomes warning", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		h.vault.rememberErr = fault.New(423, "vault_locked", "凭据库已锁定")
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:        "h1",
			Rows:          24,
			Cols:          80,
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "web-pw",
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected despite remember failure, got %+v", view)
		}
		res := view.Result.(Result)
		if !strings.Contains(res.Warning, "已连接，但凭据未保存：") {
			t.Fatalf("unexpected warning %q", res.Warning)
		}
	})

	t.Run("host save error after remember becomes warning", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		h.hostRepo.saveErr = fault.New(500, "db_error", "写入失败")
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:        "h1",
			Rows:          24,
			Cols:          80,
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "web-pw",
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected despite save failure, got %+v", view)
		}
		res := view.Result.(Result)
		if !strings.Contains(res.Warning, "凭据已加密保存，但未能关联到主机：") {
			t.Fatalf("unexpected warning %q", res.Warning)
		}
	})

	t.Run("connector error fails attempt without MarkUsed or Remember", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		h.termConn.openErr = fault.New(502, "dial_failed", "连接失败")
		attempt, err := h.service.Terminal(ctx, "owner", Request{
			HostID:        "h1",
			Rows:          24,
			Cols:          80,
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "web-pw",
		})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptFailed || view.Error == nil || view.Error.Code != "dial_failed" {
			t.Fatalf("expected failed dial_failed, got %+v", view)
		}
		if h.vault.remembered() != 0 || h.hostRepo.get("h1").LastUsedAt != nil {
			t.Fatalf("must not MarkUsed or Remember on connector error")
		}
	})

	t.Run("cancelled context cleans up created terminal", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		entered := make(chan struct{})
		release := make(chan struct{})
		h.termConn.openHook = func(context.Context, connections.Target) {
			close(entered)
			<-release
		}
		attempt, err := h.service.Terminal(ctx, "owner", Request{HostID: "h1", Rows: 24, Cols: 80})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		if err := h.attempts.Cancel("owner", attempt.ID); err != nil {
			t.Fatal(err)
		}
		close(release)
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptCancelled {
			t.Fatalf("expected cancelled, got %+v", view)
		}
		waitUntil(t, "cancelled terminal closed and removed", func() bool {
			h.termConn.mu.Lock()
			shell := h.termConn.lastShell
			h.termConn.mu.Unlock()
			return shell != nil && shell.closed.Load() && len(h.termSvc.List("owner")) == 0
		})
	})
}

func TestTunnelOrchestration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing tunnel returns error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		if _, err := h.service.Tunnel(ctx, "owner", "missing", Request{}); faultCode(err) != "tunnel_not_found" {
			t.Fatalf("expected tunnel_not_found, got %v", err)
		}
	})

	t.Run("occupied loopback port fails before SSH dial", func(t *testing.T) {
		t.Parallel()
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		busyPort := busy.Addr().(*net.TCPAddr).Port

		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-busy",
			Name:       "busy",
			HostID:     "h1",
			ListenHost: "127.0.0.1",
			ListenPort: busyPort,
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		if _, err := h.service.Tunnel(ctx, "owner", "tun-busy", Request{}); faultCode(err) != "port_in_use" {
			t.Fatalf("expected port_in_use, got %v", err)
		}
		calls, _ := h.tunnelConn.last()
		if calls != 0 {
			t.Fatalf("expected zero SSH dial calls on port conflict, got %d", calls)
		}
	})

	t.Run("happy path remember warning and release stops tunnel", func(t *testing.T) {
		t.Parallel()
		port := freeLoopbackPort(t)
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		h.vault.rememberErr = fault.New(423, "vault_locked", "已锁定")
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-ok",
			Name:       "ok",
			HostID:     "h1",
			ListenHost: "127.0.0.1",
			ListenPort: port,
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		attempt, err := h.service.Tunnel(ctx, "owner", "tun-ok", Request{
			Credentials:   connections.Credentials{Password: "pw"},
			RememberLabel: "tun-pw",
		})
		if err != nil {
			t.Fatalf("tunnel start failed: %v", err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptConnected {
			t.Fatalf("expected connected, got %+v", view)
		}
		res := view.Result.(Result)
		if res.Tunnel == nil || res.Tunnel.Status.State != tunnels.StateRunning {
			t.Fatalf("expected running tunnel, got %+v", res.Tunnel)
		}
		if !strings.Contains(res.Warning, "已连接，但凭据未保存：") {
			t.Fatalf("expected remember warning, got %q", res.Warning)
		}
		if h.hostRepo.get("h1").LastUsedAt == nil {
			t.Fatal("expected MarkUsed updated for tunnel")
		}
		res.Release()
		views, err := h.tunnelSvc.List(ctx)
		if err != nil || len(views) != 1 || views[0].Status.State != tunnels.StateStopped {
			t.Fatalf("expected tunnel stopped after Release, got %+v err=%v", views, err)
		}
		// Port must be free again after Release.
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Fatalf("expected port %d released, got %v", port, err)
		}
		_ = ln.Close()
	})

	t.Run("forwarder failure closes listener", func(t *testing.T) {
		t.Parallel()
		port := freeLoopbackPort(t)
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		h.tunnelConn.openErr = fault.New(502, "dial_failed", "连接失败")
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-fail",
			Name:       "fail",
			HostID:     "h1",
			ListenHost: "127.0.0.1",
			ListenPort: port,
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		attempt, err := h.service.Tunnel(ctx, "owner", "tun-fail", Request{})
		if err != nil {
			t.Fatal(err)
		}
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptFailed || view.Error == nil || view.Error.Code != "dial_failed" {
			t.Fatalf("expected dial_failed, got %+v", view)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Fatalf("expected listener closed on forwarder error, got %v", err)
		}
		_ = ln.Close()
	})

	t.Run("cancelled context stops tunnel and releases listener", func(t *testing.T) {
		t.Parallel()
		port := freeLoopbackPort(t)
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-cancel",
			Name:       "cancel",
			HostID:     "h1",
			ListenHost: "127.0.0.1",
			ListenPort: port,
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		entered := make(chan struct{})
		release := make(chan struct{})
		h.tunnelConn.openHook = func(context.Context, connections.Target) {
			close(entered)
			<-release
		}
		attempt, err := h.service.Tunnel(ctx, "owner", "tun-cancel", Request{})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		if err := h.attempts.Cancel("owner", attempt.ID); err != nil {
			t.Fatal(err)
		}
		close(release)
		view := waitAttempt(t, h.attempts, "owner", attempt.ID)
		if view.State != connections.AttemptCancelled {
			t.Fatalf("expected cancelled, got %+v", view)
		}
		waitUntil(t, "cancelled tunnel forwarder closed and listener released", func() bool {
			h.tunnelConn.mu.Lock()
			forwarder := h.tunnelConn.lastForwarder
			h.tunnelConn.mu.Unlock()
			if forwarder == nil || !forwarder.closed.Load() {
				return false
			}
			views, err := h.tunnelSvc.List(ctx)
			if err != nil || len(views) != 1 || views[0].Status.State != tunnels.StateStopped {
				return false
			}
			ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				return false
			}
			_ = ln.Close()
			return true
		})
	})

	t.Run("attempts.Start failure closes listener", func(t *testing.T) {
		t.Parallel()
		port := freeLoopbackPort(t)
		h := newHarness(t, nil, false)
		h.hostRepo.put(baseHost("h1", "web"))
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-closed",
			Name:       "closed",
			HostID:     "h1",
			ListenHost: "127.0.0.1",
			ListenPort: port,
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		h.cancel()
		if _, err := h.service.Tunnel(ctx, "owner", "tun-closed", Request{}); faultCode(err) != "too_many_attempts" {
			t.Fatalf("expected too_many_attempts when attempts registry cancelled, got %v", err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Fatalf("expected listener closed when Start fails, got %v", err)
		}
		_ = ln.Close()
	})

	t.Run("target resolution error fails before listen or dial", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil, false)
		_ = h.tunnelRepo.PutTunnel(ctx, tunnels.Spec{
			ID:         "tun-nohost",
			Name:       "nohost",
			HostID:     "missing",
			ListenHost: "127.0.0.1",
			ListenPort: freeLoopbackPort(t),
			TargetHost: "127.0.0.1",
			TargetPort: 8080,
		})
		if _, err := h.service.Tunnel(ctx, "owner", "tun-nohost", Request{}); faultCode(err) != "host_not_found" {
			t.Fatalf("expected host_not_found, got %v", err)
		}
		calls, _ := h.tunnelConn.last()
		if calls != 0 {
			t.Fatalf("expected zero dial calls")
		}
	})
}
