package tunnels

import (
	"context"
	"errors"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/ident"
)

// SessionForward is an ephemeral local TCP forward (-L) riding on an existing
// terminal's authenticated SSH connection. Stopping it never closes the
// terminal; closing the terminal stops the forward automatically.
type SessionForward struct {
	ID                string    `json:"id"`
	TerminalID        string    `json:"terminalId"`
	RemotePort        int       `json:"remotePort"`
	ListenHost        string    `json:"listenHost"`
	ListenPort        int       `json:"listenPort"`
	ActiveConnections int64     `json:"activeConnections"`
	TotalConnections  int64     `json:"totalConnections"`
	BytesSent         int64     `json:"bytesSent"`
	BytesReceived     int64     `json:"bytesReceived"`
	StartedAt         time.Time `json:"startedAt"`
}

// SessionPorts combines discovered remote listening ports with currently
// active session-scoped forwards.
type SessionPorts struct {
	Supported bool             `json:"supported"`
	Reason    string           `json:"reason,omitempty"`
	Ports     []ListeningPort  `json:"ports"`
	Forwards  []SessionForward `json:"forwards"`
}

// TargetLookup fetches an existing terminal's authenticated target without an
// Interaction (matching files.Service).
type TargetLookup interface {
	Target(owner, sessionID string) (connections.Target, error)
}

// SessionPortAdapter runs read-only port discovery and opens non-owning
// forwarders over a terminal's shared SSH transport.
type SessionPortAdapter interface {
	DiscoverPorts(ctx context.Context, target connections.Target) ([]ListeningPort, bool, error)
	OpenSharedForwarder(target connections.Target) (Forwarder, error)
}

// SessionForwardAdapter is an optional extension allowing adapters to provide
// compressed or port-aware forwarders (for example OpenSSH zlib@openssh.com)
// while falling back transparently to OpenSharedForwarder.
type SessionForwardAdapter interface {
	OpenSessionForwarder(ctx context.Context, target connections.Target, remotePort int) (Forwarder, error)
}

type sessionForwardRuntime struct {
	owner      string
	terminalID string
	id         string
	remotePort int
	listenHost string
	listenPort int
	listener   net.Listener
	forwarder  Forwarder
	cancel     context.CancelFunc
	started    time.Time
	active     atomic.Int64
	total      atomic.Int64
	sent       atomic.Int64
	received   atomic.Int64
	preferIPv6 atomic.Bool
	stopOnce   sync.Once
}

func (r *sessionForwardRuntime) remoteCandidates() [2]string {
	port := strconv.Itoa(r.remotePort)
	ipv4 := net.JoinHostPort("127.0.0.1", port)
	ipv6 := net.JoinHostPort("::1", port)
	if r.preferIPv6.Load() {
		return [2]string{ipv6, ipv4}
	}
	return [2]string{ipv4, ipv6}
}

type sessionKey struct {
	owner      string
	terminalID string
}

func (r *sessionForwardRuntime) snapshot() SessionForward {
	return SessionForward{
		ID:                r.id,
		TerminalID:        r.terminalID,
		RemotePort:        r.remotePort,
		ListenHost:        r.listenHost,
		ListenPort:        r.listenPort,
		ActiveConnections: r.active.Load(),
		TotalConnections:  r.total.Load(),
		BytesSent:         r.sent.Load(),
		BytesReceived:     r.received.Load(),
		StartedAt:         r.started,
	}
}

// SessionForwards owns VS Code-style one-click local forwards attached to live
// SSH terminals.
type SessionForwards struct {
	mu         sync.Mutex
	ctx        context.Context
	targets    TargetLookup
	adapter    SessionPortAdapter
	runtimes   map[string]*sessionForwardRuntime
	discovered map[sessionKey]map[int][]string
	closed     bool
}

func NewSessionForwards(ctx context.Context, targets TargetLookup, adapter SessionPortAdapter) *SessionForwards {
	return &SessionForwards{
		ctx:        ctx,
		targets:    targets,
		adapter:    adapter,
		runtimes:   make(map[string]*sessionForwardRuntime),
		discovered: make(map[sessionKey]map[int][]string),
	}
}

func classifyPortBinds(binds []string) (allowSessionForwarder bool, preferIPv6 bool) {
	hasExplicitIPv4 := false
	hasIPv6 := false
	for _, bind := range binds {
		if isExplicitIPv4BindAddr(bind) {
			hasExplicitIPv4 = true
		} else if isIPv6BindAddr(bind) {
			hasIPv6 = true
		}
	}
	return hasExplicitIPv4, hasIPv6 && !hasExplicitIPv4
}

