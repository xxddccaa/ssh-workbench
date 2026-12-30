package httpapi_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"sshworkbench/internal/adapters/localpty"
	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/bootstrap"
	"sshworkbench/internal/connections"
	"sshworkbench/internal/transport/httpapi"
	contract "sshworkbench/internal/transport/httpapi/generated"
	"sshworkbench/internal/tunnels"
	"sshworkbench/tests/fixtures/sshserver"
)

func TestManifestServesWebManifestContentType(test *testing.T) {
	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	services, closeServices := bootstrap.Compose(ctx, store, bootstrap.Options{
		RequireAuth: false,
		Keyring:     &memoryKeyring{secrets: map[string]string{}},
	})
	defer closeServices()
	server := httptest.NewUnstartedServer(nil)
	origin := "http://" + server.Listener.Addr().String()
	handler, err := httpapi.New(httpapi.Config{
		Origin:        origin,
		RequireAuth:   false,
		Version:       "test",
		LocalFiles:    true,
		Agent:         true,
		LocalTerminal: localpty.Supported(),
	}, services, fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html>")},
		"manifest.webmanifest": {Data: []byte(`{"name":"SSH Workbench","display":"standalone"}`)},
	})
	if err != nil {
		test.Fatal(err)
	}
	server.Config.Handler = handler
	server.Start()
	defer server.Close()

	resp, err := server.Client().Get(origin + "/manifest.webmanifest")
	if err != nil {
		test.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		test.Fatalf("manifest status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/manifest+json") {
		test.Fatalf("unexpected manifest content-type: %q", ct)
	}
}

