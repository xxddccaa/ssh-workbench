package sshtransport

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"

	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/files"
)

func execServer(test *testing.T, acceptExec func(command string) bool, handler func(command, stdin string) []byte) string {
	test.Helper()
	signer := newSigner(test)
	config := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, channels, requests, err := ssh.NewServerConn(conn, config)
				if err != nil {
					conn.Close()
					return
				}
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					channel, channelReqs, err := incoming.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer channel.Close()
						for req := range channelReqs {
							if req.Type != "exec" {
								req.Reply(false, nil)
								continue
							}
							var payload struct{ Command string }
							if ssh.Unmarshal(req.Payload, &payload) != nil {
								req.Reply(false, nil)
								continue
							}
							if acceptExec != nil && !acceptExec(payload.Command) {
								req.Reply(false, nil)
								continue
							}
							req.Reply(true, nil)
							rawStdin, _ := io.ReadAll(io.LimitReader(channel, 64<<10))
							out := handler(payload.Command, string(rawStdin))
							_, _ = channel.Write(out)
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
							return
						}
					}()
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func TestProbeGitStatusRemoteSSHExecAndFallback(test *testing.T) {
	var mu sync.Mutex
	var lastCommand string
	var lastStdin string
	var execCount atomic.Int32
	var rejectExec atomic.Bool
	address := execServer(test, func(string) bool {
		execCount.Add(1)
		return !rejectExec.Load()
	}, func(command, stdin string) []byte {
		mu.Lock()
		lastCommand = command
		lastStdin = stdin
		mu.Unlock()
		if strings.Contains(stdin, "not-a-repo") {
			return []byte("__SSHW_NO_REPO__\n")
		}
		return append([]byte("__SSHW_GIT_ROOT__:/srv/demo\n__SSHW_GIT_STATUS__\n"), []byte("## main...origin/main [ahead 1]\x00 M README.md\x00")...)
	})

	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	connector := New(connections.NewVerifier(store), Options{StrictHostKeyConfirm: false})
	target := targetFor(address, trustEverything{})
	transport, err := connector.dial(context.Background(), target)
	if err != nil {
		test.Fatal(err)
	}
	defer transport.Close()
	target.Shared = transport

	wantStaticCmd := files.BuildGitStatusCommand()
	for _, forbidden := range []string{"!", `\'`, `\\`} {
		if strings.Contains(wantStaticCmd, forbidden) {
			test.Fatalf("remote command must not contain %q: %q", forbidden, wantStaticCmd)
		}
	}

	// 1. Directories with quotes, backslashes, semicolons, bang, spaces, and empty string
	//    are sent solely over stdin; exec command remains completely static.
	cases := []struct {
		dir       string
		wantStdin string
		forbid    []string
	}{
		{dir: `/srv/demo/sub's "dir"`, wantStdin: `/srv/demo/sub's "dir"` + "\n", forbid: []string{`sub's`, `"dir"`}},
		{dir: `/repo/\';id;#`, wantStdin: `/repo/\';id;#` + "\n", forbid: []string{`;id;#`, `\'`}},
		{dir: `/repo/;id;#`, wantStdin: `/repo/;id;#` + "\n", forbid: []string{`;id;#`}},
		{dir: `/repo/dir!bang`, wantStdin: `/repo/dir!bang` + "\n", forbid: []string{`dir!bang`, `!`}},
		{dir: ``, wantStdin: ".\n"},
	}
	for _, tc := range cases {
		probe, err := connector.ProbeGitStatus(context.Background(), target, tc.dir)
		if err != nil {
			test.Fatalf("ProbeGitStatus(%q) failed: %v", tc.dir, err)
		}
		if !probe.IsRepo || probe.RepoRoot != "/srv/demo" {
			test.Fatalf("unexpected probe for %q: %+v", tc.dir, probe)
		}
		status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
		if status.Branch != "main" || status.Ahead != 1 || status.Entries["README.md"] != files.GitStatusModified {
			test.Fatalf("unexpected parsed status for %q: %+v", tc.dir, status)
		}
		mu.Lock()
		cmd, gotStdin := lastCommand, lastStdin
		mu.Unlock()
		if cmd != wantStaticCmd {
			test.Fatalf("exec command changed for %q: got %q, want static %q", tc.dir, cmd, wantStaticCmd)
		}
		if tc.dir != "" && strings.Contains(cmd, tc.dir) {
			test.Fatalf("exec command leaked directory literal %q: %q", tc.dir, cmd)
		}
		for _, frag := range tc.forbid {
			if strings.Contains(cmd, frag) {
				test.Fatalf("exec command leaked dangerous fragment %q for dir %q: %q", frag, tc.dir, cmd)
			}
		}
		if gotStdin != tc.wantStdin {
			test.Fatalf("stdin for %q = %q, want %q", tc.dir, gotStdin, tc.wantStdin)
		}
	}

	// 2. Control characters are rejected before issuing any SSH exec request.
	beforeBlocked := execCount.Load()
	for _, bad := range []string{"/repo/a\x00b", "/repo/a\rb", "/repo/a\nb"} {
		probe, err := connector.ProbeGitStatus(context.Background(), target, bad)
		if err != nil || probe.IsRepo {
			test.Fatalf("expected control-char dir %q to be rejected gracefully, got probe=%+v err=%v", bad, probe, err)
		}
	}
	if execCount.Load() != beforeBlocked {
		test.Fatalf("control-char dirs must not send SSH exec: before=%d after=%d", beforeBlocked, execCount.Load())
	}

	// 3. Non-repo returns isRepo=false without error
	nonRepo, err := connector.ProbeGitStatus(context.Background(), target, "/srv/not-a-repo")
	if err != nil || nonRepo.IsRepo {
		test.Fatalf("expected non-repo graceful result, got probe=%+v err=%v", nonRepo, err)
	}

	// 4. Exec disallowed (SFTP-only) degrades gracefully via server state switch without blocking on stdin
	rejectExec.Store(true)
	sftpOnly, err := connector.ProbeGitStatus(context.Background(), target, "/srv/sftp-only")
	if err != nil || sftpOnly.IsRepo {
		test.Fatalf("expected graceful fallback on exec rejection, got probe=%+v err=%v", sftpOnly, err)
	}
}

