package sshtransport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"sshworkbench/internal/fault"
	"sshworkbench/internal/files"
	"sshworkbench/internal/hosts"
)

const identityLimit = 256 * 1024

// sshDirectory resolves the current OS user's ~/.ssh through symlinks, so
// containment checks compare real paths rather than strings.
func sshDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Join(home, ".ssh"))
}

func within(directory, candidate string) bool {
	relative, err := filepath.Rel(directory, candidate)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// readIdentityFile reads a configured private key from ~/.ssh or an absolute/~/ path,
// following symlinks (e.g. OrbStack, Colima, or dotfiles repositories).
func readIdentityFile(configured string) ([]byte, error) {
	if err := hosts.ValidateIdentityFile(configured); err != nil {
		return nil, err
	}
	unavailable := fault.New(400, "identity_file_unavailable", "无法读取配置的本机私钥文件，请确认路径存在且当前用户可读。")
	normalized := strings.ReplaceAll(configured, "\\", "/")
	var requested string
	if normalized == "~" || strings.HasPrefix(normalized, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, unavailable
		}
		requested = filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(normalized, "~/")))
	} else {
		requested = filepath.FromSlash(normalized)
	}
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return nil, unavailable
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, unavailable
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > identityLimit {
		return nil, unavailable
	}
	material, err := io.ReadAll(io.LimitReader(file, identityLimit+1))
	if err != nil || len(material) > identityLimit {
		return nil, unavailable
	}
	return material, nil
}

const knownHostsLimit = 8 * 1024 * 1024

type knownHostsStatus int

const (
	knownHostsAbsent knownHostsStatus = iota
	knownHostsReady
	knownHostsUnreadable
)

// openSystemKnownHosts loads the user's OpenSSH known_hosts callback when it
// exists as a regular file within the size limit, distinguishing absent files
// from unreadable or oversized ones and falling back to line-by-line parsing
// when knownhosts.New rejects the file.
func openSystemKnownHosts() (ssh.HostKeyCallback, knownHostsStatus) {
	directory, err := sshDirectory()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, knownHostsAbsent
		}
		slog.Warn("failed to resolve ssh directory for known_hosts", "error", err)
		return nil, knownHostsUnreadable
	}
	filename := filepath.Join(directory, "known_hosts")
	preInfo, err := os.Stat(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, knownHostsAbsent
		}
		slog.Warn("failed to stat known_hosts", "path", filename, "error", err)
		return nil, knownHostsUnreadable
	}
	if !preInfo.Mode().IsRegular() {
		slog.Warn("known_hosts is not a regular file", "path", filename, "mode", preInfo.Mode().String())
		return nil, knownHostsUnreadable
	}
	if preInfo.Size() > knownHostsLimit {
		slog.Warn("known_hosts exceeds size limit", "path", filename, "size", preInfo.Size(), "limit", knownHostsLimit)
		return nil, knownHostsUnreadable
	}
	file, err := os.Open(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, knownHostsAbsent
		}
		slog.Warn("failed to open known_hosts", "path", filename, "error", err)
		return nil, knownHostsUnreadable
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		slog.Warn("failed to stat open known_hosts", "path", filename, "error", err)
		return nil, knownHostsUnreadable
	}
	if !info.Mode().IsRegular() {
		slog.Warn("known_hosts is not a regular file", "path", filename, "mode", info.Mode().String())
		return nil, knownHostsUnreadable
	}
	if info.Size() > knownHostsLimit {
		slog.Warn("known_hosts exceeds size limit", "path", filename, "size", info.Size(), "limit", knownHostsLimit)
		return nil, knownHostsUnreadable
	}
	// Fast path: clean files within the limit load directly with zero temp I/O.
	if callback, err := knownhosts.New(filename); err == nil {
		return callback, knownHostsReady
	}
	raw, err := io.ReadAll(io.LimitReader(file, knownHostsLimit+1))
	if err != nil {
		slog.Warn("failed to read known_hosts", "path", filename, "error", err)
		return nil, knownHostsUnreadable
	}
	if int64(len(raw)) > knownHostsLimit {
		slog.Warn("known_hosts exceeds size limit while reading", "path", filename, "limit", knownHostsLimit)
		return nil, knownHostsUnreadable
	}
	return parseKnownHostsTolerant(filename, raw)
}

