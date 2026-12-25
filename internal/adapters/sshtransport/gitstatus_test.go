package sshtransport

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"sshworkbench/internal/adapters/sqlite"
	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/files"
)

func execServer(test *testing.T, handler func(command string) (stdout []byte, accept bool)) string {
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
							out, accept := handler(payload.Command)
							req.Reply(accept, nil)
							if accept {
								_, _ = channel.Write(out)
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
								return
							}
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
	address := execServer(test, func(command string) ([]byte, bool) {
		mu.Lock()
		lastCommand = command
		mu.Unlock()
		if strings.Contains(command, "sftp-only") {
			return nil, false
		}
		if strings.Contains(command, "not-a-repo") {
			return []byte("__SSHW_NO_REPO__\n"), true
		}
		out := append([]byte("__SSHW_GIT_ROOT__:/srv/demo\n__SSHW_GIT_STATUS__\n"), []byte("## main...origin/main [ahead 1]\x00 M README.md\x00")...)
		return out, true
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

	// 1. Repo with spaces and single quote in path
	dirWithQuotes := `/srv/demo/sub's dir`
	probe, err := connector.ProbeGitStatus(context.Background(), target, dirWithQuotes)
	if err != nil {
		test.Fatalf("ProbeGitStatus failed: %v", err)
	}
	if !probe.IsRepo || probe.RepoRoot != "/srv/demo" {
		test.Fatalf("unexpected probe: %+v", probe)
	}
	status := files.ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" || status.Ahead != 1 || status.Entries["README.md"] != files.GitStatusModified {
		test.Fatalf("unexpected parsed status: %+v", status)
	}
	mu.Lock()
	cmd := lastCommand
	mu.Unlock()
	if !strings.HasSuffix(cmd, " _ "+files.POSIXSingleQuote(dirWithQuotes)) {
		test.Fatalf("expected safely POSIX-quoted command, got: %q", cmd)
	}

	// 2. Non-repo returns isRepo=false without error
	nonRepo, err := connector.ProbeGitStatus(context.Background(), target, "/srv/not-a-repo")
	if err != nil || nonRepo.IsRepo {
		test.Fatalf("expected non-repo graceful result, got probe=%+v err=%v", nonRepo, err)
	}

	// 3. Exec disallowed (SFTP-only) degrades gracefully without error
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
