package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
)

type countingRemote struct {
	mockRemote
	realPathCalls atomic.Int32
	readDirCalls  atomic.Int32
	statCalls     atomic.Int32
	mkdirCalls    atomic.Int32
	failAll       atomic.Bool
	readDirDelay  time.Duration
	statDelay     time.Duration
	mkdirDelay    time.Duration
	permDenied    map[string]bool
	slowDirs      map[string]time.Duration
	modTimes      map[string]time.Time
	blockStat     chan struct{}
	readDirBarrier *sync.WaitGroup
	readDirRelease chan struct{}
	mkdirStart     chan struct{}
	closeCh        chan struct{}
	closeOnce     sync.Once
}

func newCountingRemote() *countingRemote {
	return &countingRemote{closeCh: make(chan struct{})}
}

func (r *countingRemote) Close() error {
	r.closeOnce.Do(func() {
		if r.closeCh != nil {
			close(r.closeCh)
		}
	})
	return r.mockRemote.Close()
}

func (r *countingRemote) Mkdir(directory string) error {
	r.mkdirCalls.Add(1)
	if r.mkdirStart != nil {
		select {
		case r.mkdirStart <- struct{}{}:
		default:
		}
	}
	if r.mkdirDelay > 0 {
		select {
		case <-time.After(r.mkdirDelay):
		case <-r.closeCh:
			return io.EOF
		}
	}
	if r.closed.Load() {
		return io.EOF
	}
	return r.mockRemote.Mkdir(directory)
}

func (r *countingRemote) RealPath(directory string) (string, error) {
	r.realPathCalls.Add(1)
	return r.mockRemote.RealPath(directory)
}

