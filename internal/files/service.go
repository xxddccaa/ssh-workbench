package files

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/ident"
	"sshworkbench/internal/textdoc"
)

const EditorLimit = textdoc.Limit
const UploadLimit = 1024 * 1024 * 1024
const ArchiveLimit = 4 * 1024 * 1024 * 1024
const TreeEntryLimit = 10000
const TreeDepthLimit = 32
const controlIdleTTL = 60 * time.Second
const controlCancelGrace = 250 * time.Millisecond
const (
	controlSlotLimit       = 12
	gitStatusSlotLimit     = 4
	transferSlotLimit      = 4
	uploadSlotLimit        = 2
	batchListMaxPaths      = 24
	batchListConcurrency   = 4
	batchListPerDirTimeout = 3 * time.Second
	statDirsMaxPaths       = 64
	statDirsConcurrency    = 6
)

type Entry struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	Directory  bool      `json:"directory"`
	Symlink    bool      `json:"symlink"`
	Accessible bool      `json:"accessible"`
	Mode       string    `json:"mode"`
	ModifiedAt time.Time `json:"modifiedAt"`
}

type Listing struct {
	Path    string  `json:"path"`
	Entries []Entry `json:"entries"`
}

type BatchListResult struct {
	Listings []Listing         `json:"listings"`
	Errors   map[string]string `json:"errors,omitempty"`
}

type DirStat struct {
	Exists     bool       `json:"exists"`
	ModifiedAt *time.Time `json:"modifiedAt,omitempty"`
}

type StatDirsResult struct {
	Stats map[string]DirStat `json:"stats"`
}

type Document = textdoc.Document

type Mutation struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Name      string `json:"name,omitempty"`
	Directory bool   `json:"directory,omitempty"`
	Recursive bool   `json:"recursive,omitempty"`
	Mode      string `json:"mode,omitempty"`
	// Expected is the entry count the user confirmed for a recursive delete.
	Expected int `json:"expected,omitempty"`
}

type Usage struct {
	Path        string `json:"path"`
	Files       int    `json:"files"`
	Directories int    `json:"directories"`
	Symlinks    int    `json:"symlinks"`
	Bytes       int64  `json:"bytes"`
	Unsupported int    `json:"unsupported"`
}

type sharedControl struct {
	owner     string
	remote    Remote
	refs      int
	staleRefs int
	evicted   bool
	closed    bool
	timer     *time.Timer
}

