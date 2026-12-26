package files

import (
	"bytes"
	"context"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"time"

	"sshworkbench/internal/fault"
)

const (
	GitStatusTimeout     = 8 * time.Second
	GitStatusOutputLimit = 1 << 20 // 1 MiB

	gitProbeRootPrefix   = "__SSHW_GIT_ROOT__:"
	gitProbeStatusMarker = "__SSHW_GIT_STATUS__\n"
	gitTruncatedSentinel = "__SSHW_GIT_TRUNCATED__"
)

// Fixed single-line POSIX sh script executed via `sh -c '...'` with the target
// directory sent over stdin as a single LF-terminated line so user input is
// never interpolated into shell syntax and non-POSIX login shells (fish, csh,
// tcsh) pass the command cleanly to sh without escaping or history expansion.
const remoteGitStatusScript = `IFS= read -r d; [ -n "$d" ] || d=.; case "$d" in "~") d=$HOME ;; "~/"*) d="$HOME/${d#~/}" ;; esac; command -v git >/dev/null 2>&1 || { printf "__SSHW_NO_REPO__\n"; exit 0; }; export GIT_OPTIONAL_LOCKS=0; root=$(git -c core.fsmonitor=false -c core.untrackedCache=false -C "$d" rev-parse --show-toplevel 2>/dev/null) || { printf "__SSHW_NO_REPO__\n"; exit 0; }; printf "__SSHW_GIT_ROOT__:%s\n__SSHW_GIT_STATUS__\n" "$root"; git -c core.fsmonitor=false -c core.untrackedCache=false -C "$d" status --porcelain=v1 -z -b -uall --ignored=matching 2>/dev/null`

type GitFileStatus string

const (
	GitStatusModified  GitFileStatus = "modified"
	GitStatusAdded     GitFileStatus = "added"
	GitStatusUntracked GitFileStatus = "untracked"
	GitStatusDeleted   GitFileStatus = "deleted"
	GitStatusRenamed   GitFileStatus = "renamed"
	GitStatusConflict  GitFileStatus = "conflict"
	GitStatusIgnored   GitFileStatus = "ignored"
)

type GitStatus struct {
	IsRepo       bool                     `json:"isRepo"`
	RepoRoot     string                   `json:"repoRoot"`
	Branch       string                   `json:"branch"`
	Detached     bool                     `json:"detached"`
	Ahead        int                      `json:"ahead"`
	Behind       int                      `json:"behind"`
	ChangedCount int                      `json:"changedCount"`
	Truncated    bool                     `json:"truncated,omitempty"`
	Entries      map[string]GitFileStatus `json:"entries"`
	Directories  map[string]GitFileStatus `json:"directories"`
}

func EmptyGitStatus() GitStatus {
	return GitStatus{
		IsRepo:      false,
		Entries:     map[string]GitFileStatus{},
		Directories: map[string]GitFileStatus{},
	}
}

// GitStatusPriority orders status precedence for folder bubbling and combined
// index/worktree flags: conflict > modified > added/untracked > deleted > renamed > ignored.
func GitStatusPriority(status GitFileStatus) int {
	switch status {
	case GitStatusConflict:
		return 60
	case GitStatusModified:
		return 50
	case GitStatusAdded:
		return 45
	case GitStatusUntracked:
		return 40
	case GitStatusDeleted:
		return 30
	case GitStatusRenamed:
		return 20
	case GitStatusIgnored:
		return 10
	default:
		return 0
	}
}

func HigherGitStatus(current, candidate GitFileStatus) GitFileStatus {
	if GitStatusPriority(candidate) > GitStatusPriority(current) {
		return candidate
	}
	return current
}

// POSIXSingleQuote wraps value in POSIX single quotes, safely escaping any
// embedded single quotes without allowing shell expansion.
func POSIXSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// BuildGitStatusCommand returns a fixed read-only remote command for an
// isolated SSH exec channel. The target directory is supplied on stdin as one
// LF-terminated line and is never interpolated into the command string.
func BuildGitStatusCommand() string {
	return "sh -c '" + remoteGitStatusScript + "'"
}