func (r *countingRemote) ReadDir(ctx context.Context, directory string) ([]fs.FileInfo, error) {
	r.readDirCalls.Add(1)
	if r.readDirBarrier != nil {
		r.readDirBarrier.Done()
		select {
		case <-r.readDirRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.failAll.Load() || r.failNext.Swap(false) {
		return nil, io.EOF
	}
	if delay := r.slowDirs[directory]; delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.readDirDelay > 0 {
		select {
		case <-time.After(r.readDirDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.permDenied[directory] {
		return nil, fs.ErrPermission
	}
	items, ok := r.dirItems[directory]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return items, nil
}

type timedFileInfo struct {
	fakeFileInfo
	modTime time.Time
}

func (t timedFileInfo) ModTime() time.Time { return t.modTime }

func (r *countingRemote) Stat(filename string) (fs.FileInfo, error) {
	r.statCalls.Add(1)
	if r.failAll.Load() || r.failNext.Swap(false) {
		return nil, io.EOF
	}
	if r.statDelay > 0 {
		select {
		case <-time.After(r.statDelay):
		case <-r.closeCh:
			return nil, io.EOF
		}
	}
	if r.blockStat != nil {
		select {
		case <-r.blockStat:
		case <-r.closeCh:
			return nil, io.EOF
		}
	}
	if r.permDenied[filename] {
		return nil, fs.ErrPermission
	}
	if mod, ok := r.modTimes[filename]; ok {
		return timedFileInfo{
			fakeFileInfo: fakeFileInfo{name: filename, mode: fs.ModeDir | 0755},
			modTime:      mod,
		}, nil
	}
	return r.mockRemote.Stat(filename)
}

type gatedConnector struct {
	opens     atomic.Int32
	dialDelay time.Duration
	dialGate  chan struct{}
	dialStart chan struct{}
	factory   func() *countingRemote
}

func (c *gatedConnector) OpenFiles(ctx context.Context, _ connections.Target) (Remote, error) {
	c.opens.Add(1)
	if c.dialStart != nil {
		select {
		case c.dialStart <- struct{}{}:
		default:
		}
	}
	if c.dialGate != nil {
		select {
		case <-c.dialGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if c.dialDelay > 0 {
		select {
		case <-time.After(c.dialDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.factory(), nil
}

func TestSharedControlPoolMultiplexesAndSingleflightsConcurrentCalls(test *testing.T) {
	connector := &gatedConnector{
		dialDelay: 25 * time.Millisecond,
		factory: func() *countingRemote {
			r := newCountingRemote()
			r.dirItems = map[string][]fs.FileInfo{
				"/workspace":     {fakeFileInfo{name: "src", mode: fs.ModeDir | 0755}},
				"/workspace/src": {fakeFileInfo{name: "main.go", size: 42, mode: 0644}},
			}
			r.readDirDelay = 15 * time.Millisecond
			return r
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dir := "/workspace"
			if idx%2 == 1 {
				dir = "/workspace/src"
			}
			_, err := service.ListWithOptions(context.Background(), "owner", "term-1", dir, true)
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		test.Fatalf("concurrent ListWithOptions failed: %v", err)
	}

	if got := connector.opens.Load(); got != 1 {
		test.Fatalf("expected 1 singleflight control open for %d concurrent calls, got %d", workers, got)
	}
}

func TestListWithOptionsCanonicalSkipsRealPath(test *testing.T) {
	var created *countingRemote
	connector := &gatedConnector{
		factory: func() *countingRemote {
			created = newCountingRemote()
			created.dirItems = map[string][]fs.FileInfo{
				"/workspace":     {fakeFileInfo{name: "a.txt", size: 1, mode: 0644}},
				"/workspace/src": {fakeFileInfo{name: "b.txt", size: 2, mode: 0644}},
			}
			return created
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	listing, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace/src", true)
	if err != nil {
		test.Fatal(err)
	}
	if listing.Path != "/workspace/src" || len(listing.Entries) != 1 {
		test.Fatalf("unexpected listing: %+v", listing)
	}
	if got := created.realPathCalls.Load(); got != 0 {
		test.Fatalf("expected 0 RealPath calls for canonical path, got %d", got)
	}

	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", ".", true); err != nil {
		test.Fatal(err)
	}
	if got := created.realPathCalls.Load(); got != 1 {
		test.Fatalf("expected 1 RealPath call for relative path, got %d", got)
	}
}

func TestBatchListConcurrentlyListsAndIsolatesPerDirErrorsAndTimeouts(test *testing.T) {
	var created *countingRemote
	connector := &gatedConnector{
		factory: func() *countingRemote {
			created = newCountingRemote()
			created.dirItems = map[string][]fs.FileInfo{
				"/workspace/a":    {fakeFileInfo{name: "one.go", size: 10, mode: 0644}},
				"/workspace/b":    {fakeFileInfo{name: "two.go", size: 20, mode: 0644}},
				"/workspace/slow": {fakeFileInfo{name: "late.go", size: 30, mode: 0644}},
			}
			created.permDenied = map[string]bool{"/workspace/secret": true}
			created.slowDirs = map[string]time.Duration{"/workspace/slow": batchListPerDirTimeout + 500*time.Millisecond}
			return created
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	res, err := service.BatchList(context.Background(), "owner", "term-1", []string{
		"/workspace/a",
		"/workspace/secret",
		"/workspace/missing",
		"/workspace/slow",
		"/workspace/b",
		"/workspace/a",
	})
	if err != nil {
		test.Fatalf("BatchList failed: %v", err)
	}
	if len(res.Listings) != 2 {
		test.Fatalf("expected 2 listings, got %d: %+v", len(res.Listings), res.Listings)
	}
	if res.Listings[0].Path != "/workspace/a" || res.Listings[1].Path != "/workspace/b" {
		test.Fatalf("listings out of order: %+v", res.Listings)
	}
	if res.Errors["/workspace/secret"] == "" || res.Errors["/workspace/missing"] == "" || res.Errors["/workspace/slow"] == "" {
		test.Fatalf("expected per-dir errors for secret, missing, and slow timeout, got %+v", res.Errors)
	}
	if got := created.realPathCalls.Load(); got != 0 {
		test.Fatalf("expected BatchList to skip RealPath for canonical paths, got %d", got)
	}
	if got := connector.opens.Load(); got != 1 {
		test.Fatalf("expected 1 shared control connection (no eviction on per-dir timeout), got %d", got)
	}
	if created.closed.Load() {
		test.Fatal("healthy shared control connection should not be closed on per-dir timeout")
	}

	if _, err := service.BatchList(context.Background(), "owner", "term-1", nil); err == nil {
		test.Fatal("expected error for empty paths")
	}
	tooMany := make([]string, batchListMaxPaths+1)
	for i := range tooMany {
		tooMany[i] = "/dir"
	}
	if _, err := service.BatchList(context.Background(), "owner", "term-1", tooMany); err == nil {
		test.Fatal("expected error for >max paths")
	}
}

func TestBatchListAndStatDirsCancelWhenWorkersFullDoesNotDeadlock(test *testing.T) {
	var created *countingRemote
	connector := &gatedConnector{
		factory: func() *countingRemote {
			created = newCountingRemote()
			created.dirItems = map[string][]fs.FileInfo{}
			for _, p := range []string{"/d1", "/d2", "/d3", "/d4", "/d5", "/d6", "/d7", "/d8"} {
				created.dirItems[p] = []fs.FileInfo{}
			}
			created.readDirDelay = 80 * time.Millisecond
			return created
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Cancel BatchList while all 4 worker slots are full (8 paths > 4 concurrency).
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := service.BatchList(ctx, "owner", "term-1", []string{"/d1", "/d2", "/d3", "/d4", "/d5", "/d6", "/d7", "/d8"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			test.Fatal("expected canceled/deadline error from BatchList")
		}
	case <-time.After(2 * time.Second):
		test.Fatal("BatchList deadlocked on cancellation with full worker pool")
	}
	if len(service.controlSlots) != 0 {
		test.Fatalf("controlSlots leaked: %d", len(service.controlSlots))
	}

	// Cancel StatDirs while all 6 worker slots are blocked (8 paths > 6 concurrency).
	created2 := newCountingRemote()
	created2.blockStat = make(chan struct{})
	connector2 := &gatedConnector{factory: func() *countingRemote { return created2 }}
	service2 := New(connector2, targets)
	defer service2.Close()

	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		_, err := service2.StatDirs(ctx2, "owner", "term-2", []string{"/d1", "/d2", "/d3", "/d4", "/d5", "/d6", "/d7", "/d8"})
		done2 <- err
	}()
	select {
	case err := <-done2:
		if err == nil {
			test.Fatal("expected timeout error from hung StatDirs")
		}
	case <-time.After(2 * time.Second):
		test.Fatal("StatDirs hung or deadlocked when remote Stat stalled")
	}
	if !created2.closed.Load() {
		test.Fatal("expected hung StatDirs remote to be evicted and closed on deadline")
	}
	if len(service2.controlSlots) != 0 {
		test.Fatalf("controlSlots leaked after hung StatDirs: %d", len(service2.controlSlots))
	}
}

func TestFirstCallerCancelDuringDialDoesNotExecuteMutation(test *testing.T) {
	dialGate := make(chan struct{})
	dialStart := make(chan struct{}, 1)
	remote := newCountingRemote()
	connector := &gatedConnector{
		dialGate:  dialGate,
		dialStart: dialStart,
		factory:   func() *countingRemote { return remote },
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- service.Mutate(ctx, "owner", "term-1", Mutation{Operation: "mkdir", Path: "/workspace", Name: "sub"})
	}()

	<-dialStart
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			test.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(1 * time.Second):
		test.Fatal("first caller did not exit promptly on cancel during dial")
	}

	close(dialGate)
	time.Sleep(30 * time.Millisecond)
	if got := remote.mkdirCalls.Load(); got != 0 {
		test.Fatalf("expected 0 Mkdir calls after canceled request, got %d", got)
	}
}

func TestEvictTerminalDuringInflightDialPreventsStaleDelivery(test *testing.T) {
	dialGate := make(chan struct{})
	dialStart := make(chan struct{}, 1)
	remote := newCountingRemote()
	connector := &gatedConnector{
		dialGate:  dialGate,
		dialStart: dialStart,
		factory:   func() *countingRemote { return remote },
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	errCh := make(chan error, 1)
	go func() {
		errCh <- service.Mutate(context.Background(), "owner", "term-1", Mutation{Operation: "mkdir", Path: "/workspace", Name: "sub"})
	}()

	<-dialStart
	targets.alive.Store(false)
	service.EvictTerminal("term-1")
	close(dialGate)

	select {
	case err := <-errCh:
		if err == nil {
			test.Fatal("expected Mutate to fail after EvictTerminal")
		}
	case <-time.After(1 * time.Second):
		test.Fatal("Mutate hung after EvictTerminal during dial")
	}
	if got := remote.mkdirCalls.Load(); got != 0 {
		test.Fatalf("expected 0 Mkdir calls after EvictTerminal, got %d", got)
	}
}

func TestConcurrentTransportDropCoalescesSingleRedial(test *testing.T) {
	var dialCount atomic.Int32
	var firstRemote *countingRemote
	var mu sync.Mutex

	connector := &gatedConnector{
		factory: func() *countingRemote {
			n := dialCount.Add(1)
			r := newCountingRemote()
			r.dirItems = map[string][]fs.FileInfo{
				"/workspace": {fakeFileInfo{name: "ok.txt", size: 1, mode: 0644}},
			}
			if n == 1 {
				mu.Lock()
				firstRemote = r
				mu.Unlock()
			}
			return r
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Warm up shared connection #1.
	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace", true); err != nil {
		test.Fatal(err)
	}
	if got := connector.opens.Load(); got != 1 {
		test.Fatalf("expected 1 initial open, got %d", got)
	}

	// Simulate simultaneous EOF across all 6 callers after all 6 have borrowed remote #1.
	const callers = 6
	var barrier sync.WaitGroup
	barrier.Add(callers)
	release := make(chan struct{})
	firstRemote.readDirBarrier = &barrier
	firstRemote.readDirRelease = release
	firstRemote.failAll.Store(true)
	connector.dialDelay = 30 * time.Millisecond

	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace", true)
			if err != nil {
				errs <- err
			}
		}()
	}
	barrier.Wait()
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		test.Fatalf("concurrent retry failed: %v", err)
	}
	if got := connector.opens.Load(); got != 2 {
		test.Fatalf("expected single coalesced redial (total 2 opens), got %d", got)
	}
}

func TestTwoConsecutiveTransportDropsReturnErrorInsteadOfNil(test *testing.T) {
	connector := &gatedConnector{
		factory: func() *countingRemote {
			r := newCountingRemote()
			r.failAll.Store(true)
			return r
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace", true); err == nil {
		test.Fatal("expected error when both attempts fail with EOF on ListWithOptions")
	}
	if _, err := service.BatchList(context.Background(), "owner", "term-1", []string{"/workspace"}); err == nil {
		test.Fatal("expected error when both attempts fail with EOF on BatchList")
	}
	if _, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/workspace"}); err == nil {
		test.Fatal("expected error when both attempts fail with EOF on StatDirs")
	}
}

func TestCancelStatDoesNotKillConcurrentMutateOnSharedControl(test *testing.T) {
	remote := newCountingRemote()
	remote.statDelay = 420 * time.Millisecond
	remote.mkdirDelay = 320 * time.Millisecond
	remote.modTimes = map[string]time.Time{"/workspace": time.Now().UTC()}
	connector := &gatedConnector{factory: func() *countingRemote { return remote }}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Warm up shared connection.
	if _, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/workspace"}); err != nil {
		test.Fatal(err)
	}

	statCtx, cancelStat := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	var mutateErr error
	go func() {
		defer wg.Done()
		_, _ = service.StatDirs(statCtx, "owner", "term-1", []string{"/workspace"})
	}()
	go func() {
		defer wg.Done()
		mutateErr = service.Mutate(context.Background(), "owner", "term-1", Mutation{Operation: "mkdir", Path: "/workspace", Name: "keep"})
	}()

	time.Sleep(30 * time.Millisecond)
	cancelStat()
	wg.Wait()

	if mutateErr != nil {
		test.Fatalf("canceling StatDirs broke concurrent Mutate: %v", mutateErr)
	}
}

func TestRetiredEntryClosesStuckStatOnceSiblingMutateCompletes(test *testing.T) {
	remote := newCountingRemote()
	remote.blockStat = make(chan struct{})
	remote.mkdirDelay = 320 * time.Millisecond
	remote.modTimes = map[string]time.Time{"/workspace": time.Now().UTC()}
	connector := &gatedConnector{factory: func() *countingRemote { return remote }}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Warm up shared connection before blocking Stat.
	close(remote.blockStat)
	if _, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/workspace"}); err != nil {
		test.Fatal(err)
	}
	remote.blockStat = make(chan struct{})

	statCtx, cancelStat := context.WithCancel(context.Background())
	statDone := make(chan error, 1)
	mutateDone := make(chan error, 1)
	go func() {
		_, err := service.StatDirs(statCtx, "owner", "term-1", []string{"/workspace"})
		statDone <- err
	}()
	go func() {
		mutateDone <- service.Mutate(context.Background(), "owner", "term-1", Mutation{Operation: "mkdir", Path: "/workspace", Name: "safe"})
	}()

	time.Sleep(25 * time.Millisecond)
	cancelStat()

	select {
	case err := <-mutateDone:
		if err != nil {
			test.Fatalf("sibling Mutate should succeed while canceled Stat is retiring: %v", err)
		}
	case <-time.After(2 * time.Second):
		test.Fatal("sibling Mutate hung")
	}

	// Once Mutate finishes, the retired entry must immediately close and unblock the stuck Stat.
	select {
	case err := <-statDone:
		if err == nil {
			test.Fatal("expected canceled StatDirs to return error")
		}
	case <-time.After(2 * time.Second):
		test.Fatal("stuck StatDirs was not unclosed after last healthy borrower finished")
	}
	if !remote.closed.Load() {
		test.Fatal("expected retired remote to be closed")
	}
	if len(service.controlSlots) != 0 {
		test.Fatalf("controlSlots leaked: %d", len(service.controlSlots))
	}
}

func TestStatDirsOmitsPermissionDeniedWithoutReportingDeleted(test *testing.T) {
	t1 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	connector := &gatedConnector{
		factory: func() *countingRemote {
			r := newCountingRemote()
			r.modTimes = map[string]time.Time{"/workspace": t1}
			r.permDenied = map[string]bool{"/workspace/readable-no-stat": true}
			return r
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	res, err := service.StatDirs(context.Background(), "owner", "term-1", []string{
		"/workspace",
		"/workspace/readable-no-stat",
		"/workspace/truly-missing",
	})
	if err != nil {
		test.Fatal(err)
	}
	if !res.Stats["/workspace"].Exists {
		test.Fatalf("expected /workspace exists=true, got %+v", res.Stats["/workspace"])
	}
	if _, present := res.Stats["/workspace/readable-no-stat"]; present {
		test.Fatalf("expected permission-denied stat to be omitted, got %+v", res.Stats["/workspace/readable-no-stat"])
	}
	if stat, present := res.Stats["/workspace/truly-missing"]; !present || stat.Exists {
		test.Fatalf("expected missing dir exists=false, got %+v (present=%v)", stat, present)
	}
}

func TestEvictedEntryWithHealthySiblingRegisteredInRetiredAndClosedOnEvictTerminal(test *testing.T) {
	remote := newCountingRemote()
	remote.dirItems = map[string][]fs.FileInfo{"/workspace": {}}
	remote.mkdirDelay = 300 * time.Millisecond
	remote.mkdirStart = make(chan struct{}, 1)
	connector := &gatedConnector{factory: func() *countingRemote { return remote }}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Warm up shared connection.
	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace", true); err != nil {
		test.Fatal(err)
	}

	// Start a slow Mutate on the shared connection and wait deterministically until Mkdir has entered.
	mutateDone := make(chan error, 1)
	go func() {
		mutateDone <- service.Mutate(context.Background(), "owner", "term-1", Mutation{Operation: "mkdir", Path: "/workspace", Name: "slow"})
	}()
	<-remote.mkdirStart

	// Sibling call returns an unhealthy transport error -> releaseSharedControl(false, false)
	// removes entry from controls while Mutate is still active; entry must be tracked in retired.
	_ = service.withControl(context.Background(), "owner", "term-1", false, func(_ Remote) error {
		return io.EOF
	})

	service.poolMu.Lock()
	retiredCount := len(service.retired)
	service.poolMu.Unlock()
	if retiredCount != 1 {
		test.Fatalf("expected evicted entry with active sibling to be tracked in retired (1), got %d", retiredCount)
	}

	// EvictTerminal must find and close the retired entry immediately.
	service.EvictTerminal("term-1")
	if !remote.closed.Load() {
		test.Fatal("expected EvictTerminal to close retired entry while sibling borrower was active")
	}
	select {
	case err := <-mutateDone:
		if err == nil {
			test.Fatal("expected Mutate to abort after EvictTerminal closed retired remote")
		}
	case <-time.After(1 * time.Second):
		test.Fatal("Mutate did not exit after EvictTerminal closed retired remote")
	}
}

func TestBatchListRejectsRelativePathsAndCleanWrappedCancelPreservesPool(test *testing.T) {
	remote := newCountingRemote()
	remote.dirItems = map[string][]fs.FileInfo{"/workspace": {}}
	connector := &gatedConnector{factory: func() *countingRemote { return remote }}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	if _, err := service.BatchList(context.Background(), "owner", "term-1", []string{"."}); err == nil {
		test.Fatal("expected BatchList to reject relative path '.'")
	}

	// Simulate Peek/Inspect wrapping context.Canceled via FileError (408 operation_cancelled).
	ctx, cancel := context.WithCancel(context.Background())
	err := service.withControl(ctx, "owner", "term-1", true, func(_ Remote) error {
		cancel()
		return FileError(context.Canceled)
	})
	if err == nil {
		test.Fatal("expected canceled error")
	}
	if remote.closed.Load() {
		test.Fatal("expected clean 408 operation_cancelled to keep shared control connection open")
	}

	// Evicting many historical terminals leaves zero unbounded state behind.
	for i := 0; i < 100; i++ {
		service.EvictTerminal("closed-term-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String())
	}
	service.poolMu.Lock()
	cLen, dLen := len(service.controls), len(service.dialing)
	service.poolMu.Unlock()
	if cLen > 1 || dLen != 0 {
		test.Fatalf("unexpected pool state after evictions: controls=%d dialing=%d", cLen, dLen)
	}
}

func TestClientCancelReadDirKeepsSharedControlAlive(test *testing.T) {
	remote := newCountingRemote()
	remote.dirItems = map[string][]fs.FileInfo{
		"/workspace/a": {},
		"/workspace/b": {},
	}
	remote.readDirDelay = 80 * time.Millisecond
	connector := &gatedConnector{factory: func() *countingRemote { return remote }}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	if _, err := service.BatchList(ctx, "owner", "term-1", []string{"/workspace/a", "/workspace/b"}); err == nil {
		test.Fatal("expected cancel error")
	}
	if remote.closed.Load() {
		test.Fatal("expected shared control connection to remain open after clean client cancel")
	}

	// Next call reuses the same connection without redialing.
	remote.readDirDelay = 0
	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", "/workspace/a", true); err != nil {
		test.Fatal(err)
	}
	if got := connector.opens.Load(); got != 1 {
		test.Fatalf("expected 1 total open after clean cancel reuse, got %d", got)
	}
}

func TestStatDirsReturnsModTimesHandlesMissingAndRetriesTransportDrop(test *testing.T) {
	t1 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	var remotes []*countingRemote
	connector := &gatedConnector{
		factory: func() *countingRemote {
			r := newCountingRemote()
			r.openFiles = map[string][]byte{"/workspace/file.txt": []byte("hello")}
			r.modTimes = map[string]time.Time{
				"/workspace":     t1,
				"/workspace/src": t2,
			}
			remotes = append(remotes, r)
			return r
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	res, err := service.StatDirs(context.Background(), "owner", "term-1", []string{
		"/workspace",
		"/workspace/src",
		"/workspace/missing",
		"/workspace/file.txt",
	})
	if err != nil {
		test.Fatalf("StatDirs failed: %v", err)
	}
	if !res.Stats["/workspace"].Exists || res.Stats["/workspace"].ModifiedAt == nil || !res.Stats["/workspace"].ModifiedAt.Equal(t1) {
		test.Fatalf("unexpected /workspace stat: %+v", res.Stats["/workspace"])
	}
	if !res.Stats["/workspace/src"].Exists || res.Stats["/workspace/src"].ModifiedAt == nil || !res.Stats["/workspace/src"].ModifiedAt.Equal(t2) {
		test.Fatalf("unexpected /workspace/src stat: %+v", res.Stats["/workspace/src"])
	}
	if res.Stats["/workspace/missing"].Exists {
		test.Fatalf("expected missing dir exists=false, got %+v", res.Stats["/workspace/missing"])
	}
	if res.Stats["/workspace/file.txt"].Exists {
		test.Fatalf("expected non-dir file exists=false, got %+v", res.Stats["/workspace/file.txt"])
	}

	remotes[0].failNext.Store(true)
	res2, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/workspace"})
	if err != nil {
		test.Fatalf("expected StatDirs to retry after transport drop: %v", err)
	}
	if !res2.Stats["/workspace"].Exists {
		test.Fatalf("expected /workspace exists after retry, got %+v", res2.Stats["/workspace"])
	}
	if got := connector.opens.Load(); got != 2 {
		test.Fatalf("expected 2 opens after transport drop retry, got %d", got)
	}
	if !remotes[0].closed.Load() {
		test.Fatal("expected dropped remote to be closed")
	}

	if _, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/bad\x00path"}); err == nil {
		test.Fatal("expected validation error for NUL byte path")
	}
}