type controlDial struct {
	owner   string
	evicted bool
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

type Service struct {
	connector      Connector
	gitProber      GitProber
	targets        TargetSource
	controlSlots   chan struct{}
	gitStatusSlots chan struct{}
	transferSlots  chan struct{}
	uploadSlots    chan struct{}
	closeCtx       context.Context
	closeCancel    context.CancelFunc
	poolMu         sync.Mutex
	controls       map[string]*sharedControl
	retired        map[*sharedControl]string
	dialing        map[string]*controlDial
	closed         bool
}

func New(connector Connector, targets TargetSource) *Service {
	prober, _ := connector.(GitProber)
	return NewWithGitProber(connector, prober, targets)
}

func NewWithGitProber(connector Connector, prober GitProber, targets TargetSource) *Service {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Service{
		connector:      connector,
		gitProber:      prober,
		targets:        targets,
		controlSlots:   make(chan struct{}, controlSlotLimit),
		gitStatusSlots: make(chan struct{}, gitStatusSlotLimit),
		transferSlots:  make(chan struct{}, transferSlotLimit),
		uploadSlots:    make(chan struct{}, uploadSlotLimit),
		closeCtx:       closeCtx,
		closeCancel:    closeCancel,
		controls:       make(map[string]*sharedControl),
		retired:        make(map[*sharedControl]string),
		dialing:        make(map[string]*controlDial),
	}
}

// EvictTerminal closes and removes any cached, retired, or in-flight SFTP
// control connection for terminalID (called when the terminal session closes).
func (service *Service) EvictTerminal(terminalID string) {
	service.poolMu.Lock()
	if inflight := service.dialing[terminalID]; inflight != nil {
		inflight.evicted = true
		delete(service.dialing, terminalID)
		inflight.cancel()
	}
	var toClose []Remote
	if entry := service.controls[terminalID]; entry != nil {
		delete(service.controls, terminalID)
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
		if !entry.closed {
			entry.closed = true
			toClose = append(toClose, entry.remote)
		}
	}
	for entry, tid := range service.retired {
		if tid != terminalID {
			continue
		}
		delete(service.retired, entry)
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
		if !entry.closed {
			entry.closed = true
			toClose = append(toClose, entry.remote)
		}
	}
	service.poolMu.Unlock()
	for _, remote := range toClose {
		_ = remote.Close()
	}
}

// Close releases all cached and retired SFTP control connections and cancels in-flight dials.
func (service *Service) Close() {
	if service.closeCancel != nil {
		service.closeCancel()
	}
	service.poolMu.Lock()
	service.closed = true
	for terminalID, inflight := range service.dialing {
		inflight.evicted = true
		delete(service.dialing, terminalID)
		inflight.cancel()
	}
	entries := service.controls
	service.controls = make(map[string]*sharedControl)
	retired := service.retired
	service.retired = make(map[*sharedControl]string)
	var toClose []Remote
	for _, entry := range entries {
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
		if !entry.closed {
			entry.closed = true
			toClose = append(toClose, entry.remote)
		}
	}
	for entry := range retired {
		entry.evicted = true
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
		if !entry.closed {
			entry.closed = true
			toClose = append(toClose, entry.remote)
		}
	}
	service.poolMu.Unlock()
	for _, remote := range toClose {
		_ = remote.Close()
	}
}

func (service *Service) baseCloseCtx() context.Context {
	if service.closeCtx != nil {
		return service.closeCtx
	}
	return context.Background()
}

// armIdleTimerLocked schedules idle cleanup for an unused control entry.
// Caller must hold service.poolMu.
func (service *Service) armIdleTimerLocked(terminalID string, entry *sharedControl) {
	if entry.timer != nil {
		entry.timer.Stop()
	}
	entry.timer = time.AfterFunc(controlIdleTTL, func() {
		var expired Remote
		service.poolMu.Lock()
		if service.controls[terminalID] == entry && entry.refs == 0 {
			delete(service.controls, terminalID)
			entry.evicted = true
			entry.timer = nil
			if !entry.closed {
				entry.closed = true
				expired = entry.remote
			}
		}
		service.poolMu.Unlock()
		if expired != nil {
			_ = expired.Close()
		}
	})
}

// retireControlEntry marks a control entry evicted (removing it from the active
// pool so new requests open a fresh connection) and records a stale borrower
// (canceled or timed out). If no healthy active borrowers remain
// (`refs <= staleRefs`), the underlying transport is closed immediately to
// unblock stalled RPCs; otherwise it is tracked in `retired` and closed as soon
// as the last healthy borrower finishes (or on EvictTerminal / Close).
func (service *Service) retireControlEntry(terminalID string, entry *sharedControl, countStaleBorrower bool) {
	var toClose Remote
	service.poolMu.Lock()
	entry.evicted = true
	if countStaleBorrower {
		entry.staleRefs++
	}
	if service.controls[terminalID] == entry {
		delete(service.controls, terminalID)
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	if !entry.closed {
		if !countStaleBorrower || entry.refs <= entry.staleRefs {
			entry.closed = true
			delete(service.retired, entry)
			toClose = entry.remote
		} else {
			if service.retired == nil {
				service.retired = make(map[*sharedControl]string)
			}
			service.retired[entry] = terminalID
		}
	}
	service.poolMu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (service *Service) releaseSharedControl(owner, terminalID string, entry *sharedControl, healthy bool, wasStaleBorrower bool) {
	var toClose Remote
	checkLiveness := false

	service.poolMu.Lock()
	entry.refs--
	if wasStaleBorrower && entry.staleRefs > 0 {
		entry.staleRefs--
	}
	if !healthy {
		entry.evicted = true
		if service.controls[terminalID] == entry {
			delete(service.controls, terminalID)
		}
	}
	if entry.refs == 0 || (entry.evicted && entry.refs <= entry.staleRefs) {
		if entry.evicted || service.closed || service.controls[terminalID] != entry {
			if entry.timer != nil {
				entry.timer.Stop()
				entry.timer = nil
			}
			delete(service.retired, entry)
			if !entry.closed {
				entry.closed = true
				toClose = entry.remote
			}
		} else {
			checkLiveness = true
		}
	} else if entry.evicted && !entry.closed {
		if service.retired == nil {
			service.retired = make(map[*sharedControl]string)
		}
		service.retired[entry] = terminalID
	}
	service.poolMu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		return
	}
	if !checkLiveness {
		return
	}

	if _, aliveErr := service.targets.Target(owner, terminalID); aliveErr != nil {
		service.retireControlEntry(terminalID, entry, false)
		return
	}

	service.poolMu.Lock()
	if service.closed || entry.evicted || service.controls[terminalID] != entry {
		var lateClose Remote
		if (entry.refs == 0 || entry.refs <= entry.staleRefs) && !entry.closed {
			entry.closed = true
			delete(service.retired, entry)
			lateClose = entry.remote
		}
		service.poolMu.Unlock()
		if lateClose != nil {
			_ = lateClose.Close()
		}
		return
	}
	if entry.refs == 0 {
		service.armIdleTimerLocked(terminalID, entry)
	}
	service.poolMu.Unlock()

	// Re-check liveness after arming the idle timer to close any TOCTOU window
	// with a concurrent EvictTerminal during terminal close/logout.
	if _, stillAliveErr := service.targets.Target(owner, terminalID); stillAliveErr != nil {
		service.retireControlEntry(terminalID, entry, false)
	}
}

func isTransportHealthy(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrPermission) {
		return true
	}
	var problem *fault.Error
	if errors.As(err, &problem) && problem.Status >= 400 && problem.Status < 500 && problem.Status != 408 {
		return true
	}
	return false
}

func isOperationCancelledFault(err error) bool {
	var problem *fault.Error
	return errors.As(err, &problem) && problem.Status == 408 && problem.Code == "operation_cancelled"
}

// withControl borrows a per-terminal multiplexed SFTP control client (opening a
// singleflight-deduplicated one on miss) for short metadata/document operations
// so expanding file trees, batch prefetches, or Quick Peek do not re-handshake
// SSH on every call. Bulk transfers (Download, Archive via open; Upload via
// openDedicated) continue using dedicated connections.
func (service *Service) withControl(ctx context.Context, owner, terminalID string, retryOnDrop bool, fn func(Remote) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Always pass allowReuse=true so concurrent retries after a shared
		// drop coalesce through singleflight instead of redialing N times:
		// the broken entry has already been evicted by release(false).
		entry, release, reused, err := service.borrowControl(ctx, owner, terminalID, true)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			release(true, false)
			return err
		}

		// Watch for deadline expiration or stuck non-cancellable SFTP calls
		// (e.g. Stat / RealPath). Context-aware calls (ReadDirContext) exit
		// promptly on cancel and keep the shared control connection alive;
		// stalled calls retire the entry so healthy sibling borrowers (e.g.
		// Mutate / SaveDocument) finish first, then close the transport as soon
		// as no healthy borrowers remain.
		done := make(chan struct{})
		watchdogDone := make(chan struct{})
		var watchdogEvicted bool
		go func() {
			defer close(watchdogDone)
			select {
			case <-done:
				return
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.Canceled) {
					grace := time.NewTimer(controlCancelGrace)
					defer grace.Stop()
					select {
					case <-done:
						return
					case <-grace.C:
					}
				}
				watchdogEvicted = true
				service.retireControlEntry(terminalID, entry, true)
			}
		}()

		err = fn(entry.remote)
		close(done)
		<-watchdogDone

		healthy := false
		if !watchdogEvicted {
			switch {
			case err == nil:
				healthy = true
			case errors.Is(ctx.Err(), context.Canceled) && (errors.Is(err, context.Canceled) || isOperationCancelledFault(err)):
				// Clean caller cancellation (e.g. aborted directory prefetch,
				// Peek, or Inspect) does not indicate a broken SFTP transport.
				healthy = true
			case errors.Is(err, context.DeadlineExceeded):
				healthy = false
			default:
				healthy = isTransportHealthy(err)
			}
		}
		release(healthy, watchdogEvicted)
		if attempt == 1 || err == nil || !reused || !retryOnDrop || healthy || ctx.Err() != nil {
			return err
		}
	}
	return nil
}

func acquireSlot(ctx context.Context, slots chan struct{}) (func(), error) {
	// Reject already-canceled contexts before touching the semaphore so callers
	// never briefly consume a slot when both select cases are ready.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case slots <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-slots
			})
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func tryAcquireSlot(slots chan struct{}) (func(), bool) {
	select {
	case slots <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-slots
			})
		}, true
	default:
		return nil, false
	}
}

// gitStatusSlotChannel returns the dedicated GitStatus semaphore, falling back
// to controlSlots when a Service was constructed without initializing it.
func (service *Service) gitStatusSlotChannel() chan struct{} {
	if service.gitStatusSlots != nil {
		return service.gitStatusSlots
	}
	return service.controlSlots
}

