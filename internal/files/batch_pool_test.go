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
	readDirDelay  time.Duration
	permDenied    map[string]bool
	slowDirs      map[string]time.Duration
	modTimes      map[string]time.Time
}

func (r *countingRemote) RealPath(directory string) (string, error) {
	r.realPathCalls.Add(1)
	return r.mockRemote.RealPath(directory)
}

func (r *countingRemote) ReadDir(ctx context.Context, directory string) ([]fs.FileInfo, error) {
	r.readDirCalls.Add(1)
	if r.failNext.Swap(false) {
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
	if r.failNext.Swap(false) {
		return nil, io.EOF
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

type controlCapableConnector struct {
	controlOpens atomic.Int32
	fullOpens    atomic.Int32
	dialDelay    time.Duration
	factory      func() *countingRemote
}

func (c *controlCapableConnector) OpenFiles(ctx context.Context, _ connections.Target) (Remote, error) {
	c.fullOpens.Add(1)
	if c.dialDelay > 0 {
		select {
		case <-time.After(c.dialDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.factory(), nil
}

func (c *controlCapableConnector) OpenControlFiles(ctx context.Context, _ connections.Target) (Remote, error) {
	c.controlOpens.Add(1)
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
	connector := &controlCapableConnector{
		dialDelay: 25 * time.Millisecond,
		factory: func() *countingRemote {
			return &countingRemote{
				mockRemote: mockRemote{
					dirItems: map[string][]fs.FileInfo{
						"/workspace":     {fakeFileInfo{name: "src", mode: fs.ModeDir | 0755}},
						"/workspace/src": {fakeFileInfo{name: "main.go", size: 42, mode: 0644}},
					},
				},
				readDirDelay: 15 * time.Millisecond,
			}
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

	if got := connector.controlOpens.Load(); got != 1 {
		test.Fatalf("expected 1 singleflight control open for %d concurrent calls, got %d", workers, got)
	}
	if got := connector.fullOpens.Load(); got != 0 {
		test.Fatalf("expected 0 dedicated OpenFiles calls for control ops, got %d", got)
	}
}

func TestListWithOptionsCanonicalSkipsRealPath(test *testing.T) {
	var created *countingRemote
	connector := &controlCapableConnector{
		factory: func() *countingRemote {
			created = &countingRemote{
				mockRemote: mockRemote{
					dirItems: map[string][]fs.FileInfo{
						"/workspace":     {fakeFileInfo{name: "a.txt", size: 1, mode: 0644}},
						"/workspace/src": {fakeFileInfo{name: "b.txt", size: 2, mode: 0644}},
					},
				},
			}
			return created
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	// Canonical absolute path skips RealPath.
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

	// Non-canonical path (relative or uncleaned) still invokes RealPath.
	if _, err := service.ListWithOptions(context.Background(), "owner", "term-1", ".", true); err != nil {
		test.Fatal(err)
	}
	if got := created.realPathCalls.Load(); got != 1 {
		test.Fatalf("expected 1 RealPath call for relative path, got %d", got)
	}
}

func TestBatchListConcurrentlyListsAndIsolatesPerDirErrors(test *testing.T) {
	var created *countingRemote
	connector := &controlCapableConnector{
		factory: func() *countingRemote {
			created = &countingRemote{
				mockRemote: mockRemote{
					dirItems: map[string][]fs.FileInfo{
						"/workspace/a": {fakeFileInfo{name: "one.go", size: 10, mode: 0644}},
						"/workspace/b": {fakeFileInfo{name: "two.go", size: 20, mode: 0644}},
					},
				},
				permDenied: map[string]bool{
					"/workspace/secret": true,
				},
			}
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
		"/workspace/b",
		"/workspace/a", // duplicate should be deduplicated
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
	if len(res.Errors) != 2 || res.Errors["/workspace/secret"] == "" || res.Errors["/workspace/missing"] == "" {
		test.Fatalf("expected per-dir errors for secret and missing, got %+v", res.Errors)
	}
	if got := created.realPathCalls.Load(); got != 0 {
		test.Fatalf("expected BatchList to skip RealPath for canonical paths, got %d", got)
	}
	if got := connector.controlOpens.Load(); got != 1 {
		test.Fatalf("expected 1 shared control connection, got %d", got)
	}

	// Rejects empty or oversized requests.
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

func TestStatDirsReturnsModTimesHandlesMissingAndRetriesTransportDrop(test *testing.T) {
	t1 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	var remotes []*countingRemote
	connector := &controlCapableConnector{
		factory: func() *countingRemote {
			r := &countingRemote{
				mockRemote: mockRemote{
					openFiles: map[string][]byte{
						"/workspace/file.txt": []byte("hello"),
					},
				},
				modTimes: map[string]time.Time{
					"/workspace":     t1,
					"/workspace/src": t2,
				},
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

	// Transport drop on pooled connection retries automatically on a fresh client.
	remotes[0].failNext.Store(true)
	res2, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/workspace"})
	if err != nil {
		test.Fatalf("expected StatDirs to retry after transport drop: %v", err)
	}
	if !res2.Stats["/workspace"].Exists {
		test.Fatalf("expected /workspace exists after retry, got %+v", res2.Stats["/workspace"])
	}
	if got := connector.controlOpens.Load(); got != 2 {
		test.Fatalf("expected 2 opens after transport drop retry, got %d", got)
	}
	if !remotes[0].closed.Load() {
		test.Fatal("expected dropped remote to be closed")
	}

	// Error on invalid path.
	if _, err := service.StatDirs(context.Background(), "owner", "term-1", []string{"/bad\x00path"}); err == nil {
		test.Fatal("expected validation error for NUL byte path")
	} else if errors.Is(err, context.Canceled) {
		test.Fatalf("unexpected error type: %v", err)
	}
}
