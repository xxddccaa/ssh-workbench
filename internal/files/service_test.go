package files

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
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
func (m *mockRemote) Create(string) (io.WriteCloser, error)           { return nil, errors.New("unused") }
func (m *mockRemote) Rename(string, string) error                     { return nil }
func (m *mockRemote) Replace(string, string) error                    { return nil }
func (m *mockRemote) Remove(string) error                             { return nil }
func (m *mockRemote) RemoveDirectory(string) error                    { return nil }
func (m *mockRemote) Mkdir(string) error                              { return nil }
func (m *mockRemote) Chmod(string, fs.FileMode) error                 { return nil }
func (m *mockRemote) PreserveAttributes(string, fs.FileInfo) error    { return nil }
func (m *mockRemote) Close() error                                    { m.closed.Store(true); return nil }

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
