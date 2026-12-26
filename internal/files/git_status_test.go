package files

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
)

func TestParseGitPorcelainZFullMatrix(test *testing.T) {
	// NUL-delimited porcelain=v1 -z -b -uall --ignored=matching payload covering:
	// branch ahead/behind, modified, added, untracked, deleted, renamed (2 NUL fields),
	// conflict (UU/AA/UD), ignored file & ignored dir, spaces, Chinese, special chars.
	payload := strings.Join([]string{
		"## feature/git-ui...origin/feature/git-ui [ahead 3, behind 2]",
		" M src/app.go",
		"A  src/new_feature.go",
		"?? src/untracked file.ts",
		" D docs/old readme.md",
		"R  src/重命名 后.go",
		"src/重命名 前.go",
		"UU pkg/conflict/merge.go",
		"AA pkg/conflict/both_added.go",
		"!! dist/",
		"!! src/debug.log",
		"MM web/components/按钮 & 图标.tsx",
		"AM pkg/staged_then_edited.go",
		"",
	}, "\x00")

	got := ParseGitPorcelainZ("/workspace/project/", []byte(payload))

	if !got.IsRepo {
		test.Fatal("expected isRepo=true")
	}
	if got.RepoRoot != "/workspace/project" {
		test.Fatalf("repoRoot = %q, want /workspace/project", got.RepoRoot)
	}
	if got.Branch != "feature/git-ui" || got.Detached {
		test.Fatalf("branch = %q detached=%v", got.Branch, got.Detached)
	}
	if got.Ahead != 3 || got.Behind != 2 {
		test.Fatalf("ahead=%d behind=%d, want 3/2", got.Ahead, got.Behind)
	}

	wantEntries := map[string]GitFileStatus{
		"src/app.go":                   GitStatusModified,
		"src/new_feature.go":           GitStatusAdded,
		"src/untracked file.ts":        GitStatusUntracked,
		"docs/old readme.md":           GitStatusDeleted,
		"src/重命名 后.go":                GitStatusRenamed,
		"pkg/conflict/merge.go":        GitStatusConflict,
		"pkg/conflict/both_added.go":   GitStatusConflict,
		"dist":                         GitStatusIgnored,
		"src/debug.log":                GitStatusIgnored,
		"web/components/按钮 & 图标.tsx":   GitStatusModified,
		"pkg/staged_then_edited.go":    GitStatusModified,
	}
	if len(got.Entries) != len(wantEntries) {
		test.Fatalf("entries len = %d (%v), want %d", len(got.Entries), got.Entries, len(wantEntries))
	}
	for rel, want := range wantEntries {
		if got.Entries[rel] != want {
			test.Errorf("entries[%q] = %q, want %q", rel, got.Entries[rel], want)
		}
	}
	if _, leaked := got.Entries["src/重命名 前.go"]; leaked {
		test.Fatal("rename source path leaked as separate status entry")
	}

	// ChangedCount excludes ignored entries (dist and src/debug.log).
	if got.ChangedCount != 9 {
		test.Fatalf("changedCount = %d, want 9", got.ChangedCount)
	}

	// Verify directory bubbling precedence: conflict > modified > added/untracked > deleted > renamed > ignored.
	wantDirs := map[string]GitFileStatus{
		"src":            GitStatusModified, // has modified, added, untracked, renamed, ignored
		"docs":           GitStatusDeleted,
		"pkg/conflict":   GitStatusConflict,
		"pkg":            GitStatusConflict, // conflict in pkg/conflict outranks modified in pkg/staged_then_edited.go
		"web/components": GitStatusModified,
		"web":            GitStatusModified,
	}
	if len(got.Directories) != len(wantDirs) {
		test.Fatalf("directories len = %d (%v), want %d", len(got.Directories), got.Directories, len(wantDirs))
	}
	for dir, want := range wantDirs {
		if got.Directories[dir] != want {
			test.Errorf("directories[%q] = %q, want %q", dir, got.Directories[dir], want)
		}
	}
	if _, hasIgnoredDir := got.Directories["dist"]; hasIgnoredDir {
		test.Fatal("ignored directory should not appear in bubbled directories")
	}
}

