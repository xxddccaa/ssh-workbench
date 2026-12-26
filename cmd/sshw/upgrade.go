package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

const (
	defaultRepo = "xxddccaa/ssh-workbench"

	upgradeMetadataTimeout     = 60 * time.Second
	upgradeDialTimeout         = 15 * time.Second
	upgradeTLSHandshakeTimeout = 15 * time.Second
	upgradeHeaderTimeout       = 30 * time.Second
	upgradeReadIdleTimeout     = 30 * time.Second
	upgradeProgressInterval    = 200 * time.Millisecond
	upgradeNonTTYByteStep      = 8 << 20
	upgradeArchiveLimit        = 128 << 20
	upgradeSumsLimit           = 1 << 20
)

var (
	validRepoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validTagPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	validSHA256Hex   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

func validateUpgradeRepo(repo string) error {
	if !validRepoPattern.MatchString(repo) || strings.Contains(repo, "..") {
		return fmt.Errorf("无效的仓库格式 %q（应为 owner/repo）", repo)
	}
	return nil
}

func validateUpgradeTag(tag string) error {
	if !validTagPattern.MatchString(tag) || strings.Contains(tag, "..") {
		return fmt.Errorf("无效的版本标签 %q", tag)
	}
	return nil
}

func upgradeCommand(arguments []string) error {
	flags := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	repo := flags.String("repo", defaultRepo, "GitHub repository (owner/name)")
	targetVersion := flags.String("version", "", "target release tag (default: latest)")
	dataDir := flags.String("data-dir", "", "application data directory to inspect for a running server")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	repoValue := strings.TrimSpace(*repo)
	if err := validateUpgradeRepo(repoValue); err != nil {
		return err
	}
	metadataClient := newUpgradeMetadataClient()
	downloadClient := newUpgradeDownloadClient()
	tag := strings.TrimSpace(*targetVersion)
	if tag == "" {
		resolved, err := latestReleaseTag(metadataClient, repoValue)
		if err != nil {
			return err
		}
		tag = resolved
	}
	if err := validateUpgradeTag(tag); err != nil {
		return err
	}
	ver := strings.TrimPrefix(tag, "v")
	if ver == strings.TrimPrefix(version, "v") && *targetVersion == "" {
		fmt.Printf("已是最新版本：%s\n", version)
		return nil
	}
	ext := "tar.gz"
	if runtime.GOOS == "windows" {
		ext = "zip"
	}
	archiveName := fmt.Sprintf("sshw_%s_%s_%s.%s", ver, runtime.GOOS, runtime.GOARCH, ext)
	baseURL := fmt.Sprintf("https://github.com/%s/releases/download/%s", repoValue, tag)
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(executable); resolveErr == nil {
		executable = resolved
	}
	workDirectory := filepath.Dir(executable)
	fmt.Printf("正在下载 %s (%s)...\n", archiveName, tag)
	archivePath, archiveDigest, err := downloadArchiveWithProgress(downloadClient, baseURL+"/"+archiveName, workDirectory, upgradeArchiveLimit, downloadOptions{
		idleTimeout: upgradeReadIdleTimeout,
		progressOut: os.Stdout,
		progressTTY: isTerminalWriter(os.Stdout),
	})
	if err != nil {
		return fmt.Errorf("download %s: %w", archiveName, err)
	}
	defer os.Remove(archivePath)
	// Fail closed: never install a release binary without a valid SHA256SUMS match.
	sumsBytes, err := downloadBytes(metadataClient, baseURL+"/SHA256SUMS", upgradeSumsLimit)
	if err != nil {
		return fmt.Errorf("download SHA256SUMS: %w", err)
	}
	if err := verifyArchiveChecksumDigest(archiveDigest, sumsBytes, archiveName); err != nil {
		return err
	}
	binaryName := "sshw"
	if runtime.GOOS == "windows" {
		binaryName = "sshw.exe"
	}
	stagedBinary, err := extractBinaryToFile(archivePath, ext, binaryName, workDirectory)
	if err != nil {
		return err
	}
	defer os.Remove(stagedBinary)
	if err := replaceBinary(executable, stagedBinary); err != nil {
		return err
	}
	fmt.Printf("升级完成：%s -> %s (%s)\n", version, ver, executable)
	if probeDirectory := upgradeProbeDataDir(*dataDir); probeDirectory != "" {
		if response, running := runningServerStatus(probeDirectory); running {
			managed := runningServerManagedByAutostart(response.PID)
			fmt.Println(upgradeRunningServerHint(runtime.GOOS, response.PID, managed, *dataDir))
		}
	}
	return nil
}

func upgradeDefaultDataDir() (string, error) {
	configDirectory, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDirectory, "ssh-workbench"), nil
}