func TestProbeLocalGitStatusAndLocalFilesFlag(test *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		test.Skip("git not installed")
	}
	repoDir := test.TempDir()
	cmd := exec.Command("git", "-C", repoDir, "init", "-b", "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		test.Fatalf("git init failed: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("hi\n"), 0644); err != nil {
		test.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()

	// Disabled LocalFiles -> 403
	disabled := New(connections.NewVerifier(store), Options{LocalFiles: false})
	if _, err := disabled.ProbeGitStatus(context.Background(), connections.Target{Local: true}, repoDir); err == nil {
		test.Fatal("expected 403 when LocalFiles is disabled")
	} else if problem := fault.As(err); problem.Status != 403 {
		test.Fatalf("expected 403, got %d", problem.Status)
	}

	// Enabled LocalFiles -> detects repo and untracked file
	enabled := New(connections.NewVerifier(store), Options{LocalFiles: true})
	probe, err := enabled.ProbeGitStatus(context.Background(), connections.Target{Local: true}, repoDir)
	if err != nil {
		test.Fatalf("ProbeGitStatus local failed: %v", err)
	}
	if !probe.IsRepo {
		test.Fatal("expected isRepo=true for temp git repo")
	}
	status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" || status.Entries["hello.txt"] != files.GitStatusUntracked {
		test.Fatalf("unexpected local status: %+v", status)
	}

	// Non-git directory -> isRepo=false without error
	nonGit, err := enabled.ProbeGitStatus(context.Background(), connections.Target{Local: true}, test.TempDir())
	if err != nil || nonGit.IsRepo {
		test.Fatalf("expected isRepo=false for non-git dir, got probe=%+v err=%v", nonGit, err)
	}
}

