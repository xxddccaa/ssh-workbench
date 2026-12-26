package files

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
)

func TestUploadNamesCannotEscapeDirectory(test *testing.T) {
	for _, name := range []string{"", ".", "..", "../secret", "/tmp/file", `C:\file`, "nested/file", "nul\x00file"} {
		if ValidateName(name) == nil {
			test.Errorf("accepted unsafe filename %q", name)
		}
	}
	for _, name := range []string{"中文文件.txt", "has spaces.md", "quote'\".txt", "-n"} {
		if err := ValidateName(name); err != nil {
			test.Errorf("rejected safe name %q: %v", name, err)
		}
	}
}

func TestPathValidationRejectsInvalidUTF8(test *testing.T) {
	for _, filename := range []string{"", "/nul\x00", string([]byte{255})} {
		if ValidatePath(filename) == nil {
			test.Errorf("accepted invalid path %q", filename)
		}
	}
	if err := ValidatePath("/home/中文/a b.txt"); err != nil {
		test.Fatal(err)
	}
}

type fakeFileInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

type mockRemote struct {
	closed    atomic.Bool
	failNext  atomic.Bool
	openFiles map[string][]byte
	dirItems  map[string][]fs.FileInfo
}

func (m *mockRemote) ReadDir(_ context.Context, directory string) ([]fs.FileInfo, error) {
	if m.failNext.Swap(false) {
		return nil, io.EOF
	}
	return m.dirItems[directory], nil
}
func (m *mockRemote) RealPath(directory string) (string, error) {
	if m.failNext.Swap(false) {
		return "", io.EOF
	}
	if directory == "." {
		return "/workspace", nil
	}
	return directory, nil
}
func (m *mockRemote) Stat(filename string) (fs.FileInfo, error) { return m.Lstat(filename) }
func (m *mockRemote) Lstat(filename string) (fs.FileInfo, error) {
	if _, ok := m.dirItems[filename]; ok {
		return fakeFileInfo{name: filename, mode: fs.ModeDir | 0755}, nil
	}
	if data, ok := m.openFiles[filename]; ok {
		return fakeFileInfo{name: filename, size: int64(len(data)), mode: 0644}, nil
	}
	return nil, fs.ErrNotExist
}
func (m *mockRemote) Open(filename string) (io.ReadCloser, error) {
	data, ok := m.openFiles[filename]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (m *mockRemote) Create(string) (io.WriteCloser, error)        { return nil, errors.New("unused") }
func (m *mockRemote) Rename(string, string) error                  { return nil }
func (m *mockRemote) Replace(string, string) error                 { return nil }
func (m *mockRemote) Remove(string) error                          { return nil }
func (m *mockRemote) RemoveDirectory(string) error                 { return nil }
func (m *mockRemote) Mkdir(string) error                           { return nil }
func (m *mockRemote) Chmod(string, fs.FileMode) error              { return nil }
func (m *mockRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (m *mockRemote) Close() error                                 { m.closed.Store(true); return nil }

type mockConnector struct {
	opens   atomic.Int32
	factory func() *mockRemote
}

func (c *mockConnector) OpenFiles(context.Context, connections.Target) (Remote, error) {
	c.opens.Add(1)
	return c.factory(), nil
}

type mockTargetSource struct {
	alive atomic.Bool
}

func (t *mockTargetSource) Target(owner, _ string) (connections.Target, error) {
	if !t.alive.Load() {
		return connections.Target{}, fs.ErrNotExist
	}
	return connections.Target{Owner: owner, Host: hosts.Profile{ID: "h1", Name: "h1"}}, nil
}

func TestControlPoolReusesConnectionRetriesDropAndEvicts(test *testing.T) {
	var remotes []*mockRemote
	connector := &mockConnector{
		factory: func() *mockRemote {
			r := &mockRemote{
				dirItems: map[string][]fs.FileInfo{
					"/workspace": {fakeFileInfo{name: "a.txt", size: 5, mode: 0644}},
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

	ctx := context.Background()
	if _, err := service.List(ctx, "owner", "term-1", "."); err != nil {
		test.Fatal(err)
	}
	if _, err := service.List(ctx, "owner", "term-1", "."); err != nil {
		test.Fatal(err)
	}
	if got := connector.opens.Load(); got != 1 {
		test.Fatalf("expected pooled SFTP connection reuse (1 open), got %d", got)
	}

	// Simulate an idle-dropped SFTP connection: List should evict it and retry seamlessly.
	remotes[0].failNext.Store(true)
	if _, err := service.List(ctx, "owner", "term-1", "."); err != nil {
		test.Fatalf("expected automatic retry on dropped pooled SFTP: %v", err)
	}
	if got := connector.opens.Load(); got != 2 {
		test.Fatalf("expected 2 total opens after reconnect retry, got %d", got)
	}
	if !remotes[0].closed.Load() {
		test.Fatal("dropped remote was not closed")
	}

	// EvictTerminal closes the cached remote immediately.
	service.EvictTerminal("term-1")
	if !remotes[1].closed.Load() {
		test.Fatal("EvictTerminal did not close cached remote")
	}
}

func TestArchiveSkipsVanishedFileWithoutCorruptingZip(test *testing.T) {
	connector := &mockConnector{
		factory: func() *mockRemote {
			return &mockRemote{
				dirItems: map[string][]fs.FileInfo{
					"/workspace/dir": {
						fakeFileInfo{name: "keep.txt", size: 5, mode: 0644},
						fakeFileInfo{name: "vanished.txt", size: 10, mode: 0644},
					},
				},
				openFiles: map[string][]byte{
					"/workspace/dir/keep.txt": []byte("hello"),
					// vanished.txt intentionally absent from openFiles -> Open returns fs.ErrNotExist
				},
			}
		},
	}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := New(connector, targets)
	defer service.Close()

	var zipped bytes.Buffer
	err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
		return &zipped
	})
	if err != nil {
		test.Fatalf("Archive failed on vanished file: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil {
		test.Fatalf("zip is corrupted: %v", err)
	}
	if len(reader.File) != 1 || reader.File[0].Name != "dir/keep.txt" {
		test.Fatalf("unexpected zip entries: %+v", reader.File)
	}
}

type archiveErrorRemote struct {
	dirItems   map[string][]fs.FileInfo
	openFiles  map[string][]byte
	openErrs   map[string]error
	openReader func(name string, data []byte) io.ReadCloser
	onReadDir  func(directory string)
}

func (m *archiveErrorRemote) ReadDir(_ context.Context, directory string) ([]fs.FileInfo, error) {
	if m.onReadDir != nil {
		m.onReadDir(directory)
	}
	return m.dirItems[directory], nil
}
func (m *archiveErrorRemote) RealPath(directory string) (string, error) { return directory, nil }
func (m *archiveErrorRemote) Stat(filename string) (fs.FileInfo, error) { return m.Lstat(filename) }
func (m *archiveErrorRemote) Lstat(filename string) (fs.FileInfo, error) {
	if _, ok := m.dirItems[filename]; ok {
		return fakeFileInfo{name: path.Base(filename), mode: fs.ModeDir | 0755}, nil
	}
	if data, ok := m.openFiles[filename]; ok {
		return fakeFileInfo{name: path.Base(filename), size: int64(len(data)), mode: 0644}, nil
	}
	if _, ok := m.openErrs[filename]; ok {
		return fakeFileInfo{name: path.Base(filename), size: 5, mode: 0644}, nil
	}
	return nil, fs.ErrNotExist
}
func (m *archiveErrorRemote) Open(filename string) (io.ReadCloser, error) {
	if err, ok := m.openErrs[filename]; ok {
		return nil, err
	}
	data, ok := m.openFiles[filename]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if m.openReader != nil {
		return m.openReader(filename, data), nil
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (m *archiveErrorRemote) Create(string) (io.WriteCloser, error)        { return nil, errors.New("unused") }
func (m *archiveErrorRemote) Rename(string, string) error                  { return nil }
func (m *archiveErrorRemote) Replace(string, string) error                 { return nil }
func (m *archiveErrorRemote) Remove(string) error                          { return nil }
func (m *archiveErrorRemote) RemoveDirectory(string) error                 { return nil }
func (m *archiveErrorRemote) Mkdir(string) error                           { return nil }
func (m *archiveErrorRemote) Chmod(string, fs.FileMode) error              { return nil }
func (m *archiveErrorRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (m *archiveErrorRemote) Close() error                                 { return nil }

type toggleFailWriter struct {
	fail atomic.Bool
	err  error
	buf  bytes.Buffer
}

func (w *toggleFailWriter) Write(p []byte) (int, error) {
	if w.fail.Load() {
		return 0, w.err
	}
	return w.buf.Write(p)
}

type onCloseReadCloser struct {
	io.Reader
	onClose func()
}

func (r *onCloseReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

func TestArchiveMapsErrorsThroughFileError(test *testing.T) {
	newService := func(remote Remote) *Service {
		targets := &mockTargetSource{}
		targets.alive.Store(true)
		return New(uploadConnector{remote: remote}, targets)
	}

	test.Run("first file open permission denied", func(test *testing.T) {
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "secret.txt", size: 5, mode: 0600}},
			},
			openErrs: map[string]error{
				"/workspace/dir/secret.txt": fs.ErrPermission,
			},
		}
		service := newService(remote)
		defer service.Close()

		var out bytes.Buffer
		err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return &out
		})
		assertFault(test, err, 403, "file_permission_denied")
	})

	test.Run("context canceled during walkTree", func(test *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "a.txt", size: 3, mode: 0644}},
			},
			openFiles: map[string][]byte{"/workspace/dir/a.txt": []byte("abc")},
			onReadDir: func(string) { cancel() },
		}
		service := newService(remote)
		defer service.Close()

		var out bytes.Buffer
		err := service.Archive(ctx, "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return &out
		})
		assertFault(test, err, 408, "operation_cancelled")
	})

	test.Run("context canceled during archive loop", func(test *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "a.txt", size: 3, mode: 0644}},
			},
			openFiles: map[string][]byte{"/workspace/dir/a.txt": []byte("abc")},
		}
		service := newService(remote)
		defer service.Close()

		var out bytes.Buffer
		err := service.Archive(ctx, "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			cancel()
			return &out
		})
		assertFault(test, err, 408, "operation_cancelled")
	})

	test.Run("io.Copy error", func(test *testing.T) {
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "a.txt", size: 6, mode: 0644}},
			},
			openFiles: map[string][]byte{"/workspace/dir/a.txt": []byte("abcdef")},
			openReader: func(string, []byte) io.ReadCloser {
				return io.NopCloser(&failingReader{prefix: []byte("ab"), err: io.ErrUnexpectedEOF})
			},
		}
		service := newService(remote)
		defer service.Close()

		var out bytes.Buffer
		err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return &out
		})
		assertFault(test, err, 502, "sftp_operation_failed")
	})

	test.Run("directory CreateHeader error", func(test *testing.T) {
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir":     {fakeFileInfo{name: "sub", mode: fs.ModeDir | 0755}},
				"/workspace/dir/sub": {},
			},
		}
		service := newService(remote)
		defer service.Close()

		w := &toggleFailWriter{err: errors.New("broken pipe")}
		w.fail.Store(true)
		err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return w
		})
		assertFault(test, err, 502, "sftp_operation_failed")
	})

	test.Run("file CreateHeader error", func(test *testing.T) {
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "a.txt", size: 3, mode: 0644}},
			},
			openFiles: map[string][]byte{"/workspace/dir/a.txt": []byte("abc")},
		}
		service := newService(remote)
		defer service.Close()

		w := &toggleFailWriter{err: errors.New("broken pipe")}
		w.fail.Store(true)
		err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return w
		})
		assertFault(test, err, 502, "sftp_operation_failed")
	})

	test.Run("archive Close error", func(test *testing.T) {
		w := &toggleFailWriter{err: errors.New("central dir write failed")}
		remote := &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {fakeFileInfo{name: "a.txt", size: 3, mode: 0644}},
			},
			openFiles: map[string][]byte{"/workspace/dir/a.txt": []byte("abc")},
			openReader: func(_ string, data []byte) io.ReadCloser {
				return &onCloseReadCloser{
					Reader:  bytes.NewReader(data),
					onClose: func() { w.fail.Store(true) },
				}
			},
		}
		service := newService(remote)
		defer service.Close()

		err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer {
			return w
		})
		assertFault(test, err, 502, "sftp_operation_failed")
	})
}