func upgradeProbeDataDir(configured string) string {
	if configured != "" {
		return configured
	}
	resolved, err := upgradeDefaultDataDir()
	if err != nil {
		return ""
	}
	return resolved
}

func runningServerManagedByAutostart(pid int) bool {
	state, err := queryAutostart()
	if err != nil {
		return false
	}
	return autostartMatchesPID(state, pid)
}

func autostartMatchesPID(state autostartState, pid int) bool {
	return pid > 0 && state.Loaded && state.PID > 0 && state.PID == pid
}

func upgradeRunningServerHint(goos string, pid int, managedByAutostart bool, dataDir string) string {
	pidText := ""
	if pid > 0 {
		pidText = fmt.Sprintf(" (PID %d)", pid)
	}
	if managedByAutostart {
		switch goos {
		case "darwin":
			return fmt.Sprintf("检测到后台服务仍在运行%s，且由 LaunchAgent 托管。请重启服务以应用新版本：launchctl kickstart -k gui/$(id -u)/com.sshworkbench.sshw", pidText)
		case "linux":
			return fmt.Sprintf("检测到后台服务仍在运行%s，且由 systemd 用户服务托管。请重启服务以应用新版本：systemctl --user restart sshw.service", pidText)
		}
	}
	if dataDir != "" {
		return fmt.Sprintf("检测到后台服务仍在运行%s。请先停止该进程：执行 `sshw stop` 时复用与启动时相同的 `--data-dir` 参数（相对路径需在原工作目录执行），再使用原启动参数重新启动以应用新版本。", pidText)
	}
	return fmt.Sprintf("检测到后台服务仍在运行%s。请先停止该进程（如 `sshw stop`），再使用原启动参数重新启动以应用新版本。", pidText)
}

func verifyArchiveChecksumDigest(actualHex string, sumsBytes []byte, archiveName string) error {
	expected := findChecksum(sumsBytes, archiveName)
	if !validSHA256Hex.MatchString(expected) {
		return fmt.Errorf("SHA256SUMS 中缺少 %s 的有效 SHA-256 校验值，已拒绝安装", archiveName)
	}
	if !strings.EqualFold(actualHex, expected) {
		return fmt.Errorf("SHA-256 校验失败: expected %s, got %s", expected, actualHex)
	}
	return nil
}

func latestReleaseTag(client *http.Client, repo string) (string, error) {
	if tag, err := latestReleaseTagFromRedirect(client, fmt.Sprintf("https://github.com/%s/releases/latest", repo)); err == nil && tag != "" {
		return tag, nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "sshw/"+version)
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub API returned %s", response.Status)
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	if payload.TagName == "" {
		return "", fmt.Errorf("latest release tag not found")
	}
	return payload.TagName, nil
}

func latestReleaseTagFromRedirect(client *http.Client, latestURL string) (string, error) {
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	request, err := http.NewRequest(http.MethodHead, latestURL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "sshw/"+version)
	response, err := noRedirect.Do(request)
	if err != nil {
		return "", err
	}
	response.Body.Close()
	if tag := tagFromReleaseURL(response.Header.Get("Location")); tag != "" {
		return tag, nil
	}
	if response.StatusCode == http.StatusMethodNotAllowed {
		request, err = http.NewRequest(http.MethodGet, latestURL, nil)
		if err != nil {
			return "", err
		}
		request.Header.Set("User-Agent", "sshw/"+version)
		response, err = noRedirect.Do(request)
		if err != nil {
			return "", err
		}
		response.Body.Close()
		if tag := tagFromReleaseURL(response.Header.Get("Location")); tag != "" {
			return tag, nil
		}
	}
	return "", fmt.Errorf("redirect tag not found in %s", latestURL)
}