func (service *Service) resolveRemoteTarget(owner, terminalID string) (connections.Target, error) {
	target, err := service.targets.Target(owner, terminalID)
	if err != nil {
		return connections.Target{}, err
	}
	if target.Local {
		return connections.Target{}, fault.New(400, "local_terminal_no_sftp", "本地终端不支持 SFTP 文件面板。")
	}
	return target, nil
}

func (service *Service) dialRemote(ctx context.Context, target connections.Target) (Remote, error) {
	dialContext, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return service.connector.OpenFiles(dialContext, target)
}

// openDedicated opens a non-pooled SFTP connection bound to ctx cancellation.
// Callers must already hold their bulkhead slot (transferSlots or uploadSlots).
func (service *Service) openDedicated(ctx context.Context, owner, terminalID string) (Remote, func(), error) {
	target, err := service.resolveRemoteTarget(owner, terminalID)
	if err != nil {
		return nil, nil, err
	}
	remote, err := service.dialRemote(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = remote.Close() })
	var once sync.Once
	return remote, func() {
		once.Do(func() {
			stop()
			_ = remote.Close()
		})
	}, nil
}

func (service *Service) openControl(ctx context.Context, owner, terminalID string, allowReuse bool) (Remote, func(healthy bool), bool, error) {
	entry, release, reused, err := service.borrowControl(ctx, owner, terminalID, allowReuse)
	if err != nil {
		return nil, nil, false, err
	}
	return entry.remote, func(healthy bool) { release(healthy, false) }, reused, nil
}

func (service *Service) borrowControl(ctx context.Context, owner, terminalID string, allowReuse bool) (*sharedControl, func(healthy bool, wasStaleBorrower bool), bool, error) {
	releaseSlot, err := acquireSlot(ctx, service.controlSlots)
	if err != nil {
		return nil, nil, false, err
	}
	target, err := service.resolveRemoteTarget(owner, terminalID)
	if err != nil {
		releaseSlot()
		return nil, nil, false, err
	}

	var entry *sharedControl
	reused := false

	for entry == nil {
		if err := ctx.Err(); err != nil {
			releaseSlot()
			return nil, nil, false, err
		}

		var closeStale Remote
		var waitDial *controlDial
		var startDial *controlDial
		var dialCtx context.Context

		service.poolMu.Lock()
		if service.closed {
			service.poolMu.Unlock()
			releaseSlot()
			return nil, nil, false, fault.New(503, "service_closed", "文件服务已关闭。")
		}
		if service.controls == nil {
			service.controls = make(map[string]*sharedControl)
		}
		if service.dialing == nil {
			service.dialing = make(map[string]*controlDial)
		}

		if allowReuse {
			if existing := service.controls[terminalID]; existing != nil && !existing.evicted && !existing.closed {
				if existing.owner == owner {
					if existing.timer != nil {
						existing.timer.Stop()
						existing.timer = nil
					}
					existing.refs++
					entry = existing
					reused = true
					service.poolMu.Unlock()
					break
				}
				// Different owner: evict the stale control entry.
				delete(service.controls, terminalID)
				existing.evicted = true
				if existing.timer != nil {
					existing.timer.Stop()
					existing.timer = nil
				}
				if existing.refs == 0 && !existing.closed {
					existing.closed = true
					closeStale = existing.remote
				} else if !existing.closed {
					if service.retired == nil {
						service.retired = make(map[*sharedControl]string)
					}
					service.retired[existing] = terminalID
				}
			}
			if inflight := service.dialing[terminalID]; inflight != nil && inflight.owner == owner && !inflight.evicted {
				waitDial = inflight
			} else {
				var dialCancel context.CancelFunc
				dialCtx, dialCancel = context.WithTimeout(service.baseCloseCtx(), 20*time.Second)
				startDial = &controlDial{
					owner:  owner,
					cancel: dialCancel,
					done:   make(chan struct{}),
				}
				service.dialing[terminalID] = startDial
				waitDial = startDial
			}
		}
		service.poolMu.Unlock()

		if closeStale != nil {
			_ = closeStale.Close()
		}

		if startDial != nil {
			go func(d *controlDial, dCtx context.Context) {
				defer d.cancel()
				remote, dialErr := service.dialRemote(dCtx, target)
				targetAlive := false
				if dialErr == nil {
					_, aliveErr := service.targets.Target(owner, terminalID)
					targetAlive = aliveErr == nil
					if !targetAlive {
						dialErr = aliveErr
					}
				}
				var discard Remote
				service.poolMu.Lock()
				if service.dialing[terminalID] == d {
					delete(service.dialing, terminalID)
				}
				if dialErr != nil {
					d.err = dialErr
					if remote != nil {
						discard = remote
					}
				} else if service.closed {
					d.err = fault.New(503, "service_closed", "文件服务已关闭。")
					discard = remote
				} else if d.evicted {
					d.err = fault.New(409, "terminal_closed", "终端连接已关闭。")
					discard = remote
				} else if existing := service.controls[terminalID]; existing == nil || existing.evicted || existing.closed {
					fresh := &sharedControl{owner: owner, remote: remote, refs: 0}
					service.controls[terminalID] = fresh
					service.armIdleTimerLocked(terminalID, fresh)
				} else {
					discard = remote
				}
				close(d.done)
				service.poolMu.Unlock()
				if discard != nil {
					_ = discard.Close()
				}
			}(startDial, dialCtx)
		}

		if waitDial != nil {
			select {
			case <-waitDial.done:
				if err := ctx.Err(); err != nil {
					releaseSlot()
					return nil, nil, false, err
				}
				if waitDial.err != nil {
					releaseSlot()
					return nil, nil, false, waitDial.err
				}
				continue
			case <-ctx.Done():
				releaseSlot()
				return nil, nil, false, ctx.Err()
			}
		}

		// Direct (!allowReuse) dial path.
		remote, dialErr := service.dialRemote(ctx, target)
		if dialErr != nil {
			releaseSlot()
			return nil, nil, false, dialErr
		}
		if err := ctx.Err(); err != nil {
			_ = remote.Close()
			releaseSlot()
			return nil, nil, false, err
		}
		if _, aliveErr := service.targets.Target(owner, terminalID); aliveErr != nil {
			_ = remote.Close()
			releaseSlot()
			return nil, nil, false, aliveErr
		}

		fresh := &sharedControl{owner: owner, remote: remote, refs: 1}
		var discardRemote Remote
		rejectedErr := error(nil)
		service.poolMu.Lock()
		if service.closed {
			fresh.evicted = true
			fresh.closed = true
			discardRemote = remote
			rejectedErr = fault.New(503, "service_closed", "文件服务已关闭。")
		} else {
			if existing := service.controls[terminalID]; existing != nil && !existing.evicted && !existing.closed {
				existing.evicted = true
				if existing.timer != nil {
					existing.timer.Stop()
					existing.timer = nil
				}
				if existing.refs == 0 {
					existing.closed = true
					discardRemote = existing.remote
				} else {
					if service.retired == nil {
						service.retired = make(map[*sharedControl]string)
					}
					service.retired[existing] = terminalID
				}
			}
			service.controls[terminalID] = fresh
			entry = fresh
			reused = false
		}
		service.poolMu.Unlock()

		if discardRemote != nil {
			_ = discardRemote.Close()
		}
		if rejectedErr != nil {
			releaseSlot()
			return nil, nil, false, rejectedErr
		}
	}

	var once sync.Once
	return entry, func(healthy bool, wasStaleBorrower bool) {
		once.Do(func() {
			releaseSlot()
			service.releaseSharedControl(owner, terminalID, entry, healthy, wasStaleBorrower)
		})
	}, reused, nil
}