type uploadConnector struct {
	remote Remote
}

func (c uploadConnector) OpenFiles(context.Context, connections.Target) (Remote, error) {
	return c.remote, nil
}

type uploadWriter struct {
	remote    *uploadMockRemote
	name      string
	buf       bytes.Buffer
	discard   bool
	closeErr  error
	onClose   func()
	closeCnt  int
	committed bool
}

func (w *uploadWriter) Write(p []byte) (int, error) {
	if w.discard {
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (w *uploadWriter) Close() error {
	w.closeCnt++
	w.remote.mu.Lock()
	w.remote.events = append(w.remote.events, "close:"+w.name)
	if !w.discard && !w.committed {
		w.remote.files[w.name] = append([]byte(nil), w.buf.Bytes()...)
		w.committed = true
	}
	w.remote.mu.Unlock()
	if w.onClose != nil {
		w.onClose()
	}
	return w.closeErr
}

type uploadMockRemote struct {
	mu           sync.Mutex
	entries      map[string]fs.FileInfo
	files        map[string][]byte
	created      []string
	removed      []string
	renames      [][2]string
	events       []string
	writers      []*uploadWriter
	discardWrite bool
	closeErr     error
	removeErr    error
	onClose      func(*uploadMockRemote)
	onMkdir      func(*uploadMockRemote, string) error
	onRename     func(*uploadMockRemote, string, string) error
}

func newUploadMockRemote(dirs ...string) *uploadMockRemote {
	entries := make(map[string]fs.FileInfo, len(dirs))
	for _, dir := range dirs {
		entries[dir] = fakeFileInfo{name: path.Base(dir), mode: fs.ModeDir | 0755}
	}
	return &uploadMockRemote{
		entries: entries,
		files:   make(map[string][]byte),
	}
}

func (m *uploadMockRemote) ReadDir(context.Context, string) ([]fs.FileInfo, error) {
	return nil, nil
}
func (m *uploadMockRemote) RealPath(dir string) (string, error) { return dir, nil }
func (m *uploadMockRemote) Stat(name string) (fs.FileInfo, error) {
	return m.Lstat(name)
}
func (m *uploadMockRemote) Lstat(name string) (fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.entries[name]; ok {
		return info, nil
	}
	if data, ok := m.files[name]; ok {
		return fakeFileInfo{name: path.Base(name), size: int64(len(data)), mode: 0644}, nil
	}
	return nil, fs.ErrNotExist
}
func (m *uploadMockRemote) Open(name string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (m *uploadMockRemote) Create(name string) (io.WriteCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.files[name]; exists {
		return nil, fs.ErrExist
	}
	if _, exists := m.entries[name]; exists {
		return nil, fs.ErrExist
	}
	m.files[name] = nil
	m.created = append(m.created, name)
	m.events = append(m.events, "create:"+name)
	var onClose func()
	if m.onClose != nil {
		hook := m.onClose
		onClose = func() { hook(m) }
	}
	w := &uploadWriter{
		remote:   m,
		name:     name,
		discard:  m.discardWrite,
		closeErr: m.closeErr,
		onClose:  onClose,
	}
	m.writers = append(m.writers, w)
	return w, nil
}
func (m *uploadMockRemote) Rename(src, dst string) error {
	if m.onRename != nil {
		if err := m.onRename(m, src, dst); err != nil {
			m.mu.Lock()
			m.events = append(m.events, "rename_err:"+src+"->"+dst)
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[src]
	if !ok {
		return fs.ErrNotExist
	}
	if _, exists := m.files[dst]; exists {
		return fs.ErrExist
	}
	if _, exists := m.entries[dst]; exists {
		return fs.ErrExist
	}
	delete(m.files, src)
	m.files[dst] = data
	m.renames = append(m.renames, [2]string{src, dst})
	m.events = append(m.events, "rename:"+src+"->"+dst)
	return nil
}
func (m *uploadMockRemote) Replace(string, string) error {
	return errors.New("replace must not be used for upload")
}
func (m *uploadMockRemote) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, name)
	m.events = append(m.events, "remove:"+name)
	if m.removeErr != nil {
		return m.removeErr
	}
	if _, ok := m.files[name]; !ok {
		return fs.ErrNotExist
	}
	delete(m.files, name)
	return nil
}
func (m *uploadMockRemote) RemoveDirectory(string) error { return nil }
func (m *uploadMockRemote) Mkdir(dir string) error {
	if m.onMkdir != nil {
		return m.onMkdir(m, dir)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.entries[dir]; exists {
		return fs.ErrExist
	}
	m.entries[dir] = fakeFileInfo{name: path.Base(dir), mode: fs.ModeDir | 0755}
	return nil
}
func (m *uploadMockRemote) Chmod(string, fs.FileMode) error              { return nil }
func (m *uploadMockRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (m *uploadMockRemote) Close() error                                 { return nil }

func newUploadTestService(remote Remote) *Service {
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	return New(uploadConnector{remote: remote}, targets)
}

func assertFault(test *testing.T, err error, wantStatus int, wantCode string) {
	test.Helper()
	var problem *fault.Error
	if !errors.As(err, &problem) {
		test.Fatalf("expected *fault.Error (%d %s), got %T: %v", wantStatus, wantCode, err, err)
	}
	if problem.Status != wantStatus || problem.Code != wantCode {
		test.Fatalf("expected fault (%d %s), got (%d %s): %s", wantStatus, wantCode, problem.Status, problem.Code, problem.Message)
	}
}

type failingReader struct {
	prefix []byte
	sent   bool
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 {
			r.sent = true
		}
		return n, nil
	}
	return 0, r.err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	return len(p), nil
}

func TestUploadUsesAtomicPartFileAndSingleClose(test *testing.T) {
	remote := newUploadMockRemote("/workspace")
	service := newUploadTestService(remote)
	defer service.Close()

	payload := []byte("atomic upload payload")
	err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "nested/hello.txt", bytes.NewReader(payload))
	if err != nil {
		test.Fatalf("Upload failed: %v", err)
	}
	if len(remote.created) != 1 {
		test.Fatalf("expected 1 Create call, got %v", remote.created)
	}
	partPath := remote.created[0]
	if path.Dir(partPath) != "/workspace/nested" {
		test.Fatalf("expected part file in target parent dir, got %q", partPath)
	}
	base := path.Base(partPath)
	if !strings.HasPrefix(base, ".sshwb-up-") || !strings.HasSuffix(base, ".part") {
		test.Fatalf("unexpected part filename %q", base)
	}
	if remote.writers[0].closeCnt != 1 {
		test.Fatalf("expected writer.Close called once, got %d", remote.writers[0].closeCnt)
	}
	target := "/workspace/nested/hello.txt"
	if len(remote.renames) != 1 || remote.renames[0] != [2]string{partPath, target} {
		test.Fatalf("unexpected renames: %v", remote.renames)
	}
	if len(remote.removed) != 0 {
		test.Fatalf("expected no Remove calls on committed upload, got %v", remote.removed)
	}
	if _, ok := remote.files[partPath]; ok {
		test.Fatalf("part file %q leaked after commit", partPath)
	}
	if !bytes.Equal(remote.files[target], payload) {
		test.Fatalf("target content mismatch: got %q, want %q", remote.files[target], payload)
	}
	wantEvents := []string{"create:" + partPath, "close:" + partPath, "rename:" + partPath + "->" + target}
	if strings.Join(remote.events, "|") != strings.Join(wantEvents, "|") {
		test.Fatalf("unexpected event order: got %v, want %v", remote.events, wantEvents)
	}
}

func TestUploadCleansPartOnMidStreamErrorAndAllowsRetryAfterFailedCleanup(test *testing.T) {
	test.Run("read error", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "report.bin", &failingReader{
			prefix: []byte("partial"),
			err:    io.ErrUnexpectedEOF,
		})
		assertFault(test, err, 502, "sftp_operation_failed")
		if remote.writers[0].closeCnt != 1 {
			test.Fatalf("expected writer.Close called once, got %d", remote.writers[0].closeCnt)
		}
		if len(remote.renames) != 0 {
			test.Fatalf("expected no rename on error, got %v", remote.renames)
		}
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("expected only part file removed (%v), got %v", remote.created, remote.removed)
		}
		if len(remote.files) != 0 {
			test.Fatalf("expected no files left behind, got %v", remote.files)
		}
	})

	test.Run("context canceled", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "canceled.bin", &failingReader{
			prefix: []byte("partial"),
			err:    context.Canceled,
		})
		assertFault(test, err, 408, "operation_cancelled")
		if remote.writers[0].closeCnt != 1 {
			test.Fatalf("expected writer.Close called once, got %d", remote.writers[0].closeCnt)
		}
		if len(remote.renames) != 0 || len(remote.files) != 0 {
			test.Fatalf("unexpected state after cancel: renames=%v files=%v", remote.renames, remote.files)
		}
	})

	test.Run("exceeds upload limit", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.discardWrite = true
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "huge.bin", zeroReader{})
		assertFault(test, err, 413, "upload_too_large")
		if remote.writers[0].closeCnt != 1 {
			test.Fatalf("expected writer.Close called once, got %d", remote.writers[0].closeCnt)
		}
		if len(remote.renames) != 0 || len(remote.files) != 0 {
			test.Fatalf("unexpected state after oversize upload: renames=%v files=%v", remote.renames, remote.files)
		}
	})

	test.Run("retry succeeds after disconnect leaves orphan part", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.removeErr = errors.New("connection lost")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "retry.txt", &failingReader{
			prefix: []byte("half"),
			err:    io.ErrUnexpectedEOF,
		})
		assertFault(test, err, 502, "sftp_operation_failed")
		if len(remote.created) != 1 || len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("unexpected cleanup attempt: created=%v removed=%v", remote.created, remote.removed)
		}
		orphanPart := remote.created[0]
		if _, leaked := remote.files[orphanPart]; !leaked {
			test.Fatalf("expected orphan part %q to remain after simulated cleanup failure", orphanPart)
		}
		if _, polluted := remote.files["/workspace/retry.txt"]; polluted {
			test.Fatal("target path must remain absent after failed upload")
		}

		remote.removeErr = nil
		full := []byte("complete retry payload")
		if err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "retry.txt", bytes.NewReader(full)); err != nil {
			test.Fatalf("retry upload failed: %v", err)
		}
		if len(remote.created) != 2 || remote.created[1] == orphanPart {
			test.Fatalf("expected retry to use a new unique part path, got %v", remote.created)
		}
		if !bytes.Equal(remote.files["/workspace/retry.txt"], full) {
			test.Fatalf("unexpected target content after retry: %q", remote.files["/workspace/retry.txt"])
		}
	})
}