func tagFromReleaseURL(location string) string {
	const marker = "/releases/tag/"
	idx := strings.Index(location, marker)
	if idx < 0 {
		return ""
	}
	tag := location[idx+len(marker):]
	if q := strings.IndexAny(tag, "?#"); q >= 0 {
		tag = tag[:q]
	}
	return strings.TrimSuffix(tag, "/")
}

func newUpgradeMetadataClient() *http.Client {
	return &http.Client{Timeout: upgradeMetadataTimeout}
}

func newUpgradeDownloadClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   upgradeDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = upgradeTLSHandshakeTimeout
	transport.ResponseHeaderTimeout = upgradeHeaderTimeout
	return &http.Client{
		Transport: transport,
		// No overall Timeout: large archive downloads rely on transport timeouts
		// above and per-read idle timeout protection during streaming.
	}
}

func isTerminalWriter(w io.Writer) bool {
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(file.Fd()))
}

type downloadOptions struct {
	idleTimeout      time.Duration
	progressOut      io.Writer
	progressTTY      bool
	progressInterval time.Duration
}

type upgradeProgress struct {
	out           io.Writer
	tty           bool
	total         int64
	interval      time.Duration
	lastEmit      time.Time
	lastMilestone int
	nextByteMark  int64
	wroteAny      bool
}

func newUpgradeProgress(out io.Writer, tty bool, total int64, interval time.Duration) *upgradeProgress {
	if out == nil {
		return nil
	}
	if interval <= 0 {
		interval = upgradeProgressInterval
	}
	return &upgradeProgress{
		out:           out,
		tty:           tty,
		total:         total,
		interval:      interval,
		lastMilestone: -1,
		nextByteMark:  upgradeNonTTYByteStep,
	}
}

func progressPercent(current, total int64) int {
	if total <= 0 {
		return 0
	}
	if current >= total {
		return 100
	}
	return int((current * 100) / total)
}

func formatMiB(n int64) string {
	return fmt.Sprintf("%.2f MiB", float64(n)/(1024*1024))
}

func (p *upgradeProgress) update(current int64) {
	if p == nil {
		return
	}
	if p.tty {
		now := time.Now()
		if p.wroteAny && now.Sub(p.lastEmit) < p.interval {
			return
		}
		p.lastEmit = now
		p.wroteAny = true
		if p.total > 0 {
			fmt.Fprintf(p.out, "\r下载进度：%3d%% (%s / %s)", progressPercent(current, p.total), formatMiB(current), formatMiB(p.total))
		} else {
			fmt.Fprintf(p.out, "\r已下载：%s", formatMiB(current))
		}
		return
	}
	if p.total > 0 {
		pct := progressPercent(current, p.total)
		milestone := (pct / 25) * 25
		if milestone >= 25 && milestone < 100 && milestone > p.lastMilestone {
			p.lastMilestone = milestone
			p.wroteAny = true
			fmt.Fprintf(p.out, "下载进度：%d%% (%s / %s)\n", pct, formatMiB(current), formatMiB(p.total))
		}
		return
	}
	if current >= p.nextByteMark {
		p.nextByteMark = ((current / upgradeNonTTYByteStep) + 1) * upgradeNonTTYByteStep
		p.wroteAny = true
		fmt.Fprintf(p.out, "已下载：%s\n", formatMiB(current))
	}
}

