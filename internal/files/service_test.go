package files

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"sync/atomic"
	"testing"
	"time"

	"sshworkbench/internal/connections"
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
