package sshtransport

import (
	"context"
	"errors"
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

// openSystemKnownHosts loads the user's OpenSSH known_hosts callback when it
// exists as a regular file within the size limit.
func openSystemKnownHosts() (ssh.HostKeyCallback, bool) {
	directory, err := sshDirectory()
	if err != nil {
		return nil, false
	}
	filename := filepath.Join(directory, "known_hosts")
	if info, err := os.Stat(filename); err != nil || !info.Mode().IsRegular() || info.Size() > 8*1024*1024 {
		return nil, false
	}
	callback, err := knownhosts.New(filename)
	if err != nil {
		return nil, false
	}
	return callback, true
}

type probePublicKey struct{}

func (probePublicKey) Type() string                              { return "invalid-probe" }
func (probePublicKey) Marshal() []byte                           { return []byte("sshw-known-hosts-probe") }
func (probePublicKey) Verify([]byte, *ssh.Signature) error       { return errors.New("probe key") }

// systemKnownHostKeyFormats returns the host key formats recorded for profile
// in the user's OpenSSH known_hosts file (for example "ssh-ed25519" or
// "ssh-rsa"), so KEX negotiation prefers matching pinned key types.
func systemKnownHostKeyFormats(profile hosts.Profile, remote net.Addr) []string {
	callback, ok := openSystemKnownHosts()
	if !ok {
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
	callback, ok := openSystemKnownHosts()
	if !ok {
		return ""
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
	return ""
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