func (p *upgradeProgress) finish(current int64, ok bool) {
	if p == nil {
		return
	}
	if p.tty {
		if ok {
			if p.total > 0 {
				fmt.Fprintf(p.out, "\r下载进度：100%% (%s / %s)\n", formatMiB(current), formatMiB(p.total))
			} else {
				fmt.Fprintf(p.out, "\r已下载：%s\n", formatMiB(current))
			}
		} else if p.wroteAny {
			fmt.Fprintln(p.out)
		}
		return
	}
	if ok {
		if p.total > 0 {
			fmt.Fprintf(p.out, "下载进度：100%% (%s / %s)\n", formatMiB(current), formatMiB(p.total))
		} else {
			fmt.Fprintf(p.out, "已下载：%s\n", formatMiB(current))
		}
	}
}

func downloadBytes(client *http.Client, url string, limit int64) ([]byte, error) {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "sshw/"+version)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d-byte safety limit", limit)
	}
	return data, nil
}

func downloadArchiveWithProgress(client *http.Client, url, directory string, limit int64, opts downloadOptions) (string, string, error) {
	file, err := os.CreateTemp(directory, ".sshw-archive-*")
	if err != nil {
		return "", "", fmt.Errorf("create temporary archive in %s: %w", directory, err)
	}
	path := file.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = file.Close()
			_ = os.Remove(path)
		}
	}()
	_, digest, err := downloadStreamWithProgress(client, url, limit, file, opts)
	if err != nil {
		return "", "", err
	}
	if err := file.Sync(); err != nil {
		return "", "", err
	}
	if err := file.Close(); err != nil {
		return "", "", err
	}
	cleanup = false
	return path, digest, nil
}

func downloadStreamWithProgress(client *http.Client, url string, limit int64, destination io.Writer, opts downloadOptions) (int64, string, error) {
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	request.Header.Set("User-Agent", "sshw/"+version)
	response, err := client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("HTTP %s", response.Status)
	}

	var (
		timerMu  sync.Mutex
		timer    *time.Timer
		finished bool
		timedOut atomic.Bool
	)
	if opts.idleTimeout > 0 {
		timer = time.AfterFunc(opts.idleTimeout, func() {
			timerMu.Lock()
			if finished {
				timerMu.Unlock()
				return
			}
			timedOut.Store(true)
			timerMu.Unlock()
			cancelReq()
			_ = response.Body.Close()
		})
	}
	stopTimer := func() {
		timerMu.Lock()
		finished = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
	}
	defer stopTimer()
	resetIdle := func() {
		if timer == nil {
			return
		}
		timerMu.Lock()
		if !finished && !timedOut.Load() {
			timer.Reset(opts.idleTimeout)
		}
		timerMu.Unlock()
	}

	progress := newUpgradeProgress(opts.progressOut, opts.progressTTY, response.ContentLength, opts.progressInterval)
	hasher := sha256.New()
	buf := make([]byte, 32*1024)
	reader := io.LimitReader(response.Body, limit+1)
	var total int64
	completed := false
	defer func() {
		progress.finish(total, completed)
	}()
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			if total+int64(n) > limit {
				return 0, "", fmt.Errorf("response exceeds %d-byte safety limit", limit)
			}
			if _, err := destination.Write(buf[:n]); err != nil {
				return 0, "", err
			}
			hasher.Write(buf[:n])
			total += int64(n)
			resetIdle()
			progress.update(total)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			if timedOut.Load() {
				return 0, "", fmt.Errorf("download idle timeout after %s", opts.idleTimeout)
			}
			return 0, "", readErr
		}
	}
	stopTimer()
	if total > limit {
		return 0, "", fmt.Errorf("response exceeds %d-byte safety limit", limit)
	}
	completed = true
	return total, hex.EncodeToString(hasher.Sum(nil)), nil
}