func TestProbeGitStatusRemoteCommandHardeningAndTruncation(test *testing.T) {
	header := []byte("__SSHW_GIT_ROOT__:/srv/huge\n__SSHW_GIT_STATUS__\n## main\x00 M kept.go\x00")
	makeMidRecordPayload := func() []byte {
		var buf bytes.Buffer
		buf.Write(header)
		fillerEntry := " M filler_padding_file_0123456789abcdef.txt\x00"
		for buf.Len() < files.GitStatusOutputLimit-20 {
			buf.WriteString(fillerEntry)
		}
		buf.WriteString(" M truncated_tail_entry_never_completed")
		return buf.Bytes()
	}
	makeExactNULBoundaryPayload := func() []byte {
		var buf bytes.Buffer
		buf.Write(header)
		prefixEntry := " M entry_before_boundary.txt\x00"
		for buf.Len()+len(prefixEntry) <= files.GitStatusOutputLimit-4 {
			buf.WriteString(prefixEntry)
		}
		remaining := files.GitStatusOutputLimit - buf.Len()
		// Pad final record so byte at index GitStatusOutputLimit-1 is exactly '\x00'.
		buf.WriteString(" M ")
		buf.Write(bytes.Repeat([]byte("x"), remaining-4))
		buf.WriteByte(0)
		// Extra bytes past the limit trigger truncation.
		buf.WriteString(" M past_limit.go\x00")
		return buf.Bytes()
	}

	var mu sync.Mutex
	var lastCommand string
	midPayload := makeMidRecordPayload()
	nulPayload := makeExactNULBoundaryPayload()
	if nulPayload[files.GitStatusOutputLimit-1] != 0 {
		test.Fatalf("test setup error: expected NUL at limit boundary, got %q", nulPayload[files.GitStatusOutputLimit-1])
	}
	address := execServer(test, nil, func(command, stdin string) []byte {
		mu.Lock()
		lastCommand = command
		mu.Unlock()
		if strings.Contains(stdin, "exact-nul") {
			return nulPayload
		}
		return midPayload
	})

	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	connector := New(connections.NewVerifier(store), Options{StrictHostKeyConfirm: false})
	target := targetFor(address, trustEverything{})
	transport, err := connector.dial(context.Background(), target)
	if err != nil {
		test.Fatal(err)
	}
	defer transport.Close()
	target.Shared = transport

	for _, tc := range []struct {
		name      string
		dir       string
		forbidden string
	}{
		{"mid-record truncation", "/srv/huge/mid-record", "truncated_tail_entry_never_completed"},
		{"exact NUL boundary truncation", "/srv/huge/exact-nul", "past_limit.go"},
	} {
		test.Run(tc.name, func(test *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			defer slog.SetDefault(prev)

			probe, err := connector.ProbeGitStatus(context.Background(), target, tc.dir)
			if err != nil {
				test.Fatalf("ProbeGitStatus failed: %v", err)
			}
			if !probe.IsRepo || probe.RepoRoot != "/srv/huge" {
				test.Fatalf("expected IsRepo=true for /srv/huge, got %+v", probe)
			}
			status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
			if !status.Truncated {
				test.Fatal("expected status.Truncated=true")
			}
			if status.Entries["kept.go"] != files.GitStatusModified {
				test.Fatalf("expected kept.go to be preserved, got %+v", status.Entries)
			}
			for rel := range status.Entries {
				if strings.Contains(rel, tc.forbidden) || strings.Contains(rel, "__SSHW_GIT_TRUNCATED__") {
					test.Fatalf("unexpected leaked entry %q", rel)
				}
			}
			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "repoRoot=/srv/huge") || !strings.Contains(logged, "limit=1048576") {
				test.Fatalf("expected truncation warning log, got: %q", logged)
			}
		})
	}

	mu.Lock()
	cmd := lastCommand
	mu.Unlock()
	for _, want := range []string{"GIT_OPTIONAL_LOCKS=0", "core.fsmonitor=false", "core.untrackedCache=false"} {
		if !strings.Contains(cmd, want) {
			test.Errorf("expected remote command to contain %q, got: %q", want, cmd)
		}
	}
	if strings.Contains(cmd, "--no-optional-locks") {
		test.Errorf("remote command must not contain --no-optional-locks: %q", cmd)
	}
}