// ParseGitProbeOutput extracts the repository root and raw porcelain -z stream
// emitted by BuildGitStatusCommand.
func ParseGitProbeOutput(raw []byte) GitProbeResult {
	rootIdx := bytes.Index(raw, []byte(gitProbeRootPrefix))
	if rootIdx < 0 {
		return GitProbeResult{IsRepo: false}
	}
	rest := raw[rootIdx+len(gitProbeRootPrefix):]
	statusIdx := bytes.Index(rest, []byte(gitProbeStatusMarker))
	if statusIdx < 0 {
		return GitProbeResult{IsRepo: false}
	}
	repoRoot := strings.TrimRight(string(rest[:statusIdx]), "\r\n")
	if repoRoot == "" {
		return GitProbeResult{IsRepo: false}
	}
	porcelain := rest[statusIdx+len(gitProbeStatusMarker):]
	return GitProbeResult{
		IsRepo:    true,
		RepoRoot:  normalizeGitRoot(repoRoot),
		Porcelain: porcelain,
	}
}

func normalizeGitRoot(root string) string {
	root = strings.ReplaceAll(strings.TrimSpace(root), "\\", "/")
	if root == "/" {
		return "/"
	}
	return strings.TrimRight(root, "/")
}

func normalizeGitRelPath(raw string) string {
	normalized := strings.ReplaceAll(raw, "\\", "/")
	normalized = strings.TrimPrefix(normalized, "./")
	normalized = strings.TrimRight(normalized, "/")
	if normalized == "" || normalized == "." {
		return ""
	}
	return normalized
}

// MarkGitPorcelainTruncated strips any incomplete trailing fragment past the
// last NUL byte and appends a non-NUL-terminated sentinel so downstream
// ParseGitPorcelainZ reliably reports Truncated even when a probe hits its
// output cap exactly on a NUL boundary.
func MarkGitPorcelainTruncated(porcelain []byte) []byte {
	prefixLen := 0
	if lastNUL := bytes.LastIndexByte(porcelain, 0); lastNUL >= 0 {
		prefixLen = lastNUL + 1
	}
	marked := make([]byte, prefixLen+len(gitTruncatedSentinel))
	copy(marked, porcelain[:prefixLen])
	copy(marked[prefixLen:], gitTruncatedSentinel)
	return marked
}

func splitNULTerminated(data []byte) ([]string, bool) {
	var records []string
	truncated := false
	for len(data) > 0 {
		idx := bytes.IndexByte(data, 0)
		if idx < 0 {
			// Drop any incomplete trailing fragment or explicit truncation sentinel.
			truncated = true
			break
		}
		records = append(records, string(data[:idx]))
		data = data[idx+1:]
	}
	return records, truncated
}

func parseBranchHeader(header string) (branch string, detached bool, ahead, behind int) {
	header = strings.TrimSpace(strings.TrimPrefix(header, "## "))
	if header == "" {
		return "", false, 0, 0
	}
	if header == "HEAD (no branch)" {
		return "HEAD", true, 0, 0
	}
	if after, ok := strings.CutPrefix(header, "No commits yet on "); ok {
		return strings.TrimSpace(after), false, 0, 0
	}
	if after, ok := strings.CutPrefix(header, "Initial commit on "); ok {
		return strings.TrimSpace(after), false, 0, 0
	}
	if before, after, found := strings.Cut(header, "..."); found {
		branch = before
		if openIdx := strings.LastIndex(after, " ["); openIdx >= 0 && strings.HasSuffix(after, "]") {
			meta := after[openIdx+2 : len(after)-1]
			for _, part := range strings.Split(meta, ",") {
				part = strings.TrimSpace(part)
				if value, ok := strings.CutPrefix(part, "ahead "); ok {
					if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
						ahead = parsed
					}
				} else if value, ok := strings.CutPrefix(part, "behind "); ok {
					if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
						behind = parsed
					}
				}
			}
		}
		return branch, false, ahead, behind
	}
	return header, false, 0, 0
}