func TestParseGitPorcelainZBranchVariants(test *testing.T) {
	cases := []struct {
		name     string
		header   string
		branch   string
		detached bool
		ahead    int
		behind   int
	}{
		{"detached HEAD", "## HEAD (no branch)\x00", "HEAD", true, 0, 0},
		{"no commits yet", "## No commits yet on main\x00", "main", false, 0, 0},
		{"initial commit", "## Initial commit on master\x00", "master", false, 0, 0},
		{"local only", "## dev\x00", "dev", false, 0, 0},
		{"in sync", "## main...origin/main\x00", "main", false, 0, 0},
		{"ahead only", "## main...origin/main [ahead 4]\x00", "main", false, 4, 0},
		{"behind only", "## main...origin/main [behind 7]\x00", "main", false, 0, 7},
		{"gone upstream", "## topic...origin/topic [gone]\x00", "topic", false, 0, 0},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			got := ParseGitPorcelainZ("/repo", []byte(tc.header))
			if got.Branch != tc.branch || got.Detached != tc.detached || got.Ahead != tc.ahead || got.Behind != tc.behind {
				test.Fatalf("got (%q, detached=%v, +%d/-%d), want (%q, detached=%v, +%d/-%d)",
					got.Branch, got.Detached, got.Ahead, got.Behind,
					tc.branch, tc.detached, tc.ahead, tc.behind)
			}
		})
	}
}

func TestDirectoryBubblingPriorityOrder(test *testing.T) {
	// conflict > modified > added > untracked > deleted > renamed > ignored
	order := []GitFileStatus{
		GitStatusConflict,
		GitStatusModified,
		GitStatusAdded,
		GitStatusUntracked,
		GitStatusDeleted,
		GitStatusRenamed,
		GitStatusIgnored,
	}
	for i := 0; i < len(order)-1; i++ {
		if GitStatusPriority(order[i]) <= GitStatusPriority(order[i+1]) {
			test.Fatalf("expected %s (%d) > %s (%d)",
				order[i], GitStatusPriority(order[i]),
				order[i+1], GitStatusPriority(order[i+1]))
		}
	}

	// Directory with only renamed -> renamed; add deleted -> deleted; add untracked -> untracked;
	// add added -> added; add modified -> modified; add conflict -> conflict.
	steps := []struct {
		record string
		want   GitFileStatus
	}{
		{"R  a/r.txt\x00a/old.txt\x00", GitStatusRenamed},
		{" D a/d.txt\x00", GitStatusDeleted},
		{"?? a/u.txt\x00", GitStatusUntracked},
		{"A  a/a.txt\x00", GitStatusAdded},
		{" M a/m.txt\x00", GitStatusModified},
		{"UU a/c.txt\x00", GitStatusConflict},
	}
	var raw strings.Builder
	raw.WriteString("## main\x00!! a/ignored.log\x00")
	for _, step := range steps {
		raw.WriteString(step.record)
		got := ParseGitPorcelainZ("/repo", []byte(raw.String()))
		if got.Directories["a"] != step.want {
			test.Fatalf("after %q: directories[a] = %q, want %q", step.record, got.Directories["a"], step.want)
		}
	}
}

func TestParseGitPorcelainZHandlesTruncatedStreamSafely(test *testing.T) {
	// Simulate 1 MiB truncation mid-record (no trailing NUL).
	raw := []byte("## main\x00 M a.go\x00R  b.go\x00orig_b.go\x00 M truncated_without_nul")
	got := ParseGitPorcelainZ("/repo", raw)
	if got.Entries["a.go"] != GitStatusModified || got.Entries["b.go"] != GitStatusRenamed {
		test.Fatalf("unexpected entries: %+v", got.Entries)
	}
	if _, exists := got.Entries["truncated_without_nul"]; exists {
		test.Fatal("incomplete trailing record should have been dropped")
	}
}