func parseKnownHostsTolerant(filename string, raw []byte) (ssh.HostKeyCallback, knownHostsStatus) {
	var builder strings.Builder
	validLines := 0
	skippedLines := 0
	for index, rawLine := range bytes.Split(raw, []byte{'\n'}) {
		lineNum := index + 1
		line := bytes.TrimSuffix(rawLine, []byte{'\r'})
		line = bytes.Trim(line, " \t")
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		canonical, err := parseKnownHostLine(line)
		if err != nil {
			skippedLines++
			slog.Warn("skipping invalid known_hosts line", "path", filename, "line", lineNum, "error", err)
			continue
		}
		builder.WriteString(canonical)
		builder.WriteByte('\n')
		validLines++
	}
	if validLines == 0 {
		if skippedLines > 0 {
			slog.Warn("known_hosts has no valid entries", "path", filename, "skipped", skippedLines)
			return nil, knownHostsUnreadable
		}
		return nil, knownHostsAbsent
	}
	tmp, err := os.CreateTemp("", "sshw-known-hosts-*")
	if err != nil {
		slog.Warn("failed to create temporary known_hosts file", "error", err)
		return nil, knownHostsUnreadable
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		slog.Warn("failed to set permissions on temporary known_hosts file", "error", err)
		return nil, knownHostsUnreadable
	}
	if _, err := io.WriteString(tmp, builder.String()); err != nil {
		_ = tmp.Close()
		slog.Warn("failed to write temporary known_hosts file", "error", err)
		return nil, knownHostsUnreadable
	}
	if err := tmp.Close(); err != nil {
		slog.Warn("failed to close temporary known_hosts file", "error", err)
		return nil, knownHostsUnreadable
	}
	callback, err := knownhosts.New(tmpPath)
	if err != nil {
		slog.Warn("failed to parse filtered known_hosts entries", "path", filename, "error", err)
		return nil, knownHostsUnreadable
	}
	return callback, knownHostsReady
}

func nextKnownHostsWord(line []byte) (string, []byte) {
	i := bytes.IndexAny(line, "\t ")
	if i == -1 {
		return string(line), nil
	}
	return string(line[:i]), bytes.TrimLeft(line[i:], " \t")
}

func parseKnownHostLine(line []byte) (string, error) {
	var marker string
	if word, next := nextKnownHostsWord(line); word == "@cert-authority" || word == "@revoked" {
		marker = word
		line = next
	}
	pattern, line := nextKnownHostsWord(line)
	if len(pattern) > 0 && pattern[0] == '@' {
		return "", fmt.Errorf("unexpected marker %q", pattern)
	}
	if len(line) == 0 {
		return "", errors.New("missing host pattern or key type")
	}
	wantType, line := nextKnownHostsWord(line)
	if len(line) == 0 {
		return "", errors.New("missing key data")
	}
	keyBlob, _ := nextKnownHostsWord(line)
	keyBytes, err := base64.StdEncoding.DecodeString(keyBlob)
	if err != nil {
		return "", fmt.Errorf("invalid base64 key: %w", err)
	}
	key, err := ssh.ParsePublicKey(keyBytes)
	if err != nil {
		return "", fmt.Errorf("unsupported or invalid public key: %w", err)
	}
	if key.Type() != wantType {
		return "", fmt.Errorf("key type mismatch: found %q, want %q", key.Type(), wantType)
	}
	if marker != "@revoked" {
		if err := validateKnownHostPattern(pattern); err != nil {
			return "", fmt.Errorf("invalid host pattern: %w", err)
		}
	}
	canonical := pattern + " " + wantType + " " + keyBlob
	if marker != "" {
		canonical = marker + " " + canonical
	}
	// knownhosts.New reads via bufio.Scanner with MaxScanTokenSize (64 KiB).
	if len(canonical) >= bufio.MaxScanTokenSize {
		return "", fmt.Errorf("canonical line exceeds %d bytes", bufio.MaxScanTokenSize-1)
	}
	return canonical, nil
}