type closeAwareUploadStore struct {
	mu          sync.Mutex
	entries     map[string]fs.FileInfo
	files       map[string][]byte
	created     []string
	removeCalls []struct {
		connID int
		path   string
		err    error
	}
}

type closeAwareUploadRemote struct {
	id        int
	store     *closeAwareUploadStore
	closed    atomic.Bool
	closedCh  chan struct{}
	closeOnce sync.Once
}

func (m *closeAwareUploadRemote) ReadDir(context.Context, string) ([]fs.FileInfo, error) {
	return nil, nil
}
func (m *closeAwareUploadRemote) RealPath(dir string) (string, error) { return dir, nil }
func (m *closeAwareUploadRemote) Stat(name string) (fs.FileInfo, error) {
	return m.Lstat(name)
}
func (m *closeAwareUploadRemote) Lstat(name string) (fs.FileInfo, error) {
	if m.closed.Load() {
		return nil, net.ErrClosed
	}
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	if info, ok := m.store.entries[name]; ok {
		return info, nil
	}
	if data, ok := m.store.files[name]; ok {
		return fakeFileInfo{name: path.Base(name), size: int64(len(data)), mode: 0644}, nil
	}
	return nil, fs.ErrNotExist
}
func (m *closeAwareUploadRemote) Open(string) (io.ReadCloser, error) {
	return nil, fs.ErrNotExist
}
func (m *closeAwareUploadRemote) Create(name string) (io.WriteCloser, error) {
	if m.closed.Load() {
		return nil, net.ErrClosed
	}
	m.store.mu.Lock()
	m.store.files[name] = nil
	m.store.created = append(m.store.created, name)
	m.store.mu.Unlock()
	return &closeAwareUploadWriter{remote: m, name: name}, nil
}
func (m *closeAwareUploadRemote) Rename(src, dst string) error {
	if m.closed.Load() {
		return net.ErrClosed
	}
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	data, ok := m.store.files[src]
	if !ok {
		return fs.ErrNotExist
	}
	delete(m.store.files, src)
	m.store.files[dst] = data
	return nil
}
func (m *closeAwareUploadRemote) Replace(string, string) error { return errors.New("unused") }
func (m *closeAwareUploadRemote) Remove(name string) error {
	var err error
	if m.closed.Load() {
		err = net.ErrClosed
	} else {
		m.store.mu.Lock()
		if _, ok := m.store.files[name]; !ok {
			err = fs.ErrNotExist
		} else {
			delete(m.store.files, name)
		}
		m.store.mu.Unlock()
	}
	m.store.mu.Lock()
	m.store.removeCalls = append(m.store.removeCalls, struct {
		connID int
		path   string
		err    error
	}{connID: m.id, path: name, err: err})
	m.store.mu.Unlock()
	return err
}
func (m *closeAwareUploadRemote) RemoveDirectory(string) error                 { return nil }
func (m *closeAwareUploadRemote) Mkdir(string) error                           { return nil }
func (m *closeAwareUploadRemote) Chmod(string, fs.FileMode) error              { return nil }
func (m *closeAwareUploadRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (m *closeAwareUploadRemote) Close() error {
	m.closeOnce.Do(func() {
		m.closed.Store(true)
		close(m.closedCh)
	})
	return nil
}

type closeAwareUploadWriter struct {
	remote *closeAwareUploadRemote
	name   string
	buf    bytes.Buffer
}

func (w *closeAwareUploadWriter) Write(p []byte) (int, error) {
	if w.remote.closed.Load() {
		return 0, net.ErrClosed
	}
	return w.buf.Write(p)
}

func (w *closeAwareUploadWriter) Close() error {
	if w.remote.closed.Load() {
		return net.ErrClosed
	}
	w.remote.store.mu.Lock()
	w.remote.store.files[w.name] = append([]byte(nil), w.buf.Bytes()...)
	w.remote.store.mu.Unlock()
	return nil
}

type closeAwareUploadConnector struct {
	opens   atomic.Int32
	store   *closeAwareUploadStore
	mu      sync.Mutex
	remotes []*closeAwareUploadRemote
}

func (c *closeAwareUploadConnector) OpenFiles(context.Context, connections.Target) (Remote, error) {
	id := int(c.opens.Add(1))
	r := &closeAwareUploadRemote{
		id:       id,
		store:    c.store,
		closedCh: make(chan struct{}),
	}
	c.mu.Lock()
	c.remotes = append(c.remotes, r)
	c.mu.Unlock()
	return r, nil
}

type callbackReader struct {
	fn func() error
}

func (r callbackReader) Read([]byte) (int, error) {
	return 0, r.fn()
}

func waitRemoteClosed(test *testing.T, r *closeAwareUploadRemote) {
	test.Helper()
	select {
	case <-r.closedCh:
	case <-time.After(2 * time.Second):
		test.Fatal("timed out waiting for dedicated remote to close after context cancel")
	}
}

func TestUploadCancelCleansOrphanPartViaControl(test *testing.T) {
	newStore := func() *closeAwareUploadStore {
		return &closeAwareUploadStore{
			entries: map[string]fs.FileInfo{
				"/workspace": fakeFileInfo{name: "workspace", mode: fs.ModeDir | 0755},
			},
			files: make(map[string][]byte),
		}
	}

	test.Run("removes orphan part via control connection after dedicated remote closes", func(test *testing.T) {
		store := newStore()
		connector := &closeAwareUploadConnector{store: store}
		targets := &mockTargetSource{}
		targets.alive.Store(true)
		service := New(connector, targets)
		defer service.Close()

		ctx, cancel := context.WithCancel(context.Background())
		err := service.Upload(ctx, "owner", "term-1", "/workspace", "large.bin", callbackReader{
			fn: func() error {
				cancel()
				connector.mu.Lock()
				dedicated := connector.remotes[0]
				connector.mu.Unlock()
				waitRemoteClosed(test, dedicated)
				return ctx.Err()
			},
		})
		assertFault(test, err, 408, "operation_cancelled")
		if got := connector.opens.Load(); got != 2 {
			test.Fatalf("expected 2 opens (dedicated + control cleanup), got %d", got)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if len(store.created) != 1 {
			test.Fatalf("expected 1 created part file, got %v", store.created)
		}
		partPath := store.created[0]
		if len(store.removeCalls) != 2 {
			test.Fatalf("expected 2 Remove attempts (closed dedicated + control), got %+v", store.removeCalls)
		}
		if store.removeCalls[0].connID != 1 || store.removeCalls[0].path != partPath || !errors.Is(store.removeCalls[0].err, net.ErrClosed) {
			test.Fatalf("unexpected dedicated remove call: %+v", store.removeCalls[0])
		}
		if store.removeCalls[1].connID != 2 || store.removeCalls[1].path != partPath || store.removeCalls[1].err != nil {
			test.Fatalf("unexpected control remove call: %+v", store.removeCalls[1])
		}
		if len(store.files) != 0 {
			test.Fatalf("expected orphan part removed, remaining files: %v", store.files)
		}
		if len(service.uploadSlots) != 0 || len(service.controlSlots) != 0 {
			test.Fatalf("bulkhead slot leak: upload=%d control=%d", len(service.uploadSlots), len(service.controlSlots))
		}
	})

	test.Run("terminal closed exits promptly without blocking or leaking slots", func(test *testing.T) {
		store := newStore()
		connector := &closeAwareUploadConnector{store: store}
		targets := &mockTargetSource{}
		targets.alive.Store(true)
		service := New(connector, targets)
		defer service.Close()

		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		err := service.Upload(ctx, "owner", "term-1", "/workspace", "gone.bin", callbackReader{
			fn: func() error {
				targets.alive.Store(false)
				cancel()
				connector.mu.Lock()
				dedicated := connector.remotes[0]
				connector.mu.Unlock()
				waitRemoteClosed(test, dedicated)
				return ctx.Err()
			},
		})
		elapsed := time.Since(start)
		assertFault(test, err, 408, "operation_cancelled")
		if elapsed > 2*time.Second {
			test.Fatalf("expected fast exit when terminal closed, took %v", elapsed)
		}
		if got := connector.opens.Load(); got != 1 {
			test.Fatalf("expected no control dial when terminal is closed, got %d opens", got)
		}
		if len(service.uploadSlots) != 0 || len(service.controlSlots) != 0 {
			test.Fatalf("bulkhead slot leak: upload=%d control=%d", len(service.uploadSlots), len(service.controlSlots))
		}
	})

	test.Run("service closed skips control cleanup promptly without leaking slots", func(test *testing.T) {
		store := newStore()
		connector := &closeAwareUploadConnector{store: store}
		targets := &mockTargetSource{}
		targets.alive.Store(true)
		service := New(connector, targets)

		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		err := service.Upload(ctx, "owner", "term-1", "/workspace", "shutdown.bin", callbackReader{
			fn: func() error {
				service.Close()
				cancel()
				connector.mu.Lock()
				dedicated := connector.remotes[0]
				connector.mu.Unlock()
				waitRemoteClosed(test, dedicated)
				return ctx.Err()
			},
		})
		elapsed := time.Since(start)
		assertFault(test, err, 408, "operation_cancelled")
		if elapsed > 2*time.Second {
			test.Fatalf("expected fast exit when service closed, took %v", elapsed)
		}
		if got := connector.opens.Load(); got != 1 {
			test.Fatalf("expected no control dial when service is closed, got %d opens", got)
		}
		if len(service.uploadSlots) != 0 || len(service.controlSlots) != 0 {
			test.Fatalf("bulkhead slot leak: upload=%d control=%d", len(service.uploadSlots), len(service.controlSlots))
		}
	})
}

func TestUploadDoesNotRenameWhenPartCloseFails(test *testing.T) {
	remote := newUploadMockRemote("/workspace")
	remote.closeErr = errors.New("disk full on close")
	service := newUploadTestService(remote)
	defer service.Close()

	err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "file.txt", bytes.NewReader([]byte("data")))
	assertFault(test, err, 502, "sftp_operation_failed")
	if len(remote.created) != 1 {
		test.Fatalf("expected 1 Create call, got %v", remote.created)
	}
	if remote.writers[0].closeCnt != 1 {
		test.Fatalf("expected writer.Close called once, got %d", remote.writers[0].closeCnt)
	}
	if len(remote.renames) != 0 {
		test.Fatalf("expected no Rename after Close failure, got %v", remote.renames)
	}
	if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
		test.Fatalf("expected part file removed, got %v", remote.removed)
	}
	if _, ok := remote.files["/workspace/file.txt"]; ok {
		test.Fatal("target file must not exist after Close failure")
	}
}