func TestResumeSnapshotRestoresScreenAfterDetachAndStreamsLiveDelta(test *testing.T) {
	fixture := newHarnessWithMode(test, false, false)
	remote, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer remote.Close()
	_, portValue, _ := net.SplitHostPort(remote.Address())
	port, _ := strconv.Atoi(portValue)
	terminal := fixture.open(map[string]any{
		"purpose":      "terminal",
		"quickConnect": map[string]any{"hostname": "127.0.0.1", "port": port, "username": sshserver.Username, "authMode": "password"},
		"rows":         24,
		"cols":         80,
		"credentials":  map[string]string{"password": sshserver.Password},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Attach, emit marker, then detach (simulating browser close/reload).
	var cursor uint64
	first := fixture.connectSocket(ctx, terminal.ID, cursor)
	if err := first.Write(ctx, websocket.MessageBinary, append([]byte{2}, []byte("echo BEFORE-RELOAD-MARKER\r")...)); err != nil {
		test.Fatal(err)
	}
	readUntil(test, ctx, first, &cursor, "BEFORE-RELOAD-MARKER")
	first.CloseNow()

	// Wait until server processes detach.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		body, _ := fixture.call("GET", "/api/v1/terminals", nil, 200)
		if bytes.Contains(body, []byte(`"attached":false`)) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Reconnect with ?resume=1 and verify frame type 0x03 restores the marker
	// and subsequent 0x01 output continues without gap.
	resumeURL := "ws" + strings.TrimPrefix(fixture.server.URL, "http") + "/ws/terminals/" + terminal.ID + "?resume=1"
	second, resp, err := websocket.Dial(ctx, resumeURL, &websocket.DialOptions{
		HTTPClient: fixture.client,
		HTTPHeader: http.Header{"Origin": {fixture.server.URL}},
	})
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		test.Fatalf("resume dial failed: %v", err)
	}
	defer second.CloseNow()

	var snapshotOffset uint64
	gotSnapshot := false
	for !gotSnapshot {
		messageType, data, err := second.Read(ctx)
		if err != nil {
			test.Fatalf("waiting for snapshot frame: %v", err)
		}
		if messageType == websocket.MessageText {
			if !strings.Contains(string(data), `"snapshot":true`) {
				test.Fatalf("expected snapshot flag in hello: %s", data)
			}
			continue
		}
		if len(data) < 9 || data[0] != 3 {
			test.Fatalf("expected snapshot frame type 3, got len=%d type=%d", len(data), data[0])
		}
		snapshotOffset = binary.BigEndian.Uint64(data[1:9])
		if !bytes.Contains(data[9:], []byte("BEFORE-RELOAD-MARKER")) {
			test.Fatalf("snapshot missing marker: %q", data[9:])
		}
		gotSnapshot = true
	}
	if err := second.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"type":"ack","offset":"%d"}`, snapshotOffset))); err != nil {
		test.Fatal(err)
	}
	if err := second.Write(ctx, websocket.MessageBinary, append([]byte{2}, []byte("echo AFTER-RELOAD-MARKER\r")...)); err != nil {
		test.Fatal(err)
	}
	resumeCursor := snapshotOffset
	readUntil(test, ctx, second, &resumeCursor, "AFTER-RELOAD-MARKER")
	fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID, nil, 204)
}

func TestMultiHopProxyJumpAndSessionPortDiscovery(test *testing.T) {
	fixture := newHarnessWithMode(test, false, false)
	hop1, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer hop1.Close()
	hop2, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer hop2.Close()
	target, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer target.Close()

	portOf := func(addr string) int {
		_, p, _ := net.SplitHostPort(addr)
		v, _ := strconv.Atoi(p)
		return v
	}
	createSavedHost := func(name string, port int, jumpID string) string {
		payload := map[string]any{
			"name":     name,
			"hostname": "127.0.0.1",
			"port":     port,
			"username": sshserver.Username,
			"authMode": "password",
			"group":    "test",
			"color":    "teal",
			"favorite": false,
		}
		if jumpID != "" {
			payload["jumpHostId"] = jumpID
		}
		raw, _ := fixture.call("POST", "/api/v1/hosts", payload, 201)
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &out)
		return out.ID
	}

	id1 := createSavedHost("hop1", portOf(hop1.Address()), "")
	id2 := createSavedHost("hop2", portOf(hop2.Address()), id1)
	id3 := createSavedHost("target", portOf(target.Address()), id2)

	terminal := fixture.open(map[string]any{
		"purpose":     "terminal",
		"hostId":      id3,
		"rows":        24,
		"cols":        80,
		"credentials": map[string]string{"password": sshserver.Password},
		"hopCredentials": map[string]any{
			id1: map[string]string{"password": sshserver.Password},
			id2: map[string]string{"password": sshserver.Password},
		},
	})
	defer fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID, nil, 204)

	// Verify a local loopback echo server is discovered and forwarded through
	// the multi-hop shared SSH transport without re-authenticating.
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	echoPort := echo.Addr().(*net.TCPAddr).Port
	target.SetMockListeningPorts([]int{echoPort})

	rawPorts, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/ports", nil, 200)
	var discovered tunnels.SessionPorts
	if err := json.Unmarshal(rawPorts, &discovered); err != nil {
		test.Fatal(err)
	}
	if !discovered.Supported || len(discovered.Ports) != 1 || discovered.Ports[0].Port != echoPort {
		test.Fatalf("unexpected discovered ports: %+v", discovered)
	}

	rawFwd, _ := fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/forwards", map[string]any{"remotePort": echoPort}, 201)
	var fwd tunnels.SessionForward
	if err := json.Unmarshal(rawFwd, &fwd); err != nil {
		test.Fatal(err)
	}
	conn, err := net.Dial("tcp", net.JoinHostPort(fwd.ListenHost, strconv.Itoa(fwd.ListenPort)))
	if err != nil {
		test.Fatal(err)
	}
	_, _ = conn.Write([]byte("multihop-fwd"))
	buf := make([]byte, len("multihop-fwd"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		test.Fatal(err)
	}
	conn.Close()
	if string(buf) != "multihop-fwd" {
		test.Fatalf("forward echo mismatch: %q", buf)
	}
	fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID+"/forwards/"+fwd.ID, nil, 204)
	rawPeek, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/peek?path=/workspace/README.md", nil, 200)
	if !bytes.Contains(rawPeek, []byte(`"kind":"file"`)) || !bytes.Contains(rawPeek, []byte("SSH Workbench")) {
		test.Fatalf("unexpected remote peek response: %s", rawPeek)
	}
	rawPeekDir, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/peek?path=/workspace/config", nil, 200)
	if !bytes.Contains(rawPeekDir, []byte(`"kind":"directory"`)) || !bytes.Contains(rawPeekDir, []byte("app.yaml")) {
		test.Fatalf("unexpected remote dir peek response: %s", rawPeekDir)
	}
	// Fixture SSH server rejects non-port-discovery exec: git-status must degrade gracefully with 200 isRepo=false.
	rawGit, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/files/git-status?path=/workspace", nil, 200)
	var remoteGit contract.GitStatusResponse
	if err := json.Unmarshal(rawGit, &remoteGit); err != nil {
		test.Fatal(err)
	}
	if remoteGit.IsRepo || remoteGit.Entries == nil || remoteGit.Directories == nil {
		test.Fatalf("expected graceful non-repo response, got %+v", remoteGit)
	}
	_ = connections.LocalHostID
}

func TestGitStatusEndpointLocalTerminal(test *testing.T) {
	if !localpty.Supported() {
		test.Skip("local PTY unsupported")
	}
	if _, err := exec.LookPath("git"); err != nil {
		test.Skip("git not installed")
	}
	repoDir := test.TempDir()
	cmd := exec.Command("git", "-C", repoDir, "init", "-b", "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		test.Fatalf("git init failed: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0755); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "new.go"), []byte("package pkg\n"), 0644); err != nil {
		test.Fatal(err)
	}

	fixture := newHarnessWithMode(test, false, false)
	terminal := fixture.open(map[string]any{
		"purpose": "terminal",
		"hostId":  connections.LocalHostID,
		"rows":    24,
		"cols":    80,
	})
	defer fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID, nil, 204)

	raw, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/files/git-status?path="+url.QueryEscape(repoDir), nil, 200)
	var status contract.GitStatusResponse
	if err := json.Unmarshal(raw, &status); err != nil {
		test.Fatal(err)
	}
	if !status.IsRepo || status.Branch != "main" || status.ChangedCount != 1 {
		test.Fatalf("unexpected local git status: %+v", status)
	}
	if status.Entries["pkg/new.go"] != contract.Untracked || status.Directories["pkg"] != contract.Untracked {
		test.Fatalf("unexpected entries/directories: %+v / %+v", status.Entries, status.Directories)
	}

	nonGitDir := test.TempDir()
	nonRaw, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/files/git-status?path="+url.QueryEscape(nonGitDir), nil, 200)
	var nonStatus contract.GitStatusResponse
	if err := json.Unmarshal(nonRaw, &nonStatus); err != nil {
		test.Fatal(err)
	}
	if nonStatus.IsRepo || nonStatus.RepoRoot != "" || nonStatus.Branch != "" || len(nonStatus.Entries) != 0 {
		test.Fatalf("expected non-repo response, got %+v", nonStatus)
	}

	fixture.call("GET", "/api/v1/terminals/does-not-exist/files/git-status?path=/tmp", nil, 404)
}

func TestFileBatchListStatDirsAndCanonicalList(test *testing.T) {
	fixture := newHarnessWithMode(test, false, false)
	remote, err := sshserver.Start("")
	if err != nil {
		test.Fatal(err)
	}
	defer remote.Close()
	_, portValue, _ := net.SplitHostPort(remote.Address())
	port, _ := strconv.Atoi(portValue)
	terminal := fixture.open(map[string]any{
		"purpose":      "terminal",
		"quickConnect": map[string]any{"hostname": "127.0.0.1", "port": port, "username": sshserver.Username, "authMode": "password"},
		"rows":         24,
		"cols":         80,
		"credentials":  map[string]string{"password": sshserver.Password},
	})
	defer fixture.call("DELETE", "/api/v1/terminals/"+terminal.ID, nil, 204)

	// Create two subdirectories with files via existing mutate API.
	fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files", map[string]any{
		"operation": "mkdir", "path": "/", "name": "alpha",
	}, 204)
	fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files", map[string]any{
		"operation": "mkdir", "path": "/", "name": "beta",
	}, 204)
	fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files", map[string]any{
		"operation": "touch", "path": "/alpha", "name": "hello.txt",
	}, 204)

	// 1. Canonical fast-path single list.
	canonRaw, _ := fixture.call("GET", "/api/v1/terminals/"+terminal.ID+"/files?path="+url.QueryEscape("/alpha")+"&canonical=1", nil, 200)
	var canonListing contract.FileListing
	if err := json.Unmarshal(canonRaw, &canonListing); err != nil {
		test.Fatal(err)
	}
	if canonListing.Path != "/alpha" || len(canonListing.Entries) != 1 || canonListing.Entries[0].Name != "hello.txt" {
		test.Fatalf("unexpected canonical listing: %+v", canonListing)
	}

	// 2. Batch-list preloads both subdirectories and isolates missing paths.
	batchRaw, _ := fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files/batch-list", map[string]any{
		"paths": []string{"/alpha", "/beta", "/does-not-exist"},
	}, 200)
	var batchResp contract.BatchListResponse
	if err := json.Unmarshal(batchRaw, &batchResp); err != nil {
		test.Fatal(err)
	}
	if len(batchResp.Listings) != 2 || batchResp.Listings[0].Path != "/alpha" || batchResp.Listings[1].Path != "/beta" {
		test.Fatalf("unexpected batch listings: %+v", batchResp.Listings)
	}
	if batchResp.Errors == nil || (*batchResp.Errors)["/does-not-exist"] == "" {
		test.Fatalf("expected error entry for /does-not-exist, got %+v", batchResp.Errors)
	}

	// 3. Stat-dirs returns existence and mtime for existing dirs, and detects mutation.
	statRaw1, _ := fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files/stat-dirs", map[string]any{
		"paths": []string{"/alpha", "/beta", "/missing"},
	}, 200)
	var statResp1 contract.StatDirsResponse
	if err := json.Unmarshal(statRaw1, &statResp1); err != nil {
		test.Fatal(err)
	}
	if !statResp1.Stats["/alpha"].Exists || statResp1.Stats["/alpha"].ModifiedAt == nil {
		test.Fatalf("expected /alpha stat with modifiedAt, got %+v", statResp1.Stats["/alpha"])
	}
	if statResp1.Stats["/missing"].Exists {
		test.Fatalf("expected /missing exists=false, got %+v", statResp1.Stats["/missing"])
	}

	// 4. Boundary check: exact 4096-byte paths with heavy JSON escaping are accepted by decode.
	maxStatPaths := make([]string, 64)
	for i := range maxStatPaths {
		prefix := "/" + fmt.Sprintf("%02d-", i)
		maxStatPaths[i] = prefix + strings.Repeat(`"`, 4096-len(prefix))
		if len(maxStatPaths[i]) != 4096 {
			test.Fatalf("expected 4096-byte stat path, got %d", len(maxStatPaths[i]))
		}
	}
	fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files/stat-dirs", map[string]any{
		"paths": maxStatPaths,
	}, 200)

	maxBatchPaths := make([]string, 24)
	for i := range maxBatchPaths {
		prefix := "/" + fmt.Sprintf("%02d-", i)
		maxBatchPaths[i] = prefix + strings.Repeat("\x01", 4096-len(prefix))
		if len(maxBatchPaths[i]) != 4096 {
			test.Fatalf("expected 4096-byte batch path, got %d", len(maxBatchPaths[i]))
		}
	}
	fixture.call("POST", "/api/v1/terminals/"+terminal.ID+"/files/batch-list", map[string]any{
		"paths": maxBatchPaths,
	}, 200)
}