func (sf *SessionForwards) cacheDiscoveredPorts(owner, terminalID string, ports []ListeningPort) {
	key := sessionKey{owner: owner, terminalID: terminalID}
	binds := make(map[int][]string, len(ports))
	for _, p := range ports {
		existing := binds[p.Port]
		for _, addr := range p.observedBindAddrs() {
			existing = appendUniqueBindAddr(existing, addr)
		}
		if len(existing) > 0 {
			sort.Strings(existing)
			binds[p.Port] = existing
		}
	}
	sf.mu.Lock()
	if !sf.closed {
		if sf.discovered == nil {
			sf.discovered = make(map[sessionKey]map[int][]string)
		}
		sf.discovered[key] = binds
	}
	sf.mu.Unlock()
}

func (sf *SessionForwards) discoveredBindsLocked(owner, terminalID string, port int) []string {
	binds := sf.discovered[sessionKey{owner: owner, terminalID: terminalID}]
	if binds == nil {
		return nil
	}
	return binds[port]
}

func (sf *SessionForwards) Discover(ctx context.Context, owner, terminalID string) (SessionPorts, error) {
	target, err := sf.targets.Target(owner, terminalID)
	if err != nil {
		return SessionPorts{}, err
	}
	if target.Local || target.Shared == nil {
		return SessionPorts{
			Supported: false,
			Reason:    "本地终端无需远端端口发现。",
			Ports:     []ListeningPort{},
			Forwards:  sf.listLockedCopy(owner, terminalID),
		}, nil
	}
	ports, supported, err := sf.adapter.DiscoverPorts(ctx, target)
	if err != nil {
		return SessionPorts{
			Supported: false,
			Reason:    fault.As(err).Message,
			Ports:     []ListeningPort{},
			Forwards:  sf.listLockedCopy(owner, terminalID),
		}, nil
	}
	forwards := sf.listLockedCopy(owner, terminalID)
	byRemote := make(map[int]SessionForward, len(forwards))
	for _, f := range forwards {
		byRemote[f.RemotePort] = f
	}
	if !supported {
		return SessionPorts{
			Supported: false,
			Reason:    "远端系统缺少 ss、/proc/net/tcp 或 lsof，暂不支持自动发现端口；仍可手动添加 -L 隧道。",
			Ports:     []ListeningPort{},
			Forwards:  forwards,
		}, nil
	}
	sf.cacheDiscoveredPorts(owner, terminalID, ports)
	for i := range ports {
		if f, ok := byRemote[ports[i].Port]; ok {
			ports[i].ForwardID = f.ID
			ports[i].LocalPort = f.ListenPort
		}
	}
	return SessionPorts{
		Supported: true,
		Ports:     ports,
		Forwards:  forwards,
	}, nil
}

func (sf *SessionForwards) ListOwner(owner string) []SessionForward {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	result := make([]SessionForward, 0)
	for _, r := range sf.runtimes {
		if r.owner == owner {
			result = append(result, r.snapshot())
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].TerminalID != result[j].TerminalID {
			return result[i].TerminalID < result[j].TerminalID
		}
		return result[i].RemotePort < result[j].RemotePort
	})
	return result
}

func (sf *SessionForwards) listLockedCopy(owner, terminalID string) []SessionForward {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	result := make([]SessionForward, 0)
	for _, r := range sf.runtimes {
		if r.owner == owner && r.terminalID == terminalID {
			result = append(result, r.snapshot())
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RemotePort < result[j].RemotePort })
	return result
}