func findChecksum(sums []byte, filename string) string {
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && filepath.Base(strings.TrimPrefix(fields[1], "*")) == filename {
			return fields[0]
		}
	}
	return ""
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func extractBinaryToFile(archivePath, ext, binaryName, directory string) (string, error) {
	const binaryLimit = 128 << 20
	archiveFile, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer archiveFile.Close()
	staged, err := os.CreateTemp(directory, ".sshw-binary-*")
	if err != nil {
		return "", err
	}
	stagedPath := staged.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = staged.Close()
			_ = os.Remove(stagedPath)
		}
	}()
	copyBinary := func(source io.Reader) error {
		written, err := io.Copy(staged, io.LimitReader(source, binaryLimit+1))
		if err != nil {
			return err
		}
		if written > binaryLimit {
			return fmt.Errorf("%s exceeds %d-byte limit", binaryName, binaryLimit)
		}
		return nil
	}
	if ext == "zip" {
		info, err := archiveFile.Stat()
		if err != nil {
			return "", err
		}
		reader, err := zip.NewReader(archiveFile, info.Size())
		if err != nil {
			return "", err
		}
		found := false
		for _, file := range reader.File {
			if filepath.Base(file.Name) == binaryName && !file.FileInfo().IsDir() {
				rc, err := file.Open()
				if err != nil {
					return "", err
				}
				copyErr := copyBinary(rc)
				closeErr := rc.Close()
				if copyErr != nil {
					return "", copyErr
				}
				if closeErr != nil {
					return "", closeErr
				}
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("%s not found in zip archive", binaryName)
		}
	} else {
		gz, err := gzip.NewReader(archiveFile)
		if err != nil {
			return "", err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		found := false
		for {
			header, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			if header.Typeflag == tar.TypeReg && filepath.Base(header.Name) == binaryName {
				if err := copyBinary(tr); err != nil {
					return "", err
				}
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("%s not found in tar.gz archive", binaryName)
		}
	}
	if err := staged.Chmod(0o755); err != nil {
		return "", err
	}
	if err := staged.Close(); err != nil {
		return "", err
	}
	cleanup = false
	return stagedPath, nil
}

func replaceBinary(target, stagedPath string) error {
	staged, err := os.OpenFile(stagedPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := staged.Chmod(0o755); err != nil {
		staged.Close()
		return err
	}
	if err := staged.Sync(); err != nil {
		staged.Close()
		return err
	}
	if err := staged.Close(); err != nil {
		return err
	}
	var backup string
	if runtime.GOOS == "windows" {
		backup = windowsReplacementBackupPath(target, os.Getpid(), time.Now())
		if err := os.Rename(target, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(stagedPath, target); err != nil {
		if backup != "" {
			// Roll back the original executable so a failed rename never orphans sshw.exe.
			_ = os.Rename(backup, target)
		}
		return err
	}
	if backup != "" {
		cleanupStaleWindowsBackups(target, backup)
	}
	if runtime.GOOS != "windows" {
		syncDirectoryBestEffort(filepath.Dir(target))
	}
	return nil
}

func windowsReplacementBackupPath(target string, pid int, now time.Time) string {
	defaultBackup := target + ".old"
	info, err := os.Lstat(defaultBackup)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return defaultBackup
	case err != nil:
		return fmt.Sprintf("%s.old.%d.%d", target, pid, now.UnixNano())
	case !info.Mode().IsRegular():
		return fmt.Sprintf("%s.old.%d.%d", target, pid, now.UnixNano())
	}
	if err := os.Remove(defaultBackup); err == nil || errors.Is(err, os.ErrNotExist) {
		return defaultBackup
	}
	return fmt.Sprintf("%s.old.%d.%d", target, pid, now.UnixNano())
}

func cleanupStaleWindowsBackups(target, keep string) {
	directory := filepath.Dir(target)
	base := filepath.Base(target)
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !isStaleWindowsBackup(name, base) {
			continue
		}
		candidate := filepath.Join(directory, name)
		if candidate == keep {
			continue
		}
		_ = os.Remove(candidate)
	}
}

func isStaleWindowsBackup(name, base string) bool {
	if name == base+".old" {
		return true
	}
	suffix, ok := strings.CutPrefix(name, base+".old.")
	if !ok {
		return false
	}
	parts := strings.Split(suffix, ".")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return false
			}
		}
	}
	return true
}

func syncDirectoryBestEffort(directory string) {
	handle, err := os.Open(directory)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}