func sideGitStatus(code byte) GitFileStatus {
	switch code {
	case 'M', 'T':
		return GitStatusModified
	case 'A', 'C':
		return GitStatusAdded
	case 'D':
		return GitStatusDeleted
	case 'R':
		return GitStatusRenamed
	default:
		return ""
	}
}

func classifyPorcelainXY(x, y byte) (GitFileStatus, bool) {
	if x == '!' && y == '!' {
		return GitStatusIgnored, true
	}
	if x == '?' && y == '?' {
		return GitStatusUntracked, true
	}
	if x == 'U' || y == 'U' || (x == 'A' && y == 'A') || (x == 'D' && y == 'D') {
		return GitStatusConflict, true
	}
	if y == 'D' {
		return GitStatusDeleted, true
	}
	best := HigherGitStatus(sideGitStatus(x), sideGitStatus(y))
	return best, best != ""
}

// ParseGitPorcelainZ parses NUL-delimited output from
// `git status --porcelain=v1 -z -b -uall --ignored=matching`.
func ParseGitPorcelainZ(repoRoot string, data []byte) GitStatus {
	result := EmptyGitStatus()
	result.IsRepo = true
	result.RepoRoot = normalizeGitRoot(repoRoot)

	records, truncated := splitNULTerminated(data)
	result.Truncated = truncated
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if i == 0 && strings.HasPrefix(rec, "## ") {
			result.Branch, result.Detached, result.Ahead, result.Behind = parseBranchHeader(rec)
			continue
		}
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		x, y := rec[0], rec[1]
		rawPath := rec[3:]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			// Consume the second NUL-terminated field (original path) for renames/copies.
			if i+1 >= len(records) {
				result.Truncated = true
				break
			}
			i++
		}
		status, ok := classifyPorcelainXY(x, y)
		if !ok {
			continue
		}
		relPath := normalizeGitRelPath(rawPath)
		if relPath == "" {
			continue
		}
		result.Entries[relPath] = HigherGitStatus(result.Entries[relPath], status)
	}

	for relPath, status := range result.Entries {
		if status == GitStatusIgnored {
			continue
		}
		result.ChangedCount++
		dir := path.Dir(relPath)
		for dir != "" && dir != "." && dir != "/" {
			result.Directories[dir] = HigherGitStatus(result.Directories[dir], status)
			parent := path.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	return result
}

// GitStatus performs a read-only Git status probe for directory on either an
// SSH remote terminal or a local terminal (when allowLocal is true).
func (service *Service) GitStatus(ctx context.Context, owner, terminalID, directory string, allowLocal bool) (GitStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, GitStatusTimeout+2*time.Second)
	defer cancel()
	if directory == "" {
		directory = "."
	}
	if err := ValidatePath(directory); err != nil {
		return GitStatus{}, err
	}
	target, err := service.targets.Target(owner, terminalID)
	if err != nil {
		return GitStatus{}, err
	}
	if target.Local && !allowLocal {
		return GitStatus{}, fault.New(403, "local_files_disabled", "当前模式禁止读取服务端本机文件。")
	}
	if service.gitProber == nil {
		return EmptyGitStatus(), nil
	}
	select {
	case service.controlSlots <- struct{}{}:
		defer func() { <-service.controlSlots }()
	case <-ctx.Done():
		return GitStatus{}, ctx.Err()
	}
	probe, err := service.gitProber.ProbeGitStatus(ctx, target, directory)
	if err != nil {
		return GitStatus{}, err
	}
	if !probe.IsRepo {
		return EmptyGitStatus(), nil
	}
	status := ParseGitPorcelainZ(probe.RepoRoot, probe.Porcelain)
	if status.Truncated {
		slog.Warn("git status output truncated", "repoRoot", status.RepoRoot, "entryCount", len(status.Entries), "limit", GitStatusOutputLimit)
	}
	return status, nil
}