func (sf *SessionForwards) Start(ctx context.Context, owner, terminalID string, remotePort, requestedLocalPort int) (SessionForward, error) {
	if remotePort < 1 || remotePort > 65535 {
		return SessionForward{}, fault.New(400, "invalid_tunnel_port", "远端端口范围为 1–65535。")
	}
	if requestedLocalPort < 0 || requestedLocalPort > 65535 {
		return SessionForward{}, fault.New(400, "invalid_tunnel_port", "本地端口范围为 1–65535。")
	}
	target, err := sf.targets.Target(owner, terminalID)
	if err != nil {
		return SessionForward{}, err
	}
	if target.Local || target.Shared == nil {
		return SessionForward{}, fault.New(400, "forward_unsupported", "本地终端不支持端口转发。")
	}
	sf.mu.Lock()
	if sf.closed {
		sf.mu.Unlock()
		return SessionForward{}, fault.New(409, "service_closed", "服务正在退出。")
	}
	for _, existing := range sf.runtimes {
		if existing.owner == owner && existing.terminalID == terminalID && existing.remotePort == remotePort {
			view := existing.snapshot()
			sf.mu.Unlock()
			return view, nil
		}
	}
	allowSessionForwarder, _ := classifyPortBinds(sf.discoveredBindsLocked(owner, terminalID, remotePort))
	sf.mu.Unlock()

	var forwarder Forwarder
	usedSessionForwarder := false
	if portAware, ok := sf.adapter.(SessionForwardAdapter); ok && allowSessionForwarder {
		forwarder, err = portAware.OpenSessionForwarder(ctx, target, remotePort)
		usedSessionForwarder = true
	} else {
		forwarder, err = sf.adapter.OpenSharedForwarder(target)
	}
	if err != nil {
		return SessionForward{}, err
	}
	listener, listenPort, err := listenLocalWithFallback(remotePort, requestedLocalPort)
	if err != nil {
		_ = forwarder.Close()
		return SessionForward{}, err
	}
	runtimeCtx, cancel := context.WithCancel(sf.ctx)
	runtime := &sessionForwardRuntime{
		owner:      owner,
		terminalID: terminalID,
		id:         ident.New(),
		remotePort: remotePort,
		listenHost: "127.0.0.1",
		listenPort: listenPort,
		listener:   listener,
		forwarder:  forwarder,
		cancel:     cancel,
		started:    time.Now().UTC(),
	}
	sf.mu.Lock()
	if sf.closed {
		sf.mu.Unlock()
		cancel()
		_ = listener.Close()
		_ = forwarder.Close()
		return SessionForward{}, fault.New(409, "service_closed", "服务正在退出。")
	}
	if ctx.Err() != nil {
		sf.mu.Unlock()
		cancel()
		_ = listener.Close()
		_ = forwarder.Close()
		return SessionForward{}, fault.New(408, "request_canceled", "请求已取消。")
	}
	for _, existing := range sf.runtimes {
		if existing.owner == owner && existing.terminalID == terminalID && existing.remotePort == remotePort {
			view := existing.snapshot()
			sf.mu.Unlock()
			cancel()
			_ = listener.Close()
			_ = forwarder.Close()
			return view, nil
		}
	}
	if !usedSessionForwarder {
		_, preferIPv6 := classifyPortBinds(sf.discoveredBindsLocked(owner, terminalID, remotePort))
		runtime.preferIPv6.Store(preferIPv6)
	}
	sf.runtimes[runtime.id] = runtime
	sf.mu.Unlock()

	go sf.accept(runtimeCtx, runtime)
	go func() {
		select {
		case <-forwarder.Done():
			sf.stopRuntime(runtime)
		case <-runtimeCtx.Done():
		}
	}()
	return runtime.snapshot(), nil
}

func listenLocalWithFallback(remotePort, requestedLocalPort int) (net.Listener, int, error) {
	if requestedLocalPort > 0 {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(requestedLocalPort)))
		if err != nil {
			switch {
			case isAddrInUse(err):
				return nil, 0, fault.New(409, "port_in_use", "本机端口 "+strconv.Itoa(requestedLocalPort)+" 已被占用。")
			case isListenPermissionDenied(err):
				return nil, 0, fault.New(403, "port_permission_denied", "当前用户无权监听本机端口 "+strconv.Itoa(requestedLocalPort)+"。")
			default:
				return nil, 0, fault.New(502, "listen_failed", "无法监听本机端口。")
			}
		}
		return listener, listener.Addr().(*net.TCPAddr).Port, nil
	}
	// VS Code style: try remotePort first, then +1 and +2 sequentially when
	// occupied/unavailable (capped at 65535), and fall back to an OS-assigned
	// ephemeral loopback port if all three fail.
	// Only fall back on occupied / permission-denied errors; surface other OS
	// failures immediately.
	candidates := make([]int, 0, 3)
	for offset := 0; offset <= 2; offset++ {
		port := remotePort + offset
		if port > 65535 {
			break
		}
		candidates = append(candidates, port)
	}
	for _, port := range candidates {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			return listener, listener.Addr().(*net.TCPAddr).Port, nil
		}
		if !isAddrInUse(err) && !isListenPermissionDenied(err) {
			return nil, 0, fault.New(502, "listen_failed", "无法监听本机端口。")
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, fault.New(502, "listen_failed", "无法分配本地转发端口。")
	}
	return listener, listener.Addr().(*net.TCPAddr).Port, nil
}