func TestUploadRejectsExistingTargetAndConcurrentRace(test *testing.T) {
	test.Run("exists before transfer", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.files["/workspace/doc.txt"] = []byte("existing")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "doc.txt", bytes.NewReader([]byte("new")))
		assertFault(test, err, 409, "file_exists")
		if len(remote.created) != 0 || len(remote.renames) != 0 {
			test.Fatalf("expected no Create/Rename when target exists: created=%v renames=%v", remote.created, remote.renames)
		}
		if !bytes.Equal(remote.files["/workspace/doc.txt"], []byte("existing")) {
			test.Fatalf("existing file was modified: %q", remote.files["/workspace/doc.txt"])
		}
	})

	test.Run("appears before pre-rename recheck", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onClose = func(m *uploadMockRemote) {
			m.mu.Lock()
			m.files["/workspace/doc.txt"] = []byte("winner")
			m.mu.Unlock()
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "doc.txt", bytes.NewReader([]byte("loser")))
		assertFault(test, err, 409, "file_exists")
		if len(remote.renames) != 0 {
			test.Fatalf("expected no Rename after recheck detected target, got %v", remote.renames)
		}
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("expected part file cleaned up, got %v", remote.removed)
		}
		if !bytes.Equal(remote.files["/workspace/doc.txt"], []byte("winner")) {
			test.Fatalf("concurrent target was overwritten: %q", remote.files["/workspace/doc.txt"])
		}
	})

	test.Run("appears during rename with generic server error", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onRename = func(m *uploadMockRemote, _, dst string) error {
			m.mu.Lock()
			m.files[dst] = []byte("winner")
			m.mu.Unlock()
			return errors.New("SSH_FX_FAILURE")
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "doc.txt", bytes.NewReader([]byte("loser")))
		assertFault(test, err, 409, "file_exists")
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("expected part file cleaned up, got %v", remote.removed)
		}
		if !bytes.Equal(remote.files["/workspace/doc.txt"], []byte("winner")) {
			test.Fatalf("concurrent target was overwritten: %q", remote.files["/workspace/doc.txt"])
		}
	})

	test.Run("rename returns ErrExist directly", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onRename = func(*uploadMockRemote, string, string) error {
			return fs.ErrExist
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "doc.txt", bytes.NewReader([]byte("loser")))
		assertFault(test, err, 409, "file_exists")
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("expected part file cleaned up, got %v", remote.removed)
		}
	})

	test.Run("parent replaced by symlink before rename", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onClose = func(m *uploadMockRemote) {
			m.mu.Lock()
			m.entries["/workspace"] = fakeFileInfo{name: "workspace", mode: fs.ModeDir | fs.ModeSymlink | 0777}
			m.mu.Unlock()
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "doc.txt", bytes.NewReader([]byte("data")))
		assertFault(test, err, 409, "path_conflict")
		if len(remote.renames) != 0 {
			test.Fatalf("expected no Rename when parent turned into symlink, got %v", remote.renames)
		}
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("expected part file cleaned up, got %v", remote.removed)
		}
	})
}

func TestUploadRejectsSymlinkOnConcurrentMkdirRace(test *testing.T) {
	cases := []struct {
		name       string
		raceMode   fs.FileMode
		wantStatus int
		wantCode   string
		wantOK     bool
	}{
		{name: "symlink", raceMode: fs.ModeSymlink | 0777, wantStatus: 409, wantCode: "path_conflict"},
		{name: "dir symlink", raceMode: fs.ModeDir | fs.ModeSymlink | 0777, wantStatus: 409, wantCode: "path_conflict"},
		{name: "regular file", raceMode: 0644, wantStatus: 409, wantCode: "path_conflict"},
		{name: "real directory", raceMode: fs.ModeDir | 0755, wantOK: true},
	}

	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			remote := newUploadMockRemote("/workspace")
			remote.onMkdir = func(m *uploadMockRemote, dir string) error {
				m.mu.Lock()
				m.entries[dir] = fakeFileInfo{name: path.Base(dir), mode: tc.raceMode}
				m.mu.Unlock()
				return fs.ErrExist
			}
			service := newUploadTestService(remote)
			defer service.Close()

			err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "sub/file.txt", bytes.NewReader([]byte("ok")))
			if tc.wantOK {
				if err != nil {
					test.Fatalf("expected upload to succeed on concurrent real dir, got %v", err)
				}
				if !bytes.Equal(remote.files["/workspace/sub/file.txt"], []byte("ok")) {
					test.Fatalf("unexpected file contents: %q", remote.files["/workspace/sub/file.txt"])
				}
				return
			}
			assertFault(test, err, tc.wantStatus, tc.wantCode)
			if !strings.Contains(err.Error(), "不是普通目录") {
				test.Fatalf("unexpected error message: %v", err)
			}
			if len(remote.created) != 0 || len(remote.renames) != 0 {
				test.Fatalf("expected no Create/Rename on symlink race: created=%v renames=%v", remote.created, remote.renames)
			}
		})
	}

	test.Run("lstat fails after mkdir error", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onMkdir = func(*uploadMockRemote, string) error {
			return fs.ErrPermission
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "sub/file.txt", bytes.NewReader([]byte("ok")))
		assertFault(test, err, 403, "file_permission_denied")
		if len(remote.created) != 0 || len(remote.renames) != 0 {
			test.Fatalf("expected no Create/Rename: created=%v renames=%v", remote.created, remote.renames)
		}
	})
}

type blockingReadCloser struct {
	payload []byte
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
	offset  int
}

func (r *blockingReadCloser) Read(p []byte) (int, error) {
	r.once.Do(func() {
		if r.entered != nil {
			close(r.entered)
		}
	})
	if r.release != nil {
		<-r.release
	}
	if r.offset >= len(r.payload) {
		return 0, io.EOF
	}
	n := copy(p, r.payload[r.offset:])
	r.offset += n
	return n, nil
}

func (r *blockingReadCloser) Close() error { return nil }

type bulkheadRemote struct {
	mu       sync.Mutex
	dirItems map[string][]fs.FileInfo
	files    map[string][]byte
	blockers map[string]struct {
		entered chan struct{}
		release <-chan struct{}
	}
}

func (r *bulkheadRemote) ReadDir(_ context.Context, directory string) ([]fs.FileInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := r.dirItems[directory]
	return append([]fs.FileInfo(nil), items...), nil
}

func (r *bulkheadRemote) RealPath(directory string) (string, error) {
	if directory == "." {
		return "/workspace", nil
	}
	return directory, nil
}

func (r *bulkheadRemote) Stat(name string) (fs.FileInfo, error) { return r.Lstat(name) }

func (r *bulkheadRemote) Lstat(name string) (fs.FileInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.dirItems[name]; ok {
		return fakeFileInfo{name: path.Base(name), mode: fs.ModeDir | 0755}, nil
	}
	if data, ok := r.files[name]; ok {
		return fakeFileInfo{name: path.Base(name), size: int64(len(data)), mode: 0644}, nil
	}
	return nil, fs.ErrNotExist
}