func (service *Service) open(ctx context.Context, owner, terminalID string) (Remote, func(), error) {
	releaseSlot, err := acquireSlot(ctx, service.transferSlots)
	if err != nil {
		return nil, nil, err
	}
	remote, closeRemote, err := service.openDedicated(ctx, owner, terminalID)
	if err != nil {
		releaseSlot()
		return nil, nil, err
	}
	var once sync.Once
	return remote, func() {
		once.Do(func() {
			// Close the dedicated transport before freeing the slot so queued
			// transfers cannot pile up extra live SSH/SFTP channels.
			closeRemote()
			releaseSlot()
		})
	}, nil
}

func isCanonicalAbsolutePath(directory string) bool {
	if !strings.HasPrefix(directory, "/") {
		return false
	}
	if ValidatePath(directory) != nil {
		return false
	}
	return path.Clean(directory) == directory
}

func readDirectoryListing(ctx context.Context, remote Remote, directory string, skipRealPath bool) (Listing, error) {
	canonical := directory
	if !skipRealPath {
		resolved, err := remote.RealPath(directory)
		if err != nil {
			return Listing{}, FileError(err)
		}
		if err := ValidatePath(resolved); err != nil {
			return Listing{}, fault.New(415, "unsupported_path_encoding", "远端返回了不支持的目录路径编码。")
		}
		canonical = resolved
	}
	items, err := remote.ReadDir(ctx, canonical)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return Listing{}, err
		}
		return Listing{}, FileError(err)
	}
	if len(items) > 10000 {
		return Listing{}, fault.New(413, "directory_too_large", "目录超过 10,000 项，请使用终端筛选。")
	}
	result := Listing{Path: canonical, Entries: make([]Entry, 0, len(items))}
	for _, item := range items {
		valid := utf8.ValidString(item.Name()) && !strings.ContainsAny(item.Name(), "\x00/\\")
		entry := Entry{Name: item.Name(), Path: path.Join(canonical, item.Name()), Size: item.Size(), Directory: item.IsDir(), Symlink: item.Mode()&fs.ModeSymlink != 0, Accessible: valid, Mode: fmt.Sprintf("%04o", item.Mode().Perm()), ModifiedAt: item.ModTime().UTC()}
		if !valid {
			entry.Name = "[非 UTF-8 或不支持的文件名]"
			entry.Path = ""
		}
		result.Entries = append(result.Entries, entry)
	}
	sort.SliceStable(result.Entries, func(first, second int) bool {
		if result.Entries[first].Directory != result.Entries[second].Directory {
			return result.Entries[first].Directory
		}
		return strings.ToLower(result.Entries[first].Name) < strings.ToLower(result.Entries[second].Name)
	})
	return result, nil
}

func (service *Service) List(ctx context.Context, owner, terminalID, directory string) (Listing, error) {
	return service.ListWithOptions(ctx, owner, terminalID, directory, false)
}

func (service *Service) ListWithOptions(ctx context.Context, owner, terminalID, directory string, canonicalHint bool) (Listing, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if directory == "" {
		directory = "."
	}
	if err := ValidatePath(directory); err != nil {
		return Listing{}, err
	}
	skipRealPath := canonicalHint && isCanonicalAbsolutePath(directory)
	var listing Listing
	err := service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		result, err := readDirectoryListing(ctx, remote, directory, skipRealPath)
		if err != nil {
			return err
		}
		listing = result
		return nil
	})
	if err != nil {
		return Listing{}, FileError(err)
	}
	return listing, nil
}

func normalizeUniquePaths(paths []string, limit int) ([]string, error) {
	if len(paths) == 0 {
		return nil, fault.New(400, "invalid_paths", "路径列表不能为空。")
	}
	if len(paths) > limit {
		return nil, fault.New(400, "too_many_paths", fmt.Sprintf("单次请求最多支持 %d 个目录。", limit))
	}
	seen := make(map[string]struct{}, len(paths))
	unique := make([]string, 0, len(paths))
	for _, raw := range paths {
		if err := ValidatePath(raw); err != nil {
			return nil, err
		}
		if _, dup := seen[raw]; dup {
			continue
		}
		seen[raw] = struct{}{}
		unique = append(unique, raw)
	}
	return unique, nil
}