func (sf *SessionForwards) accept(ctx context.Context, r *sessionForwardRuntime) {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				sf.stopRuntime(r)
			}
			return
		}
		if r.active.Load() >= connectionLimit {
			_ = conn.Close()
			continue
		}
		r.active.Add(1)
		r.total.Add(1)
		go func() {
			defer r.active.Add(-1)
			defer conn.Close()
			remote, err := dialSessionRemote(ctx, r)
			if err != nil {
				return
			}
			defer remote.Close()
			stop := context.AfterFunc(ctx, func() {
				_ = conn.Close()
				_ = remote.Close()
			})
			defer stop()
			var wg sync.WaitGroup
			wg.Add(2)
			pipe := func(dst, src net.Conn, counter *atomic.Int64) {
				defer wg.Done()
				n, _ := io.Copy(dst, src)
				counter.Add(n)
				if hc, ok := dst.(interface{ CloseWrite() error }); ok {
					_ = hc.CloseWrite()
				} else {
					_ = dst.Close()
				}
			}
			go pipe(remote, conn, &r.sent)
			go pipe(conn, remote, &r.received)
			wg.Wait()
		}()
	}
}

func dialSessionRemote(ctx context.Context, r *sessionForwardRuntime) (net.Conn, error) {
	candidates := r.remoteCandidates()
	dialCtx, cancel := context.WithTimeout(ctx, sessionForwardDialTimeout)
	defer cancel()
	remote, err := r.forwarder.DialContext(dialCtx, "tcp", candidates[0])
	if err == nil {
		return remote, nil
	}
	if !shouldFallbackLoopbackDial(ctx, dialCtx, r.forwarder, err) {
		return nil, err
	}
	remote, err = r.forwarder.DialContext(dialCtx, "tcp", candidates[1])
	if err != nil {
		return nil, err
	}
	r.preferIPv6.Store(strings.HasPrefix(candidates[1], "["))
	return remote, nil
}

func shouldFallbackLoopbackDial(ctx, dialCtx context.Context, forwarder Forwarder, err error) bool {
	if err == nil || ctx.Err() != nil || dialCtx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	select {
	case <-forwarder.Done():
		return false
	default:
	}
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem.Code == "tunnel_target_refused"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

func (sf *SessionForwards) stopRuntime(r *sessionForwardRuntime) {
	r.stopOnce.Do(func() {
		sf.mu.Lock()
		if sf.runtimes[r.id] == r {
			delete(sf.runtimes, r.id)
		}
		sf.mu.Unlock()
		r.cancel()
		_ = r.listener.Close()
		_ = r.forwarder.Close()
	})
}

func (sf *SessionForwards) Stop(owner, terminalID, forwardID string) error {
	sf.mu.Lock()
	r := sf.runtimes[forwardID]
	if r == nil || r.owner != owner || r.terminalID != terminalID {
		sf.mu.Unlock()
		return fault.New(404, "forward_not_found", "转发不存在或已停止。")
	}
	sf.mu.Unlock()
	sf.stopRuntime(r)
	return nil
}

// EvictTerminal removes cached port-discovery bindings for a closed terminal.
// When owner is empty, every entry matching terminalID across owners is removed
// (terminal IDs are globally unique), matching terminals.Service.OnSessionClose.
func (sf *SessionForwards) EvictTerminal(owner, terminalID string) {
	if terminalID == "" {
		return
	}
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if owner != "" {
		delete(sf.discovered, sessionKey{owner: owner, terminalID: terminalID})
		return
	}
	for key := range sf.discovered {
		if key.terminalID == terminalID {
			delete(sf.discovered, key)
		}
	}
}

func (sf *SessionForwards) CloseOwner(owner string) {
	sf.mu.Lock()
	var owned []*sessionForwardRuntime
	for _, r := range sf.runtimes {
		if r.owner == owner {
			owned = append(owned, r)
		}
	}
	for key := range sf.discovered {
		if key.owner == owner {
			delete(sf.discovered, key)
		}
	}
	sf.mu.Unlock()
	for _, r := range owned {
		sf.stopRuntime(r)
	}
}

func (sf *SessionForwards) Close() {
	sf.mu.Lock()
	sf.closed = true
	all := make([]*sessionForwardRuntime, 0, len(sf.runtimes))
	for _, r := range sf.runtimes {
		all = append(all, r)
	}
	clear(sf.discovered)
	sf.mu.Unlock()
	for _, r := range all {
		sf.stopRuntime(r)
	}
}