func (r *bulkheadRemote) Open(name string) (io.ReadCloser, error) {
	r.mu.Lock()
	data, ok := r.files[name]
	blocker, hasBlocker := r.blockers[name]
	r.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	if hasBlocker {
		return &blockingReadCloser{
			payload: append([]byte(nil), data...),
			entered: blocker.entered,
			release: blocker.release,
		}, nil
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

func (r *bulkheadRemote) Create(name string) (io.WriteCloser, error) {
	return &bulkheadWriter{remote: r, name: name}, nil
}

type bulkheadWriter struct {
	remote *bulkheadRemote
	name   string
	buf    bytes.Buffer
}

func (w *bulkheadWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *bulkheadWriter) Close() error {
	w.remote.mu.Lock()
	w.remote.files[w.name] = append([]byte(nil), w.buf.Bytes()...)
	w.remote.mu.Unlock()
	return nil
}

func (r *bulkheadRemote) Rename(src, dst string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.files[src]
	if !ok {
		return fs.ErrNotExist
	}
	delete(r.files, src)
	r.files[dst] = data
	return nil
}

func (r *bulkheadRemote) Replace(string, string) error { return nil }
func (r *bulkheadRemote) Remove(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.files, name)
	return nil
}
func (r *bulkheadRemote) RemoveDirectory(string) error                 { return nil }
func (r *bulkheadRemote) Mkdir(string) error                           { return nil }
func (r *bulkheadRemote) Chmod(string, fs.FileMode) error              { return nil }
func (r *bulkheadRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (r *bulkheadRemote) Close() error                                 { return nil }

type bulkheadConnector struct {
	opens  atomic.Int32
	remote *bulkheadRemote
	err    error
}

func (c *bulkheadConnector) OpenFiles(context.Context, connections.Target) (Remote, error) {
	c.opens.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return c.remote, nil
}

type bulkheadGitProber struct{}

func (bulkheadGitProber) ProbeGitStatus(context.Context, connections.Target, string) (GitProbeResult, error) {
	return GitProbeResult{
		IsRepo:    true,
		RepoRoot:  "/workspace",
		Porcelain: []byte("## main\x00 M note.txt\x00"),
	}, nil
}

type staticTargetSource struct {
	target connections.Target
	err    error
}

func (s staticTargetSource) Target(string, string) (connections.Target, error) {
	if s.err != nil {
		return connections.Target{}, s.err
	}
	return s.target, nil
}

func newBulkheadTestRemote() (*bulkheadRemote, []chan struct{}, []chan struct{}) {
	entered := make([]chan struct{}, transferSlotLimit)
	releases := make([]chan struct{}, transferSlotLimit)
	for i := range entered {
		entered[i] = make(chan struct{})
		releases[i] = make(chan struct{})
	}
	remote := &bulkheadRemote{
		dirItems: map[string][]fs.FileInfo{
			"/workspace": {
				fakeFileInfo{name: "note.txt", size: 5, mode: 0644},
				fakeFileInfo{name: "dl-0.bin", size: 4, mode: 0644},
				fakeFileInfo{name: "dl-1.bin", size: 4, mode: 0644},
			},
			"/workspace/arc-0": {fakeFileInfo{name: "item.txt", size: 4, mode: 0644}},
			"/workspace/arc-1": {fakeFileInfo{name: "item.txt", size: 4, mode: 0644}},
		},
		files: map[string][]byte{
			"/workspace/note.txt":       []byte("hello"),
			"/workspace/dl-0.bin":       []byte("dl-0"),
			"/workspace/dl-1.bin":       []byte("dl-1"),
			"/workspace/arc-0/item.txt": []byte("ar-0"),
			"/workspace/arc-1/item.txt": []byte("ar-1"),
			"/workspace/extra.bin":      []byte("free"),
		},
		blockers: map[string]struct {
			entered chan struct{}
			release <-chan struct{}
		}{
			"/workspace/dl-0.bin":       {entered: entered[0], release: releases[0]},
			"/workspace/dl-1.bin":       {entered: entered[1], release: releases[1]},
			"/workspace/arc-0/item.txt": {entered: entered[2], release: releases[2]},
			"/workspace/arc-1/item.txt": {entered: entered[3], release: releases[3]},
		},
	}
	return remote, entered, releases
}

func assertChannelLen(test *testing.T, name string, ch chan struct{}, want int) {
	test.Helper()
	if got := len(ch); got != want {
		test.Fatalf("expected %s len=%d, got %d", name, want, got)
	}
}

func waitChannel(test *testing.T, label string, ch <-chan struct{}) {
	test.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		test.Fatalf("timed out waiting for %s", label)
	}
}

func TestBulkheadIsolatesControlFromSaturatedTransfers(test *testing.T) {
	remote, entered, releases := newBulkheadTestRemote()
	connector := &bulkheadConnector{remote: remote}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := NewWithGitProber(connector, bulkheadGitProber{}, targets)
	defer service.Close()

	transferErrs := make([]chan error, transferSlotLimit)
	archiveBufs := make([]bytes.Buffer, 2)
	for i := range transferErrs {
		transferErrs[i] = make(chan error, 1)
	}

	// Fill all 4 transferSlots with 2 Downloads and 2 Archives.
	go func() {
		var buf bytes.Buffer
		transferErrs[0] <- service.Download(context.Background(), "owner", "term-1", "/workspace/dl-0.bin", &buf)
	}()
	go func() {
		var buf bytes.Buffer
		transferErrs[1] <- service.Download(context.Background(), "owner", "term-1", "/workspace/dl-1.bin", &buf)
	}()
	go func() {
		transferErrs[2] <- service.Archive(context.Background(), "owner", "term-1", "/workspace/arc-0", func(string) io.Writer {
			return &archiveBufs[0]
		})
	}()
	go func() {
		transferErrs[3] <- service.Archive(context.Background(), "owner", "term-1", "/workspace/arc-1", func(string) io.Writer {
			return &archiveBufs[1]
		})
	}()

	for _, ch := range entered {
		waitChannel(test, "transfer entering read/archive stage", ch)
	}
	assertChannelLen(test, "transferSlots", service.transferSlots, transferSlotLimit)
	opensBeforeControl := connector.opens.Load()
	if opensBeforeControl != transferSlotLimit {
		test.Fatalf("expected %d opens for active transfers, got %d", transferSlotLimit, opensBeforeControl)
	}

	// Control-plane operations must bypass saturated transferSlots and succeed immediately.
	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ctrlCancel()
	listing, err := service.List(ctrlCtx, "owner", "term-1", "/workspace")
	if err != nil {
		test.Fatalf("List blocked while transfers saturated: %v", err)
	}
	if len(listing.Entries) != 3 {
		test.Fatalf("unexpected listing entries: %+v", listing.Entries)
	}
	doc, err := service.ReadDocument(ctrlCtx, "owner", "term-1", "/workspace/note.txt")
	if err != nil {
		test.Fatalf("ReadDocument blocked while transfers saturated: %v", err)
	}
	if doc.Content != "hello" {
		test.Fatalf("unexpected document content: %q", doc.Content)
	}
	status, err := service.GitStatus(ctrlCtx, "owner", "term-1", "/workspace", false)
	if err != nil {
		test.Fatalf("GitStatus blocked while transfers saturated: %v", err)
	}
	if !status.IsRepo || status.Entries["note.txt"] != GitStatusModified {
		test.Fatalf("unexpected git status: %+v", status)
	}
	opensAfterControl := connector.opens.Load()

	// A 5th Download and 5th Archive must queue behind transferSlots and honor cancellation.
	dl5Ctx, dl5Cancel := context.WithCancel(context.Background())
	dl5Done := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		dl5Done <- service.Download(dl5Ctx, "owner", "term-1", "/workspace/extra.bin", &buf)
	}()
	select {
	case err := <-dl5Done:
		test.Fatalf("5th Download did not wait for transferSlots: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	dl5Cancel()
	select {
	case err := <-dl5Done:
		if !errors.Is(err, context.Canceled) {
			test.Fatalf("expected context.Canceled for queued Download, got %v", err)
		}
	case <-time.After(2 * time.Second):
		test.Fatal("queued Download did not return promptly after cancel")
	}

	arc5Ctx, arc5Cancel := context.WithCancel(context.Background())
	arc5Done := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		arc5Done <- service.Archive(arc5Ctx, "owner", "term-1", "/workspace/arc-0", func(string) io.Writer {
			return &buf
		})
	}()
	select {
	case err := <-arc5Done:
		test.Fatalf("5th Archive did not wait for transferSlots: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	arc5Cancel()
	select {
	case err := <-arc5Done:
		if !errors.Is(err, context.Canceled) {
			test.Fatalf("expected context.Canceled for queued Archive, got %v", err)
		}
	case <-time.After(2 * time.Second):
		test.Fatal("queued Archive did not return promptly after cancel")
	}

	if got := connector.opens.Load(); got != opensAfterControl {
		test.Fatalf("queued transfers must not dial while waiting for slots: before=%d after=%d", opensAfterControl, got)
	}
	assertChannelLen(test, "transferSlots", service.transferSlots, transferSlotLimit)

	// Releasing one transfer frees a slot for a new Download.
	close(releases[0])
	select {
	case err := <-transferErrs[0]:
		if err != nil {
			test.Fatalf("first Download failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		test.Fatal("first Download did not finish after release")
	}
	var extraBuf bytes.Buffer
	if err := service.Download(ctrlCtx, "owner", "term-1", "/workspace/extra.bin", &extraBuf); err != nil {
		test.Fatalf("replacement Download failed after one slot freed: %v", err)
	}
	if extraBuf.String() != "free" {
		test.Fatalf("unexpected replacement download payload: %q", extraBuf.String())
	}

	// Unblock remaining transfers and verify clean completion and zero leaked slots.
	for i := 1; i < len(releases); i++ {
		close(releases[i])
	}
	for i := 1; i < len(transferErrs); i++ {
		select {
		case err := <-transferErrs[i]:
			if err != nil {
				test.Fatalf("transfer %d failed: %v", i, err)
			}
		case <-time.After(2 * time.Second):
			test.Fatalf("transfer %d did not finish after release", i)
		}
	}
	for i := range archiveBufs {
		zr, err := zip.NewReader(bytes.NewReader(archiveBufs[i].Bytes()), int64(archiveBufs[i].Len()))
		if err != nil {
			test.Fatalf("archive %d invalid zip: %v", i, err)
		}
		if len(zr.File) != 1 {
			test.Fatalf("archive %d unexpected entry count: %d", i, len(zr.File))
		}
	}
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)
	assertChannelLen(test, "transferSlots", service.transferSlots, 0)
	assertChannelLen(test, "uploadSlots", service.uploadSlots, 0)
}

func TestUploadIsolatedFromSaturatedTransfersAndBounded(test *testing.T) {
	remote, entered, releases := newBulkheadTestRemote()
	connector := &bulkheadConnector{remote: remote}
	targets := &mockTargetSource{}
	targets.alive.Store(true)
	service := NewWithGitProber(connector, bulkheadGitProber{}, targets)
	defer service.Close()

	transferErrs := make([]chan error, transferSlotLimit)
	paths := []string{"/workspace/dl-0.bin", "/workspace/dl-1.bin", "/workspace/arc-0/item.txt", "/workspace/arc-1/item.txt"}
	for i, p := range paths {
		transferErrs[i] = make(chan error, 1)
		targetPath := p
		idx := i
		go func() {
			var buf bytes.Buffer
			transferErrs[idx] <- service.Download(context.Background(), "owner", "term-1", targetPath, &buf)
		}()
	}
	for _, ch := range entered {
		waitChannel(test, "transfer entering read stage", ch)
	}
	assertChannelLen(test, "transferSlots", service.transferSlots, transferSlotLimit)

	// Two concurrent Uploads must proceed even while all transferSlots are saturated,
	// without consuming controlSlots.
	upEntered := []chan struct{}{make(chan struct{}), make(chan struct{})}
	upReleases := []chan struct{}{make(chan struct{}), make(chan struct{})}
	upErrs := []chan error{make(chan error, 1), make(chan error, 1)}
	for i := 0; i < uploadSlotLimit; i++ {
		idx := i
		name := "up-0.txt"
		if idx == 1 {
			name = "up-1.txt"
		}
		go func() {
			upErrs[idx] <- service.Upload(context.Background(), "owner", "term-1", "/workspace", name, &blockingReadCloser{
				payload: []byte("uploaded"),
				entered: upEntered[idx],
				release: upReleases[idx],
			})
		}()
	}
	for _, ch := range upEntered {
		waitChannel(test, "upload entering read stage", ch)
	}
	assertChannelLen(test, "uploadSlots", service.uploadSlots, uploadSlotLimit)
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)

	// A 3rd concurrent Upload fails immediately with 429 upload_limit.
	err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "up-2.txt", bytes.NewReader([]byte("x")))
	assertFault(test, err, 429, "upload_limit")

	// Control plane remains responsive with both transfers and uploads saturated.
	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ctrlCancel()
	if _, err := service.List(ctrlCtx, "owner", "term-1", "/workspace"); err != nil {
		test.Fatalf("List blocked while transfers and uploads saturated: %v", err)
	}

	for _, ch := range upReleases {
		close(ch)
	}
	for i, ch := range upErrs {
		select {
		case err := <-ch:
			if err != nil {
				test.Fatalf("upload %d failed: %v", i, err)
			}
		case <-time.After(2 * time.Second):
			test.Fatalf("upload %d did not complete", i)
		}
	}
	remote.mu.Lock()
	for _, name := range []string{"/workspace/up-0.txt", "/workspace/up-1.txt"} {
		if got := string(remote.files[name]); got != "uploaded" {
			remote.mu.Unlock()
			test.Fatalf("expected %s to contain uploaded bytes, got %q", name, got)
		}
	}
	remote.mu.Unlock()
	for _, ch := range releases {
		close(ch)
	}
	for i, ch := range transferErrs {
		select {
		case err := <-ch:
			if err != nil {
				test.Fatalf("transfer %d failed: %v", i, err)
			}
		case <-time.After(2 * time.Second):
			test.Fatalf("transfer %d did not complete", i)
		}
	}
	assertChannelLen(test, "controlSlots", service.controlSlots, 0)
	assertChannelLen(test, "transferSlots", service.transferSlots, 0)
	assertChannelLen(test, "uploadSlots", service.uploadSlots, 0)
}

func TestBulkheadSlotReleaseOnErrorAndDoubleRelease(test *testing.T) {
	ch := make(chan struct{}, 2)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireSlot(canceledCtx, ch); !errors.Is(err, context.Canceled) {
		test.Fatalf("expected context.Canceled, got %v", err)
	}
	assertChannelLen(test, "ch", ch, 0)

	// Calling release twice must not drain another holder's slot.
	rel1, err := acquireSlot(context.Background(), ch)
	if err != nil {
		test.Fatal(err)
	}
	rel2, ok := tryAcquireSlot(ch)
	if !ok {
		test.Fatal("expected second slot acquisition to succeed")
	}
	rel1()
	rel1()
	assertChannelLen(test, "ch", ch, 1)
	rel2()
	rel2()
	assertChannelLen(test, "ch", ch, 0)

	cases := []struct {
		name      string
		targets   TargetSource
		connector *bulkheadConnector
	}{
		{
			name:      "target error",
			targets:   staticTargetSource{err: fs.ErrNotExist},
			connector: &bulkheadConnector{remote: &bulkheadRemote{}},
		},
		{
			name:      "local target",
			targets:   staticTargetSource{target: connections.Target{Owner: "owner", Local: true}},
			connector: &bulkheadConnector{remote: &bulkheadRemote{}},
		},
		{
			name:      "dial error",
			targets:   staticTargetSource{target: connections.Target{Owner: "owner", Host: hosts.Profile{ID: "h1", Name: "h1"}}},
			connector: &bulkheadConnector{err: errors.New("dial failed")},
		},
	}

	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			service := New(tc.connector, tc.targets)
			defer service.Close()

			if _, _, _, err := service.openControl(context.Background(), "owner", "term-1", false); err == nil {
				test.Fatal("expected openControl error")
			}
			if _, _, err := service.open(context.Background(), "owner", "term-1"); err == nil {
				test.Fatal("expected open error")
			}
			if err := service.Upload(context.Background(), "owner", "term-1", "/workspace", "a.txt", bytes.NewReader([]byte("a"))); err == nil {
				test.Fatal("expected Upload error")
			}
			assertChannelLen(test, "controlSlots", service.controlSlots, 0)
			assertChannelLen(test, "transferSlots", service.transferSlots, 0)
			assertChannelLen(test, "uploadSlots", service.uploadSlots, 0)
		})
	}
}