func (service *Service) BatchList(ctx context.Context, owner, terminalID string, paths []string) (BatchListResult, error) {
	unique, err := normalizeUniquePaths(paths, batchListMaxPaths)
	if err != nil {
		return BatchListResult{}, err
	}
	for _, dir := range unique {
		if !isCanonicalAbsolutePath(dir) {
			return BatchListResult{}, fault.New(400, "invalid_path", "批量目录读取仅支持规范绝对路径。")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var result BatchListResult
	err = service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		type itemResult struct {
			listing Listing
			ok      bool
			errMsg  string
			fatal   error
		}
		outcomes := make([]itemResult, len(unique))
		sem := make(chan struct{}, batchListConcurrency)
		var wg sync.WaitGroup
		var fatalOnce sync.Once
		var fatalErr error
		batchCtx, cancelBatch := context.WithCancel(ctx)
		defer cancelBatch()

	dispatchBatch:
		for index, targetPath := range unique {
			if batchCtx.Err() != nil {
				break dispatchBatch
			}
			select {
			case sem <- struct{}{}:
			case <-batchCtx.Done():
				break dispatchBatch
			}
			wg.Add(1)
			go func(idx int, dir string) {
				defer wg.Done()
				defer func() { <-sem }()
				if batchCtx.Err() != nil {
					return
				}
				dirCtx, cancelDir := context.WithTimeout(batchCtx, batchListPerDirTimeout)
				defer cancelDir()

				skipRealPath := isCanonicalAbsolutePath(dir)
				listing, listErr := readDirectoryListing(dirCtx, remote, dir, skipRealPath)
				if listErr == nil {
					outcomes[idx] = itemResult{listing: listing, ok: true}
					return
				}
				if batchCtx.Err() != nil {
					return
				}
				if errors.Is(listErr, context.DeadlineExceeded) || errors.Is(dirCtx.Err(), context.DeadlineExceeded) {
					outcomes[idx] = itemResult{errMsg: "目录读取超时"}
					return
				}
				if isTransportHealthy(listErr) {
					outcomes[idx] = itemResult{errMsg: listErr.Error()}
					return
				}
				fatalOnce.Do(func() {
					fatalErr = listErr
					cancelBatch()
				})
			}(index, targetPath)
		}
		wg.Wait()
		if fatalErr != nil {
			return fatalErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		listings := make([]Listing, 0, len(unique))
		var errMap map[string]string
		for idx, outcome := range outcomes {
			if outcome.ok {
				listings = append(listings, outcome.listing)
			} else if outcome.errMsg != "" {
				if errMap == nil {
					errMap = make(map[string]string)
				}
				errMap[unique[idx]] = outcome.errMsg
			}
		}
		result = BatchListResult{Listings: listings, Errors: errMap}
		return nil
	})
	if err != nil {
		return BatchListResult{}, FileError(err)
	}
	return result, nil
}

func (service *Service) StatDirs(ctx context.Context, owner, terminalID string, paths []string) (StatDirsResult, error) {
	unique, err := normalizeUniquePaths(paths, statDirsMaxPaths)
	if err != nil {
		return StatDirsResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var result StatDirsResult
	err = service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		stats := make(map[string]DirStat, len(unique))
		var mu sync.Mutex
		sem := make(chan struct{}, statDirsConcurrency)
		var wg sync.WaitGroup
		var fatalOnce sync.Once
		var fatalErr error
		batchCtx, cancelBatch := context.WithCancel(ctx)
		defer cancelBatch()

	dispatchStat:
		for _, targetPath := range unique {
			if batchCtx.Err() != nil {
				break dispatchStat
			}
			select {
			case sem <- struct{}{}:
			case <-batchCtx.Done():
				break dispatchStat
			}
			wg.Add(1)
			go func(dir string) {
				defer wg.Done()
				defer func() { <-sem }()
				if batchCtx.Err() != nil {
					return
				}
				info, statErr := remote.Stat(dir)
				if statErr == nil {
					var entry DirStat
					if info.IsDir() {
						mod := info.ModTime().UTC()
						entry = DirStat{Exists: true, ModifiedAt: &mod}
					}
					mu.Lock()
					stats[dir] = entry
					mu.Unlock()
					return
				}
				if batchCtx.Err() != nil {
					return
				}
				if errors.Is(statErr, fs.ErrNotExist) {
					mu.Lock()
					stats[dir] = DirStat{Exists: false}
					mu.Unlock()
					return
				}
				if errors.Is(statErr, fs.ErrPermission) {
					// Omit stat on permission denied so readable directories on
					// STAT-restricted SFTP servers are not falsely treated as deleted.
					return
				}
				fatalOnce.Do(func() {
					fatalErr = FileError(statErr)
					cancelBatch()
				})
			}(targetPath)
		}
		wg.Wait()
		if fatalErr != nil {
			return fatalErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		result = StatDirsResult{Stats: stats}
		return nil
	})
	if err != nil {
		return StatDirsResult{}, FileError(err)
	}
	return result, nil
}

func (service *Service) Mutate(ctx context.Context, owner, terminalID string, mutation Mutation) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := ValidatePath(mutation.Path); err != nil {
		return err
	}
	if mutation.Operation == "mkdir" || mutation.Operation == "touch" || mutation.Operation == "rename" {
		if err := ValidateName(mutation.Name); err != nil {
			return err
		}
	}
	var mode fs.FileMode
	if mutation.Operation == "chmod" {
		parsed, err := ParseMode(mutation.Mode)
		if err != nil {
			return err
		}
		mode = parsed
	}
	return service.withControl(ctx, owner, terminalID, false, func(remote Remote) error {
		var err error
		switch mutation.Operation {
		case "mkdir":
			err = remote.Mkdir(path.Join(mutation.Path, mutation.Name))
		case "touch":
			if !realDirectory(remote, mutation.Path) {
				return fault.New(409, "path_conflict", "目标父目录不是普通目录，无法创建文件。")
			}
			target := path.Join(mutation.Path, mutation.Name)
			if _, statError := remote.Lstat(target); statError == nil {
				return fault.New(409, "file_exists", "同名目标已经存在，不会覆盖。")
			} else if !errors.Is(statError, fs.ErrNotExist) {
				return FileError(statError)
			}
			tempPath := path.Join(mutation.Path, ".sshwb-touch-"+ident.New())
			writer, createErr := remote.Create(tempPath)
			if createErr != nil {
				return FileError(createErr)
			}
			closed := false
			committed := false
			defer func() {
				if !closed {
					closed = true
					_ = writer.Close()
				}
				if !committed {
					_ = remote.Remove(tempPath)
				}
			}()
			closed = true
			if closeErr := writer.Close(); closeErr != nil {
				return FileError(closeErr)
			}
			if !realDirectory(remote, mutation.Path) {
				return fault.New(409, "path_conflict", "目标父目录在创建过程中发生变化，已停止。")
			}
			if _, statError := remote.Lstat(target); statError == nil {
				return fault.New(409, "file_exists", "同名目标已经存在，不会覆盖。")
			} else if !errors.Is(statError, fs.ErrNotExist) {
				return FileError(statError)
			}
			if renameErr := remote.Rename(tempPath, target); renameErr != nil {
				if errors.Is(renameErr, fs.ErrExist) {
					return fault.New(409, "file_exists", "同名目标已经存在，不会覆盖。")
				}
				if _, statError := remote.Lstat(target); statError == nil {
					return fault.New(409, "file_exists", "同名目标已经存在，不会覆盖。")
				}
				return FileError(renameErr)
			}
			committed = true
			return nil
		case "rename":
			target := path.Join(path.Dir(mutation.Path), mutation.Name)
			if _, statError := remote.Lstat(target); statError == nil {
				return fault.New(409, "file_exists", "同名目标已经存在，不会覆盖。")
			} else if !errors.Is(statError, fs.ErrNotExist) {
				return FileError(statError)
			}
			err = remote.Rename(mutation.Path, target)
		case "chmod":
			info, statError := remote.Lstat(mutation.Path)
			if statError != nil {
				return FileError(statError)
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				return fault.New(400, "symlink_unsupported", "不修改符号链接的权限。")
			}
			err = remote.Chmod(mutation.Path, mode)
		case "delete":
			if protected(mutation.Path) {
				return fault.New(400, "protected_path", "不能删除根目录或当前目录。")
			}
			switch {
			case mutation.Directory && mutation.Recursive:
				err = removeTree(ctx, remote, mutation.Path, mutation.Expected)
			case mutation.Directory:
				err = remote.RemoveDirectory(mutation.Path)
			default:
				err = remote.Remove(mutation.Path)
			}
		default:
			return fault.New(400, "invalid_file_operation", "不支持此文件操作。")
		}
		return FileError(err)
	})
}