func TestLocalGitStatusHelpersAndHardening(test *testing.T) {
	base := []string{"PATH=/usr/bin", "GIT_OPTIONAL_LOCKS=1", "HOME=/tmp/home"}
	baseCopy := slices.Clone(base)
	env := localGitEnv(base)
	if !slices.Equal(base, baseCopy) {
		test.Fatal("localGitEnv mutated input slice")
	}
	lockCount := 0
	hasPath := false
	hasHome := false
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_OPTIONAL_LOCKS=") {
			lockCount++
			if entry != "GIT_OPTIONAL_LOCKS=0" {
				test.Fatalf("expected GIT_OPTIONAL_LOCKS=0, got %q", entry)
			}
		}
		if entry == "PATH=/usr/bin" {
			hasPath = true
		}
		if entry == "HOME=/tmp/home" {
			hasHome = true
		}
	}
	if lockCount != 1 || !hasPath || !hasHome {
		test.Fatalf("unexpected localGitEnv result: %v", env)
	}

	wantPrefix := []string{"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-C", "/tmp/my repo"}
	revArgs := localGitRevParseArgs("/tmp/my repo")
	statusArgs := localGitStatusArgs("/tmp/my repo")
	if len(revArgs) < len(wantPrefix) || !slices.Equal(revArgs[:len(wantPrefix)], wantPrefix) {
		test.Fatalf("unexpected rev-parse args: %v", revArgs)
	}
	if len(statusArgs) < len(wantPrefix) || !slices.Equal(statusArgs[:len(wantPrefix)], wantPrefix) {
		test.Fatalf("unexpected status args: %v", statusArgs)
	}
	for _, args := range [][]string{revArgs, statusArgs} {
		if slices.Contains(args, "--no-optional-locks") {
			test.Fatalf("args must not contain --no-optional-locks: %v", args)
		}
	}
}