func TestMutateTouchCreatesEmptyFileAndRejectsInvalidPaths(test *testing.T) {
	test.Run("creates empty file atomically via hidden temp file", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "new-file.conf",
		})
		if err != nil {
			test.Fatalf("touch failed: %v", err)
		}
		if len(remote.created) != 1 {
			test.Fatalf("expected 1 temp file created, got %v", remote.created)
		}
		tempPath := remote.created[0]
		if !strings.HasPrefix(path.Base(tempPath), ".sshwb-touch-") {
			test.Fatalf("unexpected temp filename: %q", tempPath)
		}
		if remote.writers[0].closeCnt != 1 {
			test.Fatalf("expected single writer.Close, got %d", remote.writers[0].closeCnt)
		}
		target := "/workspace/new-file.conf"
		if len(remote.renames) != 1 || remote.renames[0] != [2]string{tempPath, target} {
			test.Fatalf("unexpected renames: %v", remote.renames)
		}
		data, exists := remote.files[target]
		if !exists || len(data) != 0 {
			test.Fatalf("expected empty target file, exists=%v len=%d", exists, len(data))
		}
		if _, leaked := remote.files[tempPath]; leaked {
			test.Fatalf("temp file leaked: %q", tempPath)
		}
	})

	test.Run("rejects invalid filenames", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		service := newUploadTestService(remote)
		defer service.Close()

		for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b"} {
			err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
				Operation: "touch",
				Path:      "/workspace",
				Name:      bad,
			})
			assertFault(test, err, 400, "invalid_filename")
		}
		if len(remote.created) != 0 {
			test.Fatalf("invalid touch must not create files: %v", remote.created)
		}
	})

	test.Run("rejects symlink non-dir and missing parent directory", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.entries["/symlink-dir"] = fakeFileInfo{name: "symlink-dir", mode: fs.ModeDir | fs.ModeSymlink | 0777}
		remote.files["/regular"] = []byte("hello")
		service := newUploadTestService(remote)
		defer service.Close()

		for _, parent := range []string{"/symlink-dir", "/regular", "/missing"} {
			err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
				Operation: "touch",
				Path:      parent,
				Name:      "note.txt",
			})
			assertFault(test, err, 409, "path_conflict")
		}
		if len(remote.created) != 0 {
			test.Fatalf("bad parent touch must not create files: %v", remote.created)
		}
	})
}