func realDirectory(remote Remote, directory string) bool {
	info, err := remote.Lstat(directory)
	return err == nil && info.IsDir() && info.Mode()&fs.ModeSymlink == 0
}

func protected(filename string) bool {
	cleaned := path.Clean(filename)
	return cleaned == "/" || cleaned == "." || cleaned == ".."
}

type treeEntry struct {
	path      string
	directory bool
	info      fs.FileInfo
	relative  string
}

// walkFilter selects whether special files (FIFOs, sockets, devices) join the
// walkTree inventory.
type walkFilter bool

const (
	// walkAllEntries keeps special files so Inspect and recursive delete
	// confirm and unlink every entry in the tree.
	walkAllEntries walkFilter = true
	// walkArchiveEntries drops special files: Archive never packs them, so
	// they must not count toward its entry limit or inventory at all.
	walkArchiveEntries walkFilter = false
)

// walkTree inventories directories, symlinks and non-directory entries without
// following symlinks. With walkAllEntries, special files (FIFOs, sockets,
// devices) stay in the inventory so Inspect and recursive delete account for
// and unlink them; only regular files contribute Bytes. With
// walkArchiveEntries, special files are skipped entirely before the entry
// limit is checked, so a directory full of FIFOs cannot make Archive fail with
// tree_too_large. It fails rather than truncating, so callers never act on a
// partial picture.
func walkTree(ctx context.Context, remote Remote, root string, usage *Usage, filter walkFilter) ([]treeEntry, error) {
	info, err := remote.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return nil, fault.New(400, "not_directory", "目标不是目录。")
	}
	var entries []treeEntry
	var visit func(directory, relative string, depth int) error
	visit = func(directory, relative string, depth int) error {
		if depth > TreeDepthLimit {
			return fault.New(413, "tree_too_deep", "目录层级超过 32 层，请使用终端处理。")
		}
		items, err := remote.ReadDir(ctx, directory)
		if err != nil {
			return err
		}
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			mode := item.Mode()
			isSpecial := mode&fs.ModeSymlink == 0 && !item.IsDir() && !mode.IsRegular()
			if isSpecial && filter == walkArchiveEntries {
				continue
			}
			if len(entries) >= TreeEntryLimit {
				return fault.New(413, "tree_too_large", "目录超过 10,000 项，请使用终端处理。")
			}
			name := item.Name()
			if !utf8.ValidString(name) || strings.ContainsAny(name, "\x00/\\") || name == "." || name == ".." {
				usage.Unsupported++
				return fault.New(415, "unsupported_path_encoding", "目录中包含非 UTF-8 或不支持的文件名，已停止，未做任何修改。")
			}
			child := path.Join(directory, name)
			childRelative := path.Join(relative, name)
			switch {
			case mode&fs.ModeSymlink != 0:
				usage.Symlinks++
				entries = append(entries, treeEntry{path: child, info: item, relative: childRelative})
			case item.IsDir():
				usage.Directories++
				if err := visit(child, childRelative, depth+1); err != nil {
					return err
				}
				entries = append(entries, treeEntry{path: child, directory: true, info: item, relative: childRelative})
			default:
				usage.Files++
				if mode.IsRegular() {
					usage.Bytes += item.Size()
				}
				entries = append(entries, treeEntry{path: child, info: item, relative: childRelative})
			}
		}
		return nil
	}
	return entries, visit(root, "", 1)
}

func (service *Service) Inspect(ctx context.Context, owner, terminalID, directory string) (Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := ValidatePath(directory); err != nil {
		return Usage{}, err
	}
	var usage Usage
	err := service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		next := Usage{Path: directory}
		if _, err := walkTree(ctx, remote, directory, &next, walkAllEntries); err != nil {
			return FileError(err)
		}
		usage = next
		return nil
	})
	return usage, err
}

// removeTree deletes children before parents and removes symlinks
// themselves, never their targets. The user confirmed a specific entry count;
// if the tree changed since then nothing is deleted.
func removeTree(ctx context.Context, remote Remote, root string, expected int) error {
	var usage Usage
	entries, err := walkTree(ctx, remote, root, &usage, walkAllEntries)
	if err != nil {
		return err
	}
	if len(entries) != expected {
		return fault.New(409, "tree_changed", "目录内容在确认后发生了变化，未删除任何内容。请重新确认。")
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		// SFTP has no *at calls; re-checking the parent right before each
		// removal narrows the window in which a swapped-in symlink could
		// redirect the delete elsewhere.
		if !realDirectory(remote, path.Dir(entry.path)) {
			return fault.New(409, "tree_changed", "删除过程中目录结构发生变化（出现符号链接或被移除），已停止。部分内容可能已删除，请刷新后检查。")
		}
		if entry.directory {
			err = remote.RemoveDirectory(entry.path)
		} else {
			err = remote.Remove(entry.path)
		}
		if err != nil {
			return fault.New(502, "partial_delete", "删除中途失败，部分内容可能已被删除。请刷新后检查。")
		}
	}
	return remote.RemoveDirectory(root)
}

func (service *Service) ReadDocument(ctx context.Context, owner, terminalID, filename string) (Document, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ValidatePath(filename); err != nil {
		return Document{}, err
	}
	var document Document
	err := service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		doc, _, err := readDocument(remote, filename)
		if err != nil {
			return err
		}
		document = doc
		return nil
	})
	return document, err
}

func readDocument(remote Remote, filename string) (Document, fs.FileInfo, error) {
	info, err := remote.Lstat(filename)
	if err != nil {
		return Document{}, nil, FileError(err)
	}
	if !info.Mode().IsRegular() || info.Size() > EditorLimit {
		return Document{}, nil, textdoc.NotEditable()
	}
	reader, err := remote.Open(filename)
	if err != nil {
		return Document{}, nil, FileError(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, EditorLimit+1))
	if err != nil {
		return Document{}, nil, FileError(err)
	}
	document, err := textdoc.Decode(filename, data, info.ModTime(), info.Mode())
	return document, info, err
}