func validateKnownHostPattern(pattern string) error {
	if pattern == "" {
		return errors.New("missing host pattern")
	}
	if pattern[0] == '|' {
		parts := strings.Split(pattern, "|")
		if len(parts) != 4 {
			return fmt.Errorf("got %d hash components, want 3", len(parts))
		}
		if parts[1] != "1" {
			return fmt.Errorf("unsupported hash type %q", parts[1])
		}
		if _, err := base64.StdEncoding.DecodeString(parts[2]); err != nil {
			return fmt.Errorf("invalid hash salt: %w", err)
		}
		if _, err := base64.StdEncoding.DecodeString(parts[3]); err != nil {
			return fmt.Errorf("invalid host hash: %w", err)
		}
		return nil
	}
	for _, entry := range strings.Split(pattern, ",") {
		if entry == "" {
			continue
		}
		entry = strings.TrimPrefix(entry, "!")
		if entry == "" {
			return errors.New("negation without following hostname")
		}
		if entry[0] == '[' {
			if _, _, err := net.SplitHostPort(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

type probePublicKey struct{}

func (probePublicKey) Type() string                        { return "invalid-probe" }
func (probePublicKey) Marshal() []byte                     { return []byte("sshw-known-hosts-probe") }
func (probePublicKey) Verify([]byte, *ssh.Signature) error { return errors.New("probe key") }

// systemKnownHostKeyFormats returns the host key formats recorded for profile
// in the user's OpenSSH known_hosts file (for example "ssh-ed25519" or
// "ssh-rsa"), so KEX negotiation prefers matching pinned key types.
func systemKnownHostKeyFormats(profile hosts.Profile, remote net.Addr) []string {
	callback, status := openSystemKnownHosts()
	if status != knownHostsReady {
		return nil
	}
	if remote == nil {
		remote = &net.TCPAddr{IP: net.IPv4zero}
	}
	err := callback(profile.Address(), remote, probePublicKey{})
	var keyError *knownhosts.KeyError
	if !errors.As(err, &keyError) || len(keyError.Want) == 0 {
		return nil
	}
	formats := make([]string, 0, len(keyError.Want))
	seen := make(map[string]bool, len(keyError.Want))
	for _, wanted := range keyError.Want {
		if wanted.Key == nil {
			continue
		}
		keyType := wanted.Key.Type()
		if keyType != "" && !seen[keyType] {
			seen[keyType] = true
			formats = append(formats, keyType)
		}
	}
	return formats
}

// systemKnownHosts compares a presented key with the user's OpenSSH
// known_hosts. The result is only a hint shown next to the fingerprint; trust
// is still recorded exclusively in the application's own store after the
// user confirms.
func systemKnownHosts(profile hosts.Profile, remote net.Addr, key ssh.PublicKey) string {
	callback, status := openSystemKnownHosts()
	switch status {
	case knownHostsAbsent:
		return "absent"
	case knownHostsReady:
	default:
		return "unreadable"
	}
	if remote == nil {
		remote = &net.TCPAddr{IP: net.IPv4zero}
	}
	err := callback(profile.Address(), remote, key)
	if err == nil {
		return "match"
	}
	var keyError *knownhosts.KeyError
	if errors.As(err, &keyError) {
		if len(keyError.Want) == 0 {
			return "absent"
		}
		return "mismatch"
	}
	var revoked *knownhosts.RevokedError
	if errors.As(err, &revoked) {
		return "mismatch"
	}
	slog.Warn("unexpected error checking known_hosts", "address", profile.Address(), "error", err)
	return "unreadable"
}

func resolveLocalGitDir(directory string) (string, error) {
	cleaned := strings.TrimSpace(directory)
	if cleaned == "" || cleaned == "." || cleaned == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return home, nil
	}
	normalized := strings.ReplaceAll(cleaned, "\\", "/")
	if strings.HasPrefix(normalized, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Clean(filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(normalized, "~/")))), nil
	}
	return filepath.Clean(filepath.FromSlash(normalized)), nil
}

func localGitEnv(base []string) []string {
	env := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, "GIT_OPTIONAL_LOCKS=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0")
}

func localGitRevParseArgs(dir string) []string {
	return []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-C", dir,
		"rev-parse", "--show-toplevel",
	}
}

func localGitStatusArgs(dir string) []string {
	return []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-C", dir,
		"status", "--porcelain=v1", "-z", "-b", "-uall", "--ignored=matching",
	}
}

func runLocalCommandLimited(ctx context.Context, limit int64, env []string, name string, args ...string) ([]byte, bool, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, name, args...)
	configureHiddenChild(cmd)
	if env != nil {
		cmd.Env = env
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	truncated := false
	if int64(len(raw)) > limit {
		raw = raw[:limit]
		truncated = true
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil && !truncated {
		return nil, false, readErr
	}
	if waitErr != nil && !truncated {
		return raw, false, waitErr
	}
	return raw, truncated, nil
}

// probeLocalGitStatus runs read-only git status commands directly (without a
// shell) for local terminals when LocalFiles is enabled.
func (connector *Connector) probeLocalGitStatus(ctx context.Context, directory string) (files.GitProbeResult, error) {
	if !connector.options.LocalFiles {
		return files.GitProbeResult{}, fault.New(403, "local_files_disabled", "当前模式禁止读取服务端本机文件。")
	}
	dir, err := resolveLocalGitDir(directory)
	if err != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	execCtx, cancel := context.WithTimeout(ctx, files.GitStatusTimeout)
	defer cancel()
	env := localGitEnv(os.Environ())
	rootOut, _, err := runLocalCommandLimited(execCtx, 16*1024, env, "git", localGitRevParseArgs(dir)...)
	if err != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	repoRoot := strings.TrimRight(string(rootOut), "\r\n")
	if repoRoot == "" {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	porcelain, truncated, err := runLocalCommandLimited(
		execCtx,
		files.GitStatusOutputLimit,
		env,
		"git", localGitStatusArgs(dir)...,
	)
	if err != nil && !truncated {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	if execCtx.Err() != nil {
		return files.GitProbeResult{IsRepo: false}, nil
	}
	normalizedRoot := filepath.ToSlash(repoRoot)
	if truncated {
		porcelain = files.MarkGitPorcelainTruncated(porcelain)
		slog.Warn("local git status output truncated", "repoRoot", normalizedRoot, "limit", files.GitStatusOutputLimit)
	}
	return files.GitProbeResult{
		IsRepo:    true,
		RepoRoot:  normalizedRoot,
		Porcelain: porcelain,
	}, nil
}