func TestMutateTouchRejectsExistingTargetAndConcurrentRace(test *testing.T) {
	test.Run("existing file is never truncated or overwritten", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.files["/workspace/keep.txt"] = []byte("preserve")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "keep.txt",
		})
		assertFault(test, err, 409, "file_exists")
		if len(remote.created) != 0 || len(remote.renames) != 0 {
			test.Fatalf("unexpected mutation calls: created=%v renames=%v", remote.created, remote.renames)
		}
		if string(remote.files["/workspace/keep.txt"]) != "preserve" {
			test.Fatalf("existing file modified: %q", remote.files["/workspace/keep.txt"])
		}
	})

	test.Run("appears before pre-rename recheck", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onClose = func(m *uploadMockRemote) {
			m.mu.Lock()
			m.files["/workspace/race.txt"] = []byte("winner")
			m.mu.Unlock()
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "race.txt",
		})
		assertFault(test, err, 409, "file_exists")
		if len(remote.renames) != 0 || len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("temp file not cleaned cleanly: renames=%v created=%v removed=%v", remote.renames, remote.created, remote.removed)
		}
		if string(remote.files["/workspace/race.txt"]) != "winner" {
			test.Fatalf("winner overwritten: %q", remote.files["/workspace/race.txt"])
		}
	})

	test.Run("appears during rename with generic failure", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onRename = func(m *uploadMockRemote, _, dst string) error {
			m.mu.Lock()
			m.files[dst] = []byte("winner")
			m.mu.Unlock()
			return errors.New("SSH_FX_FAILURE")
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "race.txt",
		})
		assertFault(test, err, 409, "file_exists")
		if len(remote.removed) != 1 || remote.removed[0] != remote.created[0] {
			test.Fatalf("temp file not cleaned: created=%v removed=%v", remote.created, remote.removed)
		}
	})

	test.Run("parent replaced by symlink before rename", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.onClose = func(m *uploadMockRemote) {
			m.mu.Lock()
			m.entries["/workspace"] = fakeFileInfo{name: "workspace", mode: fs.ModeDir | fs.ModeSymlink | 0777}
			m.mu.Unlock()
		}
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "note.txt",
		})
		assertFault(test, err, 409, "path_conflict")
		if len(remote.renames) != 0 || len(remote.removed) != 1 {
			test.Fatalf("unexpected state: renames=%v removed=%v", remote.renames, remote.removed)
		}
	})

	test.Run("close error cleans temp file without renaming", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		remote.closeErr = errors.New("disk full")
		service := newUploadTestService(remote)
		defer service.Close()

		err := service.Mutate(context.Background(), "owner", "term-1", Mutation{
			Operation: "touch",
			Path:      "/workspace",
			Name:      "note.txt",
		})
		assertFault(test, err, 502, "sftp_operation_failed")
		if len(remote.renames) != 0 || len(remote.removed) != 1 {
			test.Fatalf("unexpected state: renames=%v removed=%v", remote.renames, remote.removed)
		}
	})

	test.Run("concurrent goroutines allow exactly one winner", func(test *testing.T) {
		remote := newUploadMockRemote("/workspace")
		service := newUploadTestService(remote)
		defer service.Close()

		const workers = 8
		errs := make(chan error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- service.Mutate(context.Background(), "owner", "term-1", Mutation{
					Operation: "touch",
					Path:      "/workspace",
					Name:      "shared.txt",
				})
			}()
		}
		close(start)
		wg.Wait()
		close(errs)

		successes := 0
		conflicts := 0
		for err := range errs {
			if err == nil {
				successes++
				continue
			}
			assertFault(test, err, 409, "file_exists")
			conflicts++
		}
		if successes != 1 || conflicts != workers-1 {
			test.Fatalf("expected 1 success and %d conflicts, got %d / %d", workers-1, successes, conflicts)
		}
		if len(remote.files) != 1 {
			test.Fatalf("expected only target file to remain, got %v", remote.files)
		}
		if _, ok := remote.files["/workspace/shared.txt"]; !ok {
			test.Fatalf("missing target file in %v", remote.files)
		}
	})
}

type documentMockRemote struct {
	*uploadMockRemote
}

func (m *documentMockRemote) Replace(src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[src]
	if !ok {
		return fs.ErrNotExist
	}
	delete(m.files, src)
	m.files[dst] = data
	return nil
}

func (m *documentMockRemote) RemoveDirectory(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, dir)
	return nil
}

func TestSaveDocumentMixedLineEndingsRequireExplicitLF(test *testing.T) {
	base := newUploadMockRemote("/workspace")
	original := []byte("\ufeffalpha\r\nbeta\ngamma\rdelta")
	base.files["/workspace/mixed.txt"] = append([]byte(nil), original...)
	remote := &documentMockRemote{uploadMockRemote: base}
	service := newUploadTestService(remote)
	defer service.Close()

	loaded, err := service.ReadDocument(context.Background(), "owner", "term-1", "/workspace/mixed.txt")
	if err != nil {
		test.Fatalf("ReadDocument failed: %v", err)
	}
	if loaded.LineEnding != "mixed" || !loaded.BOM {
		test.Fatalf("unexpected document metadata: %+v", loaded)
	}

	for _, ending := range []string{"mixed", "", "crlf"} {
		attempt := loaded
		attempt.LineEnding = ending
		_, err := service.SaveDocument(context.Background(), "owner", "term-1", attempt)
		assertFault(test, err, 409, "mixed_line_endings")
	}
	if !bytes.Equal(remote.files["/workspace/mixed.txt"], original) {
		test.Fatalf("rejected save modified remote file: %q", remote.files["/workspace/mixed.txt"])
	}

	convert := loaded
	convert.LineEnding = "lf"
	saved, err := service.SaveDocument(context.Background(), "owner", "term-1", convert)
	if err != nil {
		test.Fatalf("SaveDocument explicit lf conversion failed: %v", err)
	}
	if saved.LineEnding != "lf" || !saved.BOM {
		test.Fatalf("unexpected saved metadata: %+v", saved)
	}
	want := "\ufeffalpha\nbeta\ngamma\ndelta"
	if got := string(remote.files["/workspace/mixed.txt"]); got != want {
		test.Fatalf("unexpected saved bytes: got %q, want %q", got, want)
	}
}

type archiveRecheckRemote struct {
	*archiveErrorRemote
	lstatInfos map[string]fs.FileInfo
	lstatErrs  map[string]error
	opened     []string
}

func (m *archiveRecheckRemote) Lstat(name string) (fs.FileInfo, error) {
	if err, ok := m.lstatErrs[name]; ok && err != nil {
		return nil, err
	}
	if info, ok := m.lstatInfos[name]; ok && info != nil {
		return info, nil
	}
	return m.archiveErrorRemote.Lstat(name)
}

func (m *archiveRecheckRemote) Open(name string) (io.ReadCloser, error) {
	m.opened = append(m.opened, name)
	return m.archiveErrorRemote.Open(name)
}

func TestWalkTreeAndArchiveSkipSpecialFiles(test *testing.T) {
	remote := &archiveRecheckRemote{
		archiveErrorRemote: &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": {
					fakeFileInfo{name: "keep.txt", size: 5, mode: 0644},
					fakeFileInfo{name: "pipe", mode: fs.ModeNamedPipe | 0600},
					fakeFileInfo{name: "socket", mode: fs.ModeSocket | 0600},
					fakeFileInfo{name: "zero", mode: fs.ModeDevice | fs.ModeCharDevice | 0666},
					fakeFileInfo{name: "sub", mode: fs.ModeDir | 0755},
				},
				"/workspace/dir/sub": {
					fakeFileInfo{name: "inner.txt", size: 3, mode: 0644},
				},
			},
			openFiles: map[string][]byte{
				"/workspace/dir/keep.txt":      []byte("hello"),
				"/workspace/dir/sub/inner.txt": []byte("in!"),
				// Even when bytes exist at a special path, it must never be opened.
				"/workspace/dir/pipe": []byte("must-not-stream"),
			},
		},
	}
	service := newUploadTestService(remote)
	defer service.Close()

	var usage Usage
	entries, err := walkTree(context.Background(), remote, "/workspace/dir", &usage, walkAllEntries)
	if err != nil {
		test.Fatalf("walkTree failed: %v", err)
	}
	if usage.Files != 5 || usage.Bytes != 8 || usage.Directories != 1 || usage.Symlinks != 0 {
		test.Fatalf("unexpected usage for directory with special files: %+v", usage)
	}
	scanned := make(map[string]bool)
	for _, entry := range entries {
		scanned[entry.relative] = true
	}
	for _, want := range []string{"keep.txt", "pipe", "socket", "zero", "sub", "sub/inner.txt"} {
		if !scanned[want] {
			test.Fatalf("walkTree missed entry %q: %+v", want, entries)
		}
	}

	var archiveUsage Usage
	archiveEntries, err := walkTree(context.Background(), remote, "/workspace/dir", &archiveUsage, walkArchiveEntries)
	if err != nil {
		test.Fatalf("archive walkTree failed: %v", err)
	}
	if archiveUsage.Files != 2 || archiveUsage.Bytes != 8 || archiveUsage.Directories != 1 || archiveUsage.Symlinks != 0 {
		test.Fatalf("archive walkTree should skip special files: %+v", archiveUsage)
	}
	archived := make(map[string]bool)
	for _, entry := range archiveEntries {
		archived[entry.relative] = true
	}
	for _, special := range []string{"pipe", "socket", "zero"} {
		if archived[special] {
			test.Fatalf("archive walkTree included special file %q: %+v", special, archiveEntries)
		}
	}
	if len(archiveEntries) != 3 {
		test.Fatalf("archive walkTree entries = %+v, want keep.txt, sub, sub/inner.txt", archiveEntries)
	}

	inspected, err := service.Inspect(context.Background(), "owner", "term-1", "/workspace/dir")
	if err != nil {
		test.Fatalf("Inspect failed: %v", err)
	}
	if inspected.Files != 5 || inspected.Bytes != 8 || inspected.Directories != 1 || inspected.Symlinks != 0 {
		test.Fatalf("Inspect did not include special files in confirmation count: %+v", inspected)
	}

	var zipped bytes.Buffer
	if err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer { return &zipped }); err != nil {
		test.Fatalf("Archive failed: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil {
		test.Fatalf("invalid zip: %v", err)
	}
	names := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		names = append(names, file.Name)
	}
	wantNames := []string{"dir/keep.txt", "dir/sub/", "dir/sub/inner.txt"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		test.Fatalf("unexpected archive entries: %v, want %v", names, wantNames)
	}
	for _, opened := range remote.opened {
		switch opened {
		case "/workspace/dir/pipe", "/workspace/dir/socket", "/workspace/dir/zero":
			test.Fatalf("Archive opened special file %q", opened)
		}
	}
}

func TestArchiveExcludesSpecialFilesFromEntryLimit(test *testing.T) {
	items := make([]fs.FileInfo, 0, TreeEntryLimit+1)
	items = append(items, fakeFileInfo{name: "keep.txt", size: 5, mode: 0644})
	for index := 0; index < TreeEntryLimit; index++ {
		items = append(items, fakeFileInfo{name: "fifo-" + strconv.Itoa(index), mode: fs.ModeNamedPipe | 0600})
	}
	remote := &archiveRecheckRemote{
		archiveErrorRemote: &archiveErrorRemote{
			dirItems: map[string][]fs.FileInfo{
				"/workspace/dir": items,
			},
			openFiles: map[string][]byte{
				"/workspace/dir/keep.txt": []byte("hello"),
			},
		},
	}
	service := newUploadTestService(remote)
	defer service.Close()

	var zipped bytes.Buffer
	if err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer { return &zipped }); err != nil {
		test.Fatalf("Archive failed with %d FIFOs alongside one regular file: %v", TreeEntryLimit, err)
	}
	reader, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil {
		test.Fatalf("invalid zip: %v", err)
	}
	names := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		names = append(names, file.Name)
	}
	if strings.Join(names, ",") != "dir/keep.txt" {
		test.Fatalf("unexpected archive entries: %v, want [dir/keep.txt]", names)
	}
	if strings.Join(remote.opened, ",") != "/workspace/dir/keep.txt" {
		test.Fatalf("Archive opened unexpected files: %v", remote.opened)
	}
}

