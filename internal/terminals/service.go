package terminals

import (
	"context"
	"io"
	"sync"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/ident"
)

const DefaultMaxSessions = 32

type Shell interface {
	Stdout() io.Reader
	Stderr() io.Reader
	Input() io.Writer
	Resize(rows, cols int) error
	Wait() Exit
	Transport() connections.Transport
	Close() error
}

// Exit is how a remote shell ended: an exit status, a signal, or a lost
// connection without either.
type Exit struct {
	Code         *int
	Signal       string
	Disconnected bool
}

type Connector interface {
	OpenTerminal(context.Context, connections.Target, int, int) (Shell, error)
}

type Info struct {
	ID         string     `json:"id"`
	HostID     string     `json:"hostId"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	ExitCode   *int       `json:"exitCode,omitempty"`
	ExitSignal string     `json:"exitSignal,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	Attached   bool       `json:"attached"`
	Resumable  bool       `json:"resumable"`
	Rows       int        `json:"rows"`
	Cols       int        `json:"cols"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
}

type Options struct {
	// MaxSessions bounds live and dialing terminals. 0 means unlimited.
	MaxSessions int
	// DetachTTL controls how long a detached terminal stays alive. 0 (the
	// default) keeps sessions alive until explicitly closed, logged out, or
	// the server stops.
	DetachTTL time.Duration
	// VTScrollback bounds lines retained in each backend VT screen. Older
	// lines are silently evicted without prompting the user.
	VTScrollback int
}

type writeRequest struct {
	data []byte
	done chan error
}

type resizeTarget struct {
	rows int
	cols int
}

type Session struct {
	mu           sync.Mutex
	info         Info
	target       connections.Target
	shell        Shell
	stream       *Stream
	screen       *Screen
	detachTTL    time.Duration
	ctx          context.Context
	cancel       context.CancelFunc
	shellDone    chan struct{}
	inputCh      chan writeRequest
	resizeCh     chan struct{}
	resizeMu     sync.Mutex
	pendingSize  *resizeTarget
	attached     bool
	timer        *time.Timer
	expiresAt    time.Time
	closeOnce    sync.Once
	onExpire     func()
	onCloseHooks []func()
}

type Service struct {
	mu             sync.Mutex
	connector      Connector
	maxSessions    int
	detachTTL      time.Duration
	vtScrollback   int
	ctx            context.Context
	cancel         context.CancelFunc
	sessions       map[string]*Session
	onSessionClose []func(sessionID string)
	pending        int
	closed         bool
}

func New(ctx context.Context, connector Connector) *Service {
	return NewWithOptions(ctx, connector, Options{
		MaxSessions:  DefaultMaxSessions,
		DetachTTL:    0,
		VTScrollback: DefaultVTScrollback,
	})
}

func NewWithOptions(ctx context.Context, connector Connector, options Options) *Service {
	root, cancel := context.WithCancel(ctx)
	scrollback := options.VTScrollback
	if scrollback < 0 {
		scrollback = 0
	}
	maxSessions := options.MaxSessions
	if maxSessions < 0 {
		maxSessions = 0
	}
	detachTTL := options.DetachTTL
	if detachTTL < 0 {
		detachTTL = 0
	}
	return &Service{
		connector:    connector,
		maxSessions:  maxSessions,
		detachTTL:    detachTTL,
		vtScrollback: scrollback,
		ctx:          root,
		cancel:       cancel,
		sessions:     make(map[string]*Session),
	}
}

// OnSessionClose registers a callback fired whenever a terminal session closes
// (used by auxiliary services such as SFTP pools to release per-terminal state).
func (service *Service) OnSessionClose(hook func(sessionID string)) {
	if hook == nil {
		return
	}
	service.mu.Lock()
	service.onSessionClose = append(service.onSessionClose, hook)
	service.mu.Unlock()
}

func (service *Service) Create(ctx context.Context, target connections.Target, rows, cols int) (*Session, error) {
	if err := ValidateSize(rows, cols); err != nil {
		return nil, err
	}
	service.mu.Lock()
	if service.closed || (service.maxSessions > 0 && len(service.sessions)+service.pending >= service.maxSessions) {
		service.mu.Unlock()
		return nil, fault.New(429, "terminal_limit", "同时打开的终端数量已达上限。")
	}
	service.pending++
	service.mu.Unlock()
	defer func() {
		service.mu.Lock()
		service.pending--
		service.mu.Unlock()
	}()
	dialContext, cancelDial := context.WithCancel(ctx)
	stopShutdown := context.AfterFunc(service.ctx, cancelDial)
	defer stopShutdown()
	defer cancelDial()
	shell, err := service.connector.OpenTerminal(dialContext, target, rows, cols)
	if err != nil {
		return nil, err
	}
	target.Interaction = nil
	sessionContext, cancel := context.WithCancel(service.ctx)
	stream := NewStream(BufferLimit)
	// Sessions start detached until a browser WebSocket attaches, so early
	// remote output never blocks the PTY if no browser attaches right away.
	stream.SetAttached(false)
	screen := NewScreen(rows, cols, service.vtScrollback)
	session := &Session{
		info: Info{
			ID:        ident.New(),
			HostID:    target.Host.ID,
			Name:      target.Host.Name,
			Status:    "running",
			CreatedAt: time.Now().UTC(),
			Resumable: true,
			Rows:      rows,
			Cols:      cols,
		},
		target:    target,
		shell:     shell,
		stream:    stream,
		screen:    screen,
		detachTTL: service.detachTTL,
		ctx:       sessionContext,
		cancel:    cancel,
		shellDone: make(chan struct{}),
		inputCh:   make(chan writeRequest, 32),
		resizeCh:  make(chan struct{}, 1),
	}
	session.onExpire = func() { service.expire(session.info.ID) }
	service.mu.Lock()
	if service.closed {
		service.mu.Unlock()
		session.Close()
		return nil, context.Canceled
	}
	if len(service.onSessionClose) > 0 {
		id := session.info.ID
		session.onCloseHooks = make([]func(), 0, len(service.onSessionClose))
		for _, hook := range service.onSessionClose {
			h := hook
			session.onCloseHooks = append(session.onCloseHooks, func() { h(id) })
		}
	}
	service.sessions[session.info.ID] = session
	service.mu.Unlock()
	session.mu.Lock()
	session.scheduleExpireLocked()
	session.mu.Unlock()
	session.start()
	return session, nil
}

func (session *Session) scheduleExpireLocked() {
	if session.timer != nil {
		session.timer.Stop()
		session.timer = nil
	}
	session.expiresAt = time.Time{}
	session.info.ExpiresAt = nil
	if session.detachTTL > 0 && session.info.Status != "closed" {
		expires := time.Now().UTC().Add(session.detachTTL)
		session.expiresAt = expires
		session.info.ExpiresAt = &expires
		session.timer = time.AfterFunc(session.detachTTL, session.onExpire)
	}
}

func (service *Service) Get(owner, sessionID string) (*Session, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	session := service.sessions[sessionID]
	if session == nil || session.target.Owner != owner {
		return nil, fault.New(404, "terminal_not_found", "终端不存在或已结束。")
	}
	return session, nil
}

// Target returns what other capabilities need to reach the same host. It
// never carries an interaction: background work cannot ask the user.
func (service *Service) Target(owner, sessionID string) (connections.Target, error) {
	session, err := service.Get(owner, sessionID)
	if err != nil {
		return connections.Target{}, err
	}
	target := session.target
	target.Interaction = nil
	target.Shared = session.shell.Transport()
	return target, nil
}

func (service *Service) List(owner string) []Info {
	service.mu.Lock()
	defer service.mu.Unlock()
	result := make([]Info, 0)
	for _, session := range service.sessions {
		if session.target.Owner == owner {
			result = append(result, session.Info())
		}
	}
	return result
}

func (service *Service) Remove(owner, sessionID string) error {
	service.mu.Lock()
	session := service.sessions[sessionID]
	if session == nil || session.target.Owner != owner {
		service.mu.Unlock()
		return fault.New(404, "terminal_not_found", "终端不存在或已结束。")
	}
	delete(service.sessions, sessionID)
	service.mu.Unlock()
	session.Close()
	return nil
}

func (service *Service) CloseOwner(owner string) {
	for _, session := range service.List(owner) {
		service.Remove(owner, session.ID)
	}
}

func (service *Service) expire(sessionID string) {
	service.mu.Lock()
	session := service.sessions[sessionID]
	if session == nil {
		service.mu.Unlock()
		return
	}
	session.mu.Lock()
	if session.attached || session.detachTTL <= 0 || time.Now().Before(session.expiresAt) {
		session.mu.Unlock()
		service.mu.Unlock()
		return
	}
	session.info.Status = "closed"
	session.info.Resumable = false
	delete(service.sessions, sessionID)
	session.mu.Unlock()
	service.mu.Unlock()
	session.Close()
}

func (service *Service) Close() {
	service.mu.Lock()
	service.closed = true
	active := service.sessions
	service.sessions = make(map[string]*Session)
	service.mu.Unlock()
	service.cancel()
	for _, session := range active {
		session.Close()
	}
}

func (session *Session) start() {
	var readers sync.WaitGroup
	readers.Add(2)
	for _, source := range []io.Reader{session.shell.Stdout(), session.shell.Stderr()} {
		go func(reader io.Reader) {
			defer readers.Done()
			buffer := make([]byte, FrameLimit)
			var carry [4]byte
			carryLen := 0
			for {
				if carryLen > 0 {
					copy(buffer, carry[:carryLen])
				}
				count, err := reader.Read(buffer[carryLen:])
				total := carryLen + count
				carryLen = 0
				if total > 0 {
					emit := total
					// Only hold back an incomplete UTF-8 character across a full
					// read boundary so stdout and stderr cannot split a rune in
					// half when interleaved.
					if err == nil && total == len(buffer) {
						if tail := incompleteUTF8Tail(buffer[:total]); tail > 0 && tail < total {
							emit = total - tail
							copy(carry[:], buffer[emit:total])
							carryLen = tail
						}
					}
					if appendError := session.stream.AppendObserved(session.ctx, buffer[:emit], session.screen.Write); appendError != nil {
						return
					}
				}
				if err != nil {
					if carryLen > 0 {
						_ = session.stream.AppendObserved(session.ctx, carry[:carryLen], session.screen.Write)
					}
					return
				}
			}
		}(source)
	}
	go session.writeLoop()
	go func() {
		exit := session.shell.Wait()
		session.mu.Lock()
		if session.info.Status != "closed" {
			session.info.Status = "exited"
			session.info.ExitCode = exit.Code
			session.info.ExitSignal = exit.Signal
			if exit.Disconnected {
				session.info.Status = "disconnected"
			}
		}
		session.mu.Unlock()
		close(session.shellDone)
		readers.Wait()
		session.stream.Close()
	}()
}

// writeLoop serializes input writes and coalesced resize requests on a single
// goroutine per session so a slow remote link never spawns unbounded goroutines
// or forces Session.Close() on a transient stall.
func (session *Session) writeLoop() {
	for {
		select {
		case <-session.ctx.Done():
			return
		case <-session.shellDone:
			return
		case req := <-session.inputCh:
			_, err := session.shell.Input().Write(req.data)
			req.done <- err
		case <-session.resizeCh:
			session.resizeMu.Lock()
			target := session.pendingSize
			session.pendingSize = nil
			session.resizeMu.Unlock()
			if target != nil {
				_ = session.shell.Resize(target.rows, target.cols)
			}
		}
	}
}

func (session *Session) Info() Info {
	session.mu.Lock()
	defer session.mu.Unlock()
	info := session.info
	info.Attached = session.attached
	info.Resumable = session.info.Status != "closed"
	return info
}

func (session *Session) Stream() *Stream {
	return session.stream
}

// Snapshot carries the serialized backend VT screen alongside the exact stream
// offset immediately following those rendered bytes.
type Snapshot struct {
	Data   []byte
	Offset uint64
	Rows   int
	Cols   int
}

func (session *Session) Attach(offset uint64) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.attached || session.info.Status == "closed" {
		return fault.New(409, "terminal_attached", "终端已在另一个窗口打开，或已关闭。")
	}
	if err := session.stream.AttachAt(offset); err != nil {
		return fault.New(409, "resume_unavailable", "原终端画面已不可恢复，请关闭此会话并重新连接。")
	}
	session.attached = true
	session.info.Attached = true
	if session.timer != nil {
		session.timer.Stop()
		session.timer = nil
	}
	session.expiresAt = time.Time{}
	session.info.ExpiresAt = nil
	return nil
}

// AttachWithSnapshot attaches a fresh browser viewport to a live or ended
// session, atomically capturing the backend VT snapshot and exact stream offset
// aligned to a clean UTF-8/VT parser boundary so subsequent output resumes with
// zero gap, duplication, or garbled trailing sequences.
func (session *Session) AttachWithSnapshot() (Snapshot, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.attached || session.info.Status == "closed" {
		return Snapshot{}, fault.New(409, "terminal_attached", "终端已在另一个窗口打开，或已关闭。")
	}
	var snapshot Snapshot
	err := session.stream.ResetToAndAttachTail(func(streamEnd, availableTail uint64, closed bool) uint64 {
		data, pendingLen, rows, cols := session.screen.SnapshotForResume(closed, availableTail)
		if closed || pendingLen > availableTail || pendingLen > streamEnd {
			pendingLen = 0
		}
		snapshot = Snapshot{
			Data:   data,
			Offset: streamEnd - pendingLen,
			Rows:   rows,
			Cols:   cols,
		}
		return pendingLen
	})
	if err != nil {
		return Snapshot{}, fault.New(409, "resume_unavailable", "原终端已关闭，请重新连接。")
	}
	session.attached = true
	session.info.Attached = true
	if session.timer != nil {
		session.timer.Stop()
		session.timer = nil
	}
	session.expiresAt = time.Time{}
	session.info.ExpiresAt = nil
	return snapshot, nil
}

func (session *Session) Detach() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.attached = false
	session.info.Attached = false
	session.stream.SetAttached(false)
	session.scheduleExpireLocked()
}

const ioStallTimeout = 30 * time.Second

func (session *Session) Write(data []byte) error {
	if len(data) > FrameLimit {
		return fault.New(400, "input_too_large", "单次输入超过限制。")
	}
	req := writeRequest{
		data: append([]byte(nil), data...),
		done: make(chan error, 1),
	}
	timer := time.NewTimer(ioStallTimeout)
	defer timer.Stop()
	select {
	case session.inputCh <- req:
	case <-session.ctx.Done():
		return io.ErrClosedPipe
	case <-session.shellDone:
		return io.ErrClosedPipe
	case <-timer.C:
		return fault.New(504, "input_timeout", "远端终端输入响应超时，请稍后重试或重连。")
	}
	select {
	case err := <-req.done:
		return err
	case <-session.ctx.Done():
		return io.ErrClosedPipe
	case <-session.shellDone:
		return io.ErrClosedPipe
	case <-timer.C:
		return fault.New(504, "input_timeout", "远端终端输入响应超时，请稍后重试或重连。")
	}
}

func (session *Session) Resize(rows, cols int) error {
	if err := ValidateSize(rows, cols); err != nil {
		return err
	}
	session.screen.Resize(rows, cols)
	session.mu.Lock()
	closed := session.info.Status == "closed"
	session.info.Rows = rows
	session.info.Cols = cols
	session.mu.Unlock()
	if closed {
		return io.ErrClosedPipe
	}
	session.resizeMu.Lock()
	session.pendingSize = &resizeTarget{rows: rows, cols: cols}
	session.resizeMu.Unlock()
	select {
	case session.resizeCh <- struct{}{}:
	default:
	}
	return nil
}

func (session *Session) Close() {
	session.closeOnce.Do(func() {
		session.mu.Lock()
		session.info.Status = "closed"
		session.info.Resumable = false
		if session.timer != nil {
			session.timer.Stop()
			session.timer = nil
		}
		session.expiresAt = time.Time{}
		session.info.ExpiresAt = nil
		hooks := session.onCloseHooks
		session.onCloseHooks = nil
		session.mu.Unlock()
		session.cancel()
		session.stream.Close()
		session.screen.Close()
		session.shell.Close()
		for _, hook := range hooks {
			hook()
		}
	})
}

func ValidateSize(rows, cols int) error {
	if rows < 1 || rows > 500 || cols < 2 || cols > 1000 {
		return fault.New(400, "invalid_terminal_size", "终端尺寸无效。")
	}
	return nil
}