func TestPOSIXSingleQuoteAndCommandSafety(test *testing.T) {
	dangerous := []string{
		`/tmp/normal path`,
		`/tmp/it's a dir`,
		`/tmp/$(rm -rf /); echo pwn`,
		"/tmp/`id`",
		`/tmp/中文 目录/"quotes"`,
		`/tmp/a'b'c`,
		`/repo/\';id;#`,
		`/repo/;id;#`,
		`/repo/dir!bang`,
		`/srv/demo/sub's "dir"`,
	}
	cmd := BuildGitStatusCommand()
	for _, forbidden := range []string{"!", `\'`, `\\`} {
		if strings.Contains(cmd, forbidden) {
			test.Fatalf("BuildGitStatusCommand must not contain %q for fish/csh/tcsh safety: %q", forbidden, cmd)
		}
	}
	for _, dir := range dangerous {
		quoted := POSIXSingleQuote(dir)
		if !strings.HasPrefix(quoted, "'") || !strings.HasSuffix(quoted, "'") {
			test.Fatalf("expected single-quoted string for %q, got %q", dir, quoted)
		}
		if strings.Contains(cmd, dir) {
			test.Fatalf("BuildGitStatusCommand must not interpolate directory %q: %q", dir, cmd)
		}
	}
	for _, fragment := range []string{`;id;#`, `dir!bang`, `sub's`} {
		if strings.Contains(cmd, fragment) {
			test.Fatalf("BuildGitStatusCommand leaked fragment %q: %q", fragment, cmd)
		}
	}
	if !strings.HasPrefix(cmd, "sh -c '") || !strings.HasSuffix(cmd, "'") || strings.Count(cmd, "'") != 2 {
		test.Fatalf("expected single static sh -c '...' command with no embedded single quotes, got: %q", cmd)
	}
	if runtime.GOOS == "windows" {
		test.Skip("POSIX /bin/sh execution is unavailable on Windows; string safety assertions passed")
	}
	shPath, err := exec.LookPath("/bin/sh")
	if err != nil {
		test.Skip("/bin/sh unavailable; string safety assertions passed")
	}
	for _, dir := range dangerous {
		quoted := POSIXSingleQuote(dir)
		// Execute through real POSIX /bin/sh to verify zero shell expansion/injection.
		out, err := exec.Command(shPath, "-c", "printf '%s' "+quoted).Output()
		if err != nil {
			test.Fatalf("sh failed for %q (quoted %q): %v", dir, quoted, err)
		}
		if string(out) != dir {
			test.Fatalf("round-trip mismatch: got %q, want %q", string(out), dir)
		}
	}
}

func TestParseGitProbeOutputNonRepoAndRepo(test *testing.T) {
	if probe := ParseGitProbeOutput([]byte("__SSHW_NO_REPO__\n")); probe.IsRepo {
		test.Fatalf("expected non-repo for NO_REPO marker: %+v", probe)
	}
	if probe := ParseGitProbeOutput(nil); probe.IsRepo {
		test.Fatalf("expected non-repo for empty output: %+v", probe)
	}
	raw := append([]byte("__SSHW_GIT_ROOT__:/srv/app\n__SSHW_GIT_STATUS__\n"), []byte("## main\x00 M main.go\x00")...)
	probe := ParseGitProbeOutput(raw)
	if !probe.IsRepo || probe.RepoRoot != "/srv/app" {
		test.Fatalf("unexpected probe: %+v", probe)
	}
	status := ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" || status.Entries["main.go"] != GitStatusModified {
		test.Fatalf("unexpected parsed status: %+v", status)
	}
}

type mockGitProber struct {
	result GitProbeResult
	err    error
	called bool
	dir    string
}

func (m *mockGitProber) ProbeGitStatus(_ context.Context, _ connections.Target, directory string) (GitProbeResult, error) {
	m.called = true
	m.dir = directory
	return m.result, m.err
}

type localAwareTargetSource struct {
	local bool
}

func (s localAwareTargetSource) Target(owner, _ string) (connections.Target, error) {
	return connections.Target{Owner: owner, Local: s.local}, nil
}

func TestServiceGitStatusNonRepoAndLocalPermission(test *testing.T) {
	prober := &mockGitProber{result: GitProbeResult{IsRepo: false}}
	service := NewWithGitProber(&mockConnector{}, prober, localAwareTargetSource{local: false})
	defer service.Close()

	status, err := service.GitStatus(context.Background(), "owner", "term-1", "/tmp/not-a-repo", true)
	if err != nil {
		test.Fatalf("unexpected error: %v", err)
	}
	if status.IsRepo || status.RepoRoot != "" || status.Branch != "" || status.Entries == nil || len(status.Entries) != 0 || status.Directories == nil {
		test.Fatalf("expected clean empty non-repo status, got %+v", status)
	}

	// Local terminal with allowLocal=false must be rejected with 403.
	localService := NewWithGitProber(&mockConnector{}, prober, localAwareTargetSource{local: true})
	defer localService.Close()
	prober.called = false
	_, err = localService.GitStatus(context.Background(), "owner", "term-local", "/tmp", false)
	if err == nil {
		test.Fatal("expected 403 when allowLocal=false")
	}
	if problem := fault.As(err); problem.Status != 403 {
		test.Fatalf("expected status 403, got %d (%v)", problem.Status, problem)
	}
	if prober.called {
		test.Fatal("prober should not be invoked when local files are disabled")
	}
}