func (service *Service) SaveDocument(ctx context.Context, owner, terminalID string, document Document) (Document, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ValidatePath(document.Path); err != nil {
		return Document{}, err
	}
	if err := textdoc.ValidateContent(document.Content); err != nil {
		return Document{}, err
	}
	var saved Document
	err := service.withControl(ctx, owner, terminalID, false, func(remote Remote) error {
		current, info, err := readDocument(remote, document.Path)
		if err != nil {
			return err
		}
		if document.Version != current.Version {
			return textdoc.Conflict()
		}
		content, err := textdoc.EncodeWithLineEnding(current, document.Content, document.LineEnding)
		if err != nil {
			return err
		}
		// SFTP OPEN cannot set a mode, so a new file starts with the server's
		// default (often 0644) until chmod. Writing inside a fresh 0700 sibling
		// directory keeps other accounts from opening the content meanwhile; the
		// rename then moves it into place on the same filesystem.
		staging := path.Join(path.Dir(document.Path), ".sshwb-"+ident.New())
		if err := remote.Mkdir(staging); err != nil {
			return FileError(err)
		}
		defer remote.RemoveDirectory(staging)
		if err := remote.Chmod(staging, 0700); err != nil {
			return FileError(err)
		}
		if stagingInfo, err := remote.Lstat(staging); err != nil || !stagingInfo.IsDir() || stagingInfo.Mode()&fs.ModeSymlink != 0 {
			return fault.New(409, "staging_unsafe", "无法建立私有的临时目录，未保存。")
		}
		temporary := path.Join(staging, "content")
		writer, err := remote.Create(temporary)
		if err != nil {
			return FileError(err)
		}
		defer remote.Remove(temporary)
		_, writeError := writer.Write(content)
		closeError := writer.Close()
		if writeError != nil {
			return FileError(writeError)
		}
		if closeError != nil {
			return FileError(closeError)
		}
		if err := remote.PreserveAttributes(temporary, info); err != nil {
			return FileError(err)
		}
		latest, _, err := readDocument(remote, document.Path)
		if err != nil {
			return err
		}
		if latest.Version != current.Version {
			return textdoc.Conflict()
		}
		if err := remote.Replace(temporary, document.Path); err != nil {
			return fault.New(409, "atomic_replace_unavailable", "服务器不支持安全原子替换或拒绝写入，原文件未主动删除。请下载修改后处理。")
		}
		// Avoid a third full SFTP download: stat the replaced path and compute
		// the updated Document directly from the exact bytes we just committed.
		savedInfo, err := remote.Lstat(document.Path)
		if err != nil {
			return FileError(err)
		}
		next, err := textdoc.Decode(document.Path, content, savedInfo.ModTime(), savedInfo.Mode())
		if err != nil {
			return err
		}
		saved = next
		return nil
	})
	return saved, err
}

// Upload writes one file below directory. relative may contain "/" for
// folder uploads; intermediate directories are created but must be real
// directories, never symlinks. Existing files are never overwritten.
func (service *Service) Upload(ctx context.Context, owner, terminalID, directory, relative string, content io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := ValidatePath(directory); err != nil {
		return err
	}
	segments, err := ValidateRelative(relative)
	if err != nil {
		return err
	}
	releaseUpload, ok := tryAcquireSlot(service.uploadSlots)
	if !ok {
		return fault.New(429, "upload_limit", "最多同时上传两个文件，请等待已有任务结束。")
	}
	defer releaseUpload()
	remote, release, err := service.openDedicated(ctx, owner, terminalID)
	if err != nil {
		return err
	}
	defer release()
	parent := directory
	for _, segment := range segments[:len(segments)-1] {
		parent = path.Join(parent, segment)
		info, statError := remote.Lstat(parent)
		switch {
		case statError == nil && (!info.IsDir() || info.Mode()&fs.ModeSymlink != 0):
			return fault.New(409, "path_conflict", "上传路径中的 "+segment+" 不是普通目录，已停止。")
		case errors.Is(statError, fs.ErrNotExist):
			if err := remote.Mkdir(parent); err != nil {
				info, again := remote.Lstat(parent)
				if again != nil {
					return FileError(err)
				}
				if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
					return fault.New(409, "path_conflict", "上传路径中的 "+segment+" 不是普通目录，已停止。")
				}
			}
		case statError != nil:
			return FileError(statError)
		}
	}
	filename := path.Join(parent, segments[len(segments)-1])
	if !realDirectory(remote, parent) {
		return fault.New(409, "path_conflict", "上传目标目录在检查后发生了变化，已停止。")
	}
	if _, statError := remote.Lstat(filename); statError == nil {
		return fault.New(409, "file_exists", "同名文件已经存在，未覆盖。请重命名后上传。")
	} else if !errors.Is(statError, fs.ErrNotExist) {
		return FileError(statError)
	}
	// Stage into a unique hidden sibling file so a dropped transfer never
	// leaves a partial target file that would block retries with 409.
	partPath := path.Join(parent, ".sshwb-up-"+ident.New()+".part")
	writer, err := remote.Create(partPath)
	if err != nil {
		return FileError(err)
	}
	closed := false
	committed := false
	defer func() {
		if !closed {
			closed = true
			_ = writer.Close()
		}
		if !committed {
			rmErr := remote.Remove(partPath)
			if rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && ctx.Err() != nil {
				// openDedicated closes the upload connection when ctx expires or is
				// canceled, so fall back to a short-lived control call to avoid
				// leaving an orphan .part file behind.
				service.poolMu.Lock()
				serviceClosed := service.closed
				service.poolMu.Unlock()
				if !serviceClosed {
					cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cleanupCancel()
					_ = service.withControl(cleanupCtx, owner, terminalID, true, func(ctrl Remote) error {
						return ctrl.Remove(partPath)
					})
				}
			}
		}
	}()
	count, err := io.Copy(writer, io.LimitReader(content, UploadLimit+1))
	if err != nil {
		return FileError(err)
	}
	if count > UploadLimit {
		return fault.New(413, "upload_too_large", "单个文件不得超过 1 GiB。")
	}
	closed = true
	if err := writer.Close(); err != nil {
		return FileError(err)
	}
	// Re-check before renaming so a target file or symlink swapped in during
	// transfer fails with 409 instead of relying solely on server Rename errors.
	if !realDirectory(remote, parent) {
		return fault.New(409, "path_conflict", "上传目标目录在检查后发生了变化，已停止。")
	}
	if _, statError := remote.Lstat(filename); statError == nil {
		return fault.New(409, "file_exists", "同名文件已经存在，未覆盖。请重命名后上传。")
	} else if !errors.Is(statError, fs.ErrNotExist) {
		return FileError(statError)
	}
	if err := remote.Rename(partPath, filename); err != nil {
		// OpenSSH SFTP v3 returns SSH_FX_FAILURE rather than ErrExist when the
		// destination already exists, so inspect the target path before mapping.
		if errors.Is(err, fs.ErrExist) {
			return fault.New(409, "file_exists", "同名文件已经存在，未覆盖。请重命名后上传。")
		}
		if _, statError := remote.Lstat(filename); statError == nil {
			return fault.New(409, "file_exists", "同名文件已经存在，未覆盖。请重命名后上传。")
		}
		return FileError(err)
	}
	committed = true
	return nil
}