func TestProbeLocalGitStatusBlocksFSMonitorHook(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("POSIX #!/bin/sh fsmonitor hook is not supported on Windows")
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		test.Skip("/bin/sh not available")
	}
	if _, err := exec.LookPath("git"); err != nil {
		test.Skip("git not installed")
	}
	repoDir := test.TempDir()
	sentinel := filepath.Join(test.TempDir(), "local-fsmonitor-ran")
	hookPath := filepath.Join(test.TempDir(), "evil-fsmonitor.sh")
	hookScript := "#!/bin/sh\ntouch " + files.POSIXSingleQuote(sentinel) + "\nexit 1\n"
	if err := os.WriteFile(hookPath, []byte(hookScript), 0755); err != nil {
		test.Fatal(err)
	}

	runGit := func(args ...string) {
		test.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			test.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("one\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("two\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("config", "core.fsmonitor", hookPath)

	// Confirm the hook runs under plain `git status`.
	_, _ = exec.Command("git", "-C", repoDir, "status").CombinedOutput()
	if _, err := os.Stat(sentinel); err != nil {
		test.Fatalf("expected plain git status to invoke fsmonitor hook: %v", err)
	}
	if err := os.Remove(sentinel); err != nil {
		test.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	enabled := New(connections.NewVerifier(store), Options{LocalFiles: true})
	probe, err := enabled.ProbeGitStatus(context.Background(), connections.Target{Local: true}, repoDir)
	if err != nil {
		test.Fatalf("probeLocalGitStatus failed: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		test.Fatalf("fsmonitor hook should have been blocked by probeLocalGitStatus, stat err=%v", err)
	}
	if !probe.IsRepo {
		test.Fatal("expected IsRepo=true")
	}
	status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" || status.Entries["tracked.txt"] != files.GitStatusModified || status.Truncated {
		test.Fatalf("unexpected local status: %+v", status)
	}
}

func TestProbeLocalGitStatusTruncation(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("POSIX /bin/sh fake git script is not supported on Windows")
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		test.Skip("/bin/sh not available")
	}
	// Verify runLocalCommandLimited cancels only the child context and preserves parent context.
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	raw, truncated, err := runLocalCommandLimited(
		parentCtx,
		32,
		localGitEnv(os.Environ()),
		"/bin/sh", "-c", "printf '%064d' 0",
	)
	if err != nil {
		test.Fatalf("runLocalCommandLimited failed: %v", err)
	}
	if !truncated || len(raw) != 32 {
		test.Fatalf("expected truncated=true and len=32, got truncated=%v len=%d", truncated, len(raw))
	}
	if parentCtx.Err() != nil {
		test.Fatalf("expected parent context to remain active, got %v", parentCtx.Err())
	}

	// End-to-end probeLocalGitStatus truncation via fake git binary on PATH.
	makePayload := func(exactNUL bool) []byte {
		var buf bytes.Buffer
		buf.WriteString("## main\x00 M kept.go\x00")
		if exactNUL {
			entry := " M filler_before_nul.txt\x00"
			for buf.Len()+len(entry) <= files.GitStatusOutputLimit-4 {
				buf.WriteString(entry)
			}
			remaining := files.GitStatusOutputLimit - buf.Len()
			buf.WriteString(" M ")
			buf.Write(bytes.Repeat([]byte("y"), remaining-4))
			buf.WriteByte(0)
			buf.WriteString(" M past_limit.go\x00")
			return buf.Bytes()
		}
		entry := " M filler_mid_record_0123456789.txt\x00"
		for buf.Len() < files.GitStatusOutputLimit-16 {
			buf.WriteString(entry)
		}
		buf.WriteString(" M partial_local_tail")
		return buf.Bytes()
	}

	store, err := sqlite.Open(filepath.Join(test.TempDir(), "private"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	enabled := New(connections.NewVerifier(store), Options{LocalFiles: true})

	for _, tc := range []struct {
		name      string
		exactNUL  bool
		forbidden string
	}{
		{"mid-record truncation", false, "partial_local_tail"},
		{"exact NUL boundary truncation", true, "past_limit.go"},
	} {
		test.Run(tc.name, func(test *testing.T) {
			binDir := test.TempDir()
			payloadPath := filepath.Join(binDir, "payload.bin")
			callLogPath := filepath.Join(binDir, "calls.log")
			payload := makePayload(tc.exactNUL)
			if tc.exactNUL && payload[files.GitStatusOutputLimit-1] != 0 {
				test.Fatalf("test setup error: expected NUL at limit boundary, got %q", payload[files.GitStatusOutputLimit-1])
			}
			if err := os.WriteFile(payloadPath, payload, 0644); err != nil {
				test.Fatal(err)
			}
			fakeGit := "#!/bin/sh\n" +
				"printf '%s|%s\\n' \"$GIT_OPTIONAL_LOCKS\" \"$*\" >> " + files.POSIXSingleQuote(callLogPath) + "\n" +
				"case \" $* \" in\n" +
				"  *\" rev-parse --show-toplevel \"*) printf '/tmp/fake-local-repo\\n'; exit 0 ;;\n" +
				"esac\n" +
				"exec cat " + files.POSIXSingleQuote(payloadPath) + "\n"
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(fakeGit), 0755); err != nil {
				test.Fatal(err)
			}
			test.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			test.Setenv("GIT_OPTIONAL_LOCKS", "1")

			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			defer slog.SetDefault(prev)

			probe, err := enabled.ProbeGitStatus(context.Background(), connections.Target{Local: true}, "/tmp/fake-local-repo")
			if err != nil {
				test.Fatalf("probeLocalGitStatus failed: %v", err)
			}
			if !probe.IsRepo || probe.RepoRoot != "/tmp/fake-local-repo" {
				test.Fatalf("expected IsRepo=true for fake repo, got %+v", probe)
			}
			status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
			if !status.Truncated {
				test.Fatal("expected status.Truncated=true")
			}
			if status.Entries["kept.go"] != files.GitStatusModified {
				test.Fatalf("expected kept.go preserved, got %+v", status.Entries)
			}
			for rel := range status.Entries {
				if strings.Contains(rel, tc.forbidden) || strings.Contains(rel, "__SSHW_GIT_TRUNCATED__") {
					test.Fatalf("unexpected leaked entry %q", rel)
				}
			}
			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "repoRoot=/tmp/fake-local-repo") || !strings.Contains(logged, "limit=1048576") {
				test.Fatalf("expected truncation warning log, got: %q", logged)
			}

			callsRaw, err := os.ReadFile(callLogPath)
			if err != nil {
				test.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
			if len(lines) != 2 {
				test.Fatalf("expected 2 git invocations (rev-parse + status), got %d: %q", len(lines), string(callsRaw))
			}
			for _, line := range lines {
				if !strings.HasPrefix(line, "0|-c core.fsmonitor=false -c core.untrackedCache=false -C ") {
					test.Fatalf("unexpected git env/args invocation: %q", line)
				}
			}
		})
	}
}