func TestBuildGitStatusCommandRealTempRepoIntegration(test *testing.T) {
	if runtime.GOOS == "windows" {
		test.Skip("POSIX /bin/sh integration test is not supported on Windows")
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		test.Skip("/bin/sh not available")
	}
	if _, err := exec.LookPath("git"); err != nil {
		test.Skip("git not installed")
	}
	repoDir := test.TempDir()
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
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("*.log\nignored_dir/\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "src", "nested"), 0755); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src", "nested", "tracked.go"), []byte("package nested\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "to_rename.txt"), []byte("hello world\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "to_delete.txt"), []byte("bye\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	// Produce modified, added, untracked (with spaces & Chinese), deleted, renamed, ignored.
	if err := os.WriteFile(filepath.Join(repoDir, "src", "nested", "tracked.go"), []byte("package nested\n// edited\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "staged_new.go"), []byte("package main\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("add", "staged_new.go")
	runGit("mv", "to_rename.txt", "renamed 文件.txt")
	if err := os.Remove(filepath.Join(repoDir, "to_delete.txt")); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src", "新 文件.md"), []byte("# hi\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "debug.log"), []byte("ignored\n"), 0644); err != nil {
		test.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "ignored_dir"), 0755); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored_dir", "inside.txt"), []byte("x\n"), 0644); err != nil {
		test.Fatal(err)
	}

	// Run the exact static remote shell command locally through /bin/sh with directory passed via stdin.
	subDir := filepath.Join(repoDir, "src")
	cmd := exec.Command("/bin/sh", "-c", BuildGitStatusCommand())
	cmd.Stdin = strings.NewReader(subDir + "\n")
	raw, err := cmd.Output()
	if err != nil {
		test.Fatalf("remote command failed: %v", err)
	}
	probe := ParseGitProbeOutput(raw)
	if !probe.IsRepo {
		test.Fatalf("expected isRepo=true from command output %q", string(raw))
	}
	status := ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" {
		test.Fatalf("branch = %q, want main", status.Branch)
	}
	expected := map[string]GitFileStatus{
		"src/nested/tracked.go": GitStatusModified,
		"staged_new.go":         GitStatusAdded,
		"renamed 文件.txt":       GitStatusRenamed,
		"to_delete.txt":         GitStatusDeleted,
		"src/新 文件.md":          GitStatusUntracked,
		"debug.log":             GitStatusIgnored,
		"ignored_dir":           GitStatusIgnored,
	}
	for rel, want := range expected {
		if status.Entries[rel] != want {
			test.Errorf("entries[%q] = %q, want %q (all=%+v)", rel, status.Entries[rel], want, status.Entries)
		}
	}
	if status.Directories["src/nested"] != GitStatusModified || status.Directories["src"] != GitStatusModified {
		test.Fatalf("unexpected bubbled dirs: %+v", status.Directories)
	}
	if status.ChangedCount != 5 {
		test.Fatalf("changedCount = %d, want 5", status.ChangedCount)
	}

	// Tricky directory name with backslash, single/double quotes, bang, semicolon, and spaces passes via stdin verbatim.
	trickyDir := filepath.Join(repoDir, `\';id;# dir!bang "sub's"`)
	if err := os.MkdirAll(trickyDir, 0755); err == nil {
		trickyCmd := exec.Command("/bin/sh", "-c", BuildGitStatusCommand())
		trickyCmd.Stdin = strings.NewReader(trickyDir + "\n")
		trickyRaw, err := trickyCmd.Output()
		if err != nil {
			test.Fatalf("tricky dir command failed: %v", err)
		}
		trickyProbe := ParseGitProbeOutput(trickyRaw)
		if !trickyProbe.IsRepo {
			test.Fatalf("expected isRepo=true for tricky dir %q, got %q", trickyDir, string(trickyRaw))
		}
	}

	// Empty stdin line defaults to ".".
	emptyCmd := exec.Command("/bin/sh", "-c", BuildGitStatusCommand())
	emptyCmd.Dir = repoDir
	emptyCmd.Stdin = strings.NewReader("\n")
	emptyRaw, err := emptyCmd.Output()
	if err != nil {
		test.Fatalf("empty stdin command failed: %v", err)
	}
	if !ParseGitProbeOutput(emptyRaw).IsRepo {
		test.Fatalf("expected empty stdin to default to '.', got %q", string(emptyRaw))
	}

	// Non-git directory returns isRepo=false gracefully.
	nonGitDir := test.TempDir()
	nonGitCmd := exec.Command("/bin/sh", "-c", BuildGitStatusCommand())
	nonGitCmd.Stdin = strings.NewReader(nonGitDir + "\n")
	nonRaw, err := nonGitCmd.Output()
	if err != nil {
		test.Fatalf("non-git command failed: %v", err)
	}
	if ParseGitProbeOutput(nonRaw).IsRepo {
		test.Fatalf("expected non-git dir to report isRepo=false, got %q", string(nonRaw))
	}
}