type treeMutationRemote struct {
	mu          sync.Mutex
	dirs        map[string]bool
	files       map[string][]byte
	entries     map[string]fs.FileInfo
	removed     []string
	removedDirs []string
	opened      []string
}

func newTreeMutationRemote() *treeMutationRemote {
	return &treeMutationRemote{
		dirs: map[string]bool{
			"/workspace":         true,
			"/workspace/dir":     true,
			"/workspace/dir/sub": true,
		},
		files: map[string][]byte{
			"/workspace/dir/keep.txt":      []byte("hello"),
			"/workspace/dir/sub/inner.txt": []byte("in!"),
		},
		entries: map[string]fs.FileInfo{
			"/workspace/dir/pipe":     fakeFileInfo{name: "pipe", mode: fs.ModeNamedPipe | 0600},
			"/workspace/dir/sub/sock": fakeFileInfo{name: "sock", mode: fs.ModeSocket | 0600},
		},
	}
}

func (m *treeMutationRemote) ReadDir(_ context.Context, directory string) ([]fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.dirs[directory] {
		return nil, fs.ErrNotExist
	}
	seen := map[string]bool{}
	var items []fs.FileInfo
	add := func(name string, info fs.FileInfo) {
		if seen[name] {
			return
		}
		seen[name] = true
		items = append(items, info)
	}
	for dir := range m.dirs {
		if dir != directory && path.Dir(dir) == directory {
			add(path.Base(dir), fakeFileInfo{name: path.Base(dir), mode: fs.ModeDir | 0755})
		}
	}
	for file, data := range m.files {
		if path.Dir(file) == directory {
			add(path.Base(file), fakeFileInfo{name: path.Base(file), size: int64(len(data)), mode: 0644})
		}
	}
	for name, info := range m.entries {
		if path.Dir(name) == directory {
			add(path.Base(name), info)
		}
	}
	sort.Slice(items, func(first, second int) bool { return items[first].Name() < items[second].Name() })
	return items, nil
}

func (m *treeMutationRemote) RealPath(directory string) (string, error) { return directory, nil }
func (m *treeMutationRemote) Stat(filename string) (fs.FileInfo, error) { return m.Lstat(filename) }
func (m *treeMutationRemote) Lstat(filename string) (fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dirs[filename] {
		return fakeFileInfo{name: path.Base(filename), mode: fs.ModeDir | 0755}, nil
	}
	if data, ok := m.files[filename]; ok {
		return fakeFileInfo{name: path.Base(filename), size: int64(len(data)), mode: 0644}, nil
	}
	if info, ok := m.entries[filename]; ok {
		return info, nil
	}
	return nil, fs.ErrNotExist
}
func (m *treeMutationRemote) Open(filename string) (io.ReadCloser, error) {
	m.mu.Lock()
	m.opened = append(m.opened, filename)
	data, ok := m.files[filename]
	m.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (m *treeMutationRemote) Create(string) (io.WriteCloser, error) { return nil, errors.New("unused") }
func (m *treeMutationRemote) Rename(string, string) error           { return nil }
func (m *treeMutationRemote) Replace(string, string) error          { return nil }
func (m *treeMutationRemote) Remove(filename string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[filename]; ok {
		delete(m.files, filename)
		m.removed = append(m.removed, filename)
		return nil
	}
	if _, ok := m.entries[filename]; ok {
		delete(m.entries, filename)
		m.removed = append(m.removed, filename)
		return nil
	}
	return fs.ErrNotExist
}
func (m *treeMutationRemote) RemoveDirectory(directory string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.dirs[directory] {
		return fs.ErrNotExist
	}
	for dir := range m.dirs {
		if dir != directory && path.Dir(dir) == directory {
			return errors.New("directory not empty")
		}
	}
	for file := range m.files {
		if path.Dir(file) == directory {
			return errors.New("directory not empty")
		}
	}
	for entry := range m.entries {
		if path.Dir(entry) == directory {
			return errors.New("directory not empty")
		}
	}
	delete(m.dirs, directory)
	m.removedDirs = append(m.removedDirs, directory)
	return nil
}
func (m *treeMutationRemote) Mkdir(string) error                           { return nil }
func (m *treeMutationRemote) Chmod(string, fs.FileMode) error              { return nil }
func (m *treeMutationRemote) PreserveAttributes(string, fs.FileInfo) error { return nil }
func (m *treeMutationRemote) Close() error                                 { return nil }

func TestRemoveTreeUnlinksFIFOWithMatchingInspection(test *testing.T) {
	remote := newTreeMutationRemote()
	service := newUploadTestService(remote)
	defer service.Close()

	usage, err := service.Inspect(context.Background(), "owner", "term-1", "/workspace/dir")
	if err != nil {
		test.Fatalf("Inspect failed: %v", err)
	}
	if usage.Files != 4 || usage.Directories != 1 || usage.Symlinks != 0 || usage.Bytes != 8 {
		test.Fatalf("unexpected inspection for FIFO fixture: %+v", usage)
	}
	expected := usage.Files + usage.Directories + usage.Symlinks
	if expected != 5 {
		test.Fatalf("unexpected confirmation count %d for FIFO fixture: %+v", expected, usage)
	}

	// A stale confirmation count must not delete anything.
	stale := Mutation{Operation: "delete", Path: "/workspace/dir", Directory: true, Recursive: true, Expected: expected - 1}
	assertFault(test, service.Mutate(context.Background(), "owner", "term-1", stale), 409, "tree_changed")
	remote.mu.Lock()
	if len(remote.removed) != 0 || len(remote.removedDirs) != 0 {
		remote.mu.Unlock()
		test.Fatalf("stale confirmation deleted entries: files=%v dirs=%v", remote.removed, remote.removedDirs)
	}
	remote.mu.Unlock()

	confirmed := Mutation{Operation: "delete", Path: "/workspace/dir", Directory: true, Recursive: true, Expected: expected}
	if err := service.Mutate(context.Background(), "owner", "term-1", confirmed); err != nil {
		test.Fatalf("recursive delete with FIFO failed: %v", err)
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if len(remote.files) != 0 || len(remote.entries) != 0 {
		test.Fatalf("entries remained after delete: files=%v entries=%v", remote.files, remote.entries)
	}
	if remote.dirs["/workspace/dir"] || remote.dirs["/workspace/dir/sub"] {
		test.Fatalf("directories remained after delete: %v", remote.dirs)
	}
	removed := make(map[string]bool, len(remote.removed))
	for _, item := range remote.removed {
		removed[item] = true
	}
	for _, want := range []string{"/workspace/dir/keep.txt", "/workspace/dir/pipe", "/workspace/dir/sub/inner.txt", "/workspace/dir/sub/sock"} {
		if !removed[want] {
			test.Fatalf("expected %q to be unlinked, removed=%v", want, remote.removed)
		}
	}
	if len(remote.opened) != 0 {
		test.Fatalf("delete unexpectedly opened files: %v", remote.opened)
	}
}

func TestArchiveLstatRecheckSkipsSwappedFiles(test *testing.T) {
	cases := []struct {
		name         string
		lstatInfo    fs.FileInfo
		lstatErr     error
		wantSwapFile bool
	}{
		{name: "replaced by symlink", lstatInfo: fakeFileInfo{name: "swap.txt", mode: fs.ModeSymlink | 0777}},
		{name: "replaced by fifo", lstatInfo: fakeFileInfo{name: "swap.txt", mode: fs.ModeNamedPipe | 0600}},
		{name: "removed before open", lstatErr: fs.ErrNotExist},
		{name: "still regular", lstatInfo: fakeFileInfo{name: "swap.txt", mode: 0644}, wantSwapFile: true},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			remote := &archiveRecheckRemote{
				archiveErrorRemote: &archiveErrorRemote{
					dirItems: map[string][]fs.FileInfo{
						"/workspace/dir": {
							fakeFileInfo{name: "keep.txt", size: 2, mode: 0644},
							fakeFileInfo{name: "swap.txt", size: 5, mode: 0644},
						},
					},
					openFiles: map[string][]byte{
						"/workspace/dir/keep.txt": []byte("ok"),
						"/workspace/dir/swap.txt": []byte("value"),
					},
				},
				lstatInfos: map[string]fs.FileInfo{
					"/workspace/dir/keep.txt": fakeFileInfo{name: "keep.txt", size: 2, mode: 0644},
					"/workspace/dir/swap.txt": tc.lstatInfo,
				},
				lstatErrs: map[string]error{
					"/workspace/dir/swap.txt": tc.lstatErr,
				},
			}
			service := newUploadTestService(remote)
			defer service.Close()

			var zipped bytes.Buffer
			if err := service.Archive(context.Background(), "owner", "term-1", "/workspace/dir", func(string) io.Writer { return &zipped }); err != nil {
				test.Fatalf("Archive failed: %v", err)
			}
			reader, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
			if err != nil {
				test.Fatalf("invalid zip: %v", err)
			}
			names := make([]string, 0, len(reader.File))
			for _, file := range reader.File {
				names = append(names, file.Name)
			}
			want := []string{"dir/keep.txt"}
			if tc.wantSwapFile {
				want = append(want, "dir/swap.txt")
			}
			if strings.Join(names, ",") != strings.Join(want, ",") {
				test.Fatalf("unexpected archive entries: %v, want %v", names, want)
			}
			openedSwap := false
			for _, opened := range remote.opened {
				if opened == "/workspace/dir/swap.txt" {
					openedSwap = true
				}
			}
			if openedSwap != tc.wantSwapFile {
				test.Fatalf("swap.txt opened=%v, want %v (opened=%v)", openedSwap, tc.wantSwapFile, remote.opened)
			}
		})
	}
}