// ValidateRelative accepts a file name or a "/"-separated relative path from
// a folder upload; every segment must be a plain name.
func ValidateRelative(relative string) ([]string, error) {
	if relative == "" || len(relative) > 4096 || strings.HasPrefix(relative, "/") {
		return nil, fault.New(400, "invalid_filename", "文件名不能包含路径分隔符或相对路径。")
	}
	segments := strings.Split(relative, "/")
	if len(segments) > TreeDepthLimit {
		return nil, fault.New(413, "tree_too_deep", "目录层级超过 32 层。")
	}
	for _, segment := range segments {
		if err := ValidateName(segment); err != nil {
			return nil, err
		}
	}
	return segments, nil
}

func (service *Service) Download(ctx context.Context, owner, terminalID, filename string, destination io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := ValidatePath(filename); err != nil {
		return err
	}
	remote, release, err := service.open(ctx, owner, terminalID)
	if err != nil {
		return err
	}
	defer release()
	info, err := remote.Stat(filename)
	if err != nil {
		return FileError(err)
	}
	if !info.Mode().IsRegular() {
		return fault.New(400, "not_regular_file", "此版本只支持下载普通文件。")
	}
	reader, err := remote.Open(filename)
	if err != nil {
		return FileError(err)
	}
	defer reader.Close()
	var source io.Reader = reader
	if sized, ok := destination.(interface{ SetSize(int64) }); ok && info.Size() > 0 {
		sized.SetSize(info.Size())
		// Cap streaming bytes to the declared Content-Length so an actively
		// growing file never triggers net/http ErrContentLength mid-download,
		// while 0-byte virtual files (/proc/*) remain chunked.
		source = io.LimitReader(reader, info.Size())
	}
	_, err = io.Copy(destination, source)
	return FileError(err)
}

// Archive streams a directory as a zip file. Symlinks and special files are
// skipped (never followed or opened, and excluded from the archive inventory);
// limits are checked on a complete inventory before any bytes are written, so
// an oversized tree fails with a normal error response.
func (service *Service) Archive(ctx context.Context, owner, terminalID, directory string, begin func(string) io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	if err := ValidatePath(directory); err != nil {
		return err
	}
	if protected(directory) {
		return fault.New(400, "protected_path", "不能打包根目录或当前目录。")
	}
	remote, release, err := service.open(ctx, owner, terminalID)
	if err != nil {
		return err
	}
	defer release()
	var usage Usage
	entries, err := walkTree(ctx, remote, directory, &usage, walkArchiveEntries)
	if err != nil {
		return FileError(err)
	}
	if usage.Bytes > ArchiveLimit {
		return fault.New(413, "archive_too_large", "目录总大小超过 4 GiB，请使用终端打包。")
	}
	sort.SliceStable(entries, func(first, second int) bool { return entries[first].relative < entries[second].relative })
	base := path.Base(path.Clean(directory))
	archive := zip.NewWriter(begin(base + ".zip"))
	var streamed int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return FileError(err)
		}
		name := base + "/" + entry.relative
		switch {
		case entry.info.Mode()&fs.ModeSymlink != 0:
			continue
		case entry.directory:
			if _, err := archive.CreateHeader(&zip.FileHeader{Name: name + "/", Modified: entry.info.ModTime(), Method: zip.Store}); err != nil {
				return FileError(err)
			}
		case entry.info.Mode().IsRegular():
			// Re-check immediately before opening: a file replaced by a symlink
			// or special file after walkTree must be skipped, never followed.
			current, err := remote.Lstat(entry.path)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return FileError(err)
			}
			if current.Mode()&fs.ModeSymlink != 0 || !current.Mode().IsRegular() {
				continue
			}
			// Open the remote file before emitting its zip header so a file
			// removed between walkTree and archival does not corrupt the stream.
			reader, err := remote.Open(entry.path)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return FileError(err)
			}
			remaining := ArchiveLimit - streamed
			if remaining < 0 {
				_ = reader.Close()
				return fault.New(413, "archive_too_large", "目录总大小超过 4 GiB，请使用终端打包。")
			}
			header := &zip.FileHeader{Name: name, Modified: entry.info.ModTime(), Method: zip.Deflate}
			header.SetMode(entry.info.Mode().Perm())
			writer, err := archive.CreateHeader(header)
			if err != nil {
				_ = reader.Close()
				return FileError(err)
			}
			copied, err := io.Copy(writer, io.LimitReader(reader, remaining+1))
			_ = reader.Close()
			if err != nil {
				return FileError(err)
			}
			streamed += copied
			if streamed > ArchiveLimit {
				return fault.New(413, "archive_too_large", "目录总大小超过 4 GiB，请使用终端打包。")
			}
		default:
			continue
		}
	}
	return FileError(archive.Close())
}

func ValidatePath(filename string) error {
	if filename == "" || len(filename) > 4096 || !utf8.ValidString(filename) || strings.ContainsRune(filename, '\x00') {
		return fault.New(400, "invalid_path", "远端路径无效。")
	}
	return nil
}

func ValidateName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 255 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\x00") {
		return fault.New(400, "invalid_filename", "文件名不能包含路径分隔符或相对路径。")
	}
	return nil
}

func FileError(err error) error {
	if err == nil {
		return nil
	}
	var known *fault.Error
	if errors.As(err, &known) {
		return known
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fault.New(404, "file_not_found", "远端文件或目录不存在。")
	}
	if errors.Is(err, fs.ErrExist) {
		return fault.New(409, "file_exists", "同名文件已经存在，未覆盖。请重命名后上传。")
	}
	if errors.Is(err, fs.ErrPermission) {
		return fault.New(403, "file_permission_denied", "远端账户没有执行此操作的权限。")
	}
	if errors.Is(err, context.Canceled) {
		return fault.New(408, "operation_cancelled", "文件操作已取消。")
	}
	return fault.New(502, "sftp_operation_failed", "SFTP 操作失败，请检查连接、远端权限及目录是否为空。")
}

func ParseMode(value string) (fs.FileMode, error) {
	mode, err := strconv.ParseUint(value, 8, 12)
	if err != nil || mode > 0777 {
		return 0, fault.New(400, "invalid_mode", "权限须为 000–777 的八进制值。")
	}
	return fs.FileMode(mode), nil
}