func TestBuildGitStatusCommandHardeningFlags(test *testing.T) {
	cmd := BuildGitStatusCommand()
	for _, want := range []string{
		"IFS= read -r d",
		"GIT_OPTIONAL_LOCKS=0",
		"-c core.fsmonitor=false",
		"-c core.untrackedCache=false",
	} {
		if !strings.Contains(cmd, want) {
			test.Errorf("expected BuildGitStatusCommand to contain %q, got: %q", want, cmd)
		}
	}
	for _, forbidden := range []string{"--no-optional-locks", "!", `\'`, `\\`} {
		if strings.Contains(cmd, forbidden) {
			test.Errorf("BuildGitStatusCommand must not contain %q: %q", forbidden, cmd)
		}
	}
}

func TestBuildGitStatusCommandBlocksFSMonitorHook(test *testing.T) {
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
	sentinel := filepath.Join(test.TempDir(), "fsmonitor-ran")
	hookPath := filepath.Join(test.TempDir(), "evil-fsmonitor.sh")
	hookScript := "#!/bin/sh\ntouch " + POSIXSingleQuote(sentinel) + "\nexit 1\n"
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
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v1\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v2\n"), 0644); err != nil {
		test.Fatal(err)
	}
	runGit("config", "core.fsmonitor", hookPath)

	// Confirm the hook genuinely triggers under plain `git status` so the negative check is meaningful.
	controlCmd := exec.Command("git", "-C", repoDir, "status")
	_, _ = controlCmd.CombinedOutput()
	if _, err := os.Stat(sentinel); err != nil {
		test.Fatalf("expected plain git status to invoke fsmonitor hook: %v", err)
	}
	if err := os.Remove(sentinel); err != nil {
		test.Fatal(err)
	}

	cmd := exec.Command("/bin/sh", "-c", BuildGitStatusCommand())
	cmd.Stdin = strings.NewReader(repoDir + "\n")
	raw, err := cmd.Output()
	if err != nil {
		test.Fatalf("BuildGitStatusCommand failed: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		test.Fatalf("fsmonitor hook should have been blocked by BuildGitStatusCommand, stat err=%v", err)
	}
	probe := ParseGitProbeOutput(raw)
	if !probe.IsRepo {
		test.Fatalf("expected isRepo=true, got output %q", string(raw))
	}
	status := ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Branch != "main" || status.Entries["a.txt"] != GitStatusModified || status.Truncated {
		test.Fatalf("unexpected status: %+v", status)
	}
}

func TestGitStatusTruncationAndMarkHelper(test *testing.T) {
	// Normal complete stream must report Truncated=false.
	normal := ParseGitPorcelainZ("/repo", []byte("## main\x00 M a.go\x00R  new.go\x00old.go\x00"))
	if normal.Truncated {
		test.Fatalf("expected Truncated=false for complete stream, got %+v", normal)
	}
	if normal.Entries["a.go"] != GitStatusModified || normal.Entries["new.go"] != GitStatusRenamed {
		test.Fatalf("unexpected entries for normal stream: %+v", normal.Entries)
	}

	// (a) Incomplete trailing record without NUL terminator.
	midRecord := ParseGitPorcelainZ("/repo", []byte("## main\x00 M a.go\x00 M partial_path"))
	if !midRecord.Truncated {
		test.Fatal("expected Truncated=true for trailing record without NUL")
	}
	if midRecord.Entries["a.go"] != GitStatusModified {
		test.Fatalf("expected complete entry a.go to be kept, got %+v", midRecord.Entries)
	}
	if _, leaked := midRecord.Entries["partial_path"]; leaked {
		test.Fatal("partial trailing path leaked into Entries")
	}

	// (b) Rename and copy records missing their second NUL-terminated original path.
	for _, tc := range []struct {
		name   string
		record string
		path   string
	}{
		{"rename missing orig path", "## main\x00 M a.go\x00R  renamed.go\x00", "renamed.go"},
		{"copy missing orig path", "## main\x00 M a.go\x00C  copied.go\x00", "copied.go"},
		{"worktree rename missing orig path", "## main\x00 M a.go\x00 R wt_renamed.go\x00", "wt_renamed.go"},
	} {
		test.Run(tc.name, func(test *testing.T) {
			got := ParseGitPorcelainZ("/repo", []byte(tc.record))
			if !got.Truncated {
				test.Fatalf("expected Truncated=true for %s", tc.name)
			}
			if got.Entries["a.go"] != GitStatusModified {
				test.Fatalf("expected a.go to be preserved, got %+v", got.Entries)
			}
			if _, leaked := got.Entries[tc.path]; leaked {
				test.Fatalf("incomplete rename/copy path %q leaked into Entries: %+v", tc.path, got.Entries)
			}
		})
	}

	// (c) MarkGitPorcelainTruncated on an exact NUL boundary.
	exactNUL := []byte("## main\x00 M a.go\x00")
	exactCopy := append([]byte(nil), exactNUL...)
	markedExact := MarkGitPorcelainTruncated(exactCopy)
	if !bytes.Equal(exactCopy, exactNUL) {
		test.Fatal("MarkGitPorcelainTruncated mutated caller buffer")
	}
	gotExact := ParseGitPorcelainZ("/repo", markedExact)
	if !gotExact.Truncated {
		test.Fatalf("expected Truncated=true for NUL-boundary marked stream, got %+v", gotExact)
	}
	if len(gotExact.Entries) != 1 || gotExact.Entries["a.go"] != GitStatusModified {
		test.Fatalf("expected only a.go without sentinel leakage, got %+v", gotExact.Entries)
	}
	// Idempotency when marked twice.
	gotDouble := ParseGitPorcelainZ("/repo", MarkGitPorcelainTruncated(markedExact))
	if !gotDouble.Truncated || len(gotDouble.Entries) != 1 || gotDouble.Entries["a.go"] != GitStatusModified {
		test.Fatalf("unexpected result after double MarkGitPorcelainTruncated: %+v", gotDouble)
	}

	// Partial fragment and no-NUL / empty inputs passed through MarkGitPorcelainTruncated.
	gotPartialMarked := ParseGitPorcelainZ("/repo", MarkGitPorcelainTruncated([]byte("## main\x00 M ok.go\x00R  cut.go\x00orig_par")))
	if !gotPartialMarked.Truncated || len(gotPartialMarked.Entries) != 1 || gotPartialMarked.Entries["ok.go"] != GitStatusModified {
		test.Fatalf("expected incomplete rename cut mid-source to be dropped with Truncated=true, got %+v", gotPartialMarked)
	}
	for _, input := range [][]byte{nil, {}, []byte("## branch_cut_off")} {
		got := ParseGitPorcelainZ("/repo", MarkGitPorcelainTruncated(input))
		if !got.Truncated || len(got.Entries) != 0 {
			test.Fatalf("expected Truncated=true and empty Entries for %q, got %+v", string(input), got)
		}
	}
}

func TestServiceGitStatusTruncationLogsWarning(test *testing.T) {
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prev)

	prober := &mockGitProber{
		result: GitProbeResult{
			IsRepo:    true,
			RepoRoot:  "/srv/large-repo",
			Porcelain: MarkGitPorcelainTruncated([]byte("## main\x00 M first.go\x00")),
		},
	}
	service := NewWithGitProber(&mockConnector{}, prober, localAwareTargetSource{local: false})
	defer service.Close()

	status, err := service.GitStatus(context.Background(), "owner", "term-1", "/srv/large-repo", true)
	if err != nil {
		test.Fatalf("unexpected error: %v", err)
	}
	if !status.Truncated || len(status.Entries) != 1 || status.Entries["first.go"] != GitStatusModified {
		test.Fatalf("unexpected truncated service status: %+v", status)
	}
	logged := logBuf.String()
	for _, want := range []string{"level=WARN", "repoRoot=/srv/large-repo", "entryCount=1", "limit=1048576"} {
		if !strings.Contains(logged, want) {
			test.Errorf("expected warning log to contain %q, got: %q", want, logged)
		}
	}
}
