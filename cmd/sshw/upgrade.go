package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const defaultRepo = "xxddccaa/ssh-workbench"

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
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	repoValue := strings.TrimSpace(*repo)
	if err := validateUpgradeRepo(repoValue); err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	tag := strings.TrimSpace(*targetVersion)
	if tag == "" {
		resolved, err := latestReleaseTag(client, repoValue)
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
	fmt.Printf("正在下载 %s (%s)...\n", archiveName, tag)
	archiveBytes, err := downloadBytes(client, baseURL+"/"+archiveName, 128<<20)
	if err != nil {
		return fmt.Errorf("download %s: %w", archiveName, err)
	}
	// Fail closed: never install a release binary without a valid SHA256SUMS match.
	sumsBytes, err := downloadBytes(client, baseURL+"/SHA256SUMS", 1<<20)
	if err != nil {
		return fmt.Errorf("download SHA256SUMS: %w", err)
	}
	if err := verifyArchiveChecksum(archiveBytes, sumsBytes, archiveName); err != nil {
		return err
	}
	binaryName := "sshw"
	if runtime.GOOS == "windows" {
		binaryName = "sshw.exe"
	}
	binaryData, err := extractBinary(archiveBytes, ext, binaryName)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	if err := replaceBinary(executable, binaryData); err != nil {
		return err
	}
	fmt.Printf("升级完成：%s -> %s (%s)\n", version, ver, executable)
	return nil
}

func verifyArchiveChecksum(archiveBytes, sumsBytes []byte, archiveName string) error {
	expected := findChecksum(sumsBytes, archiveName)
	if !validSHA256Hex.MatchString(expected) {
		return fmt.Errorf("SHA256SUMS 中缺少 %s 的有效 SHA-256 校验值，已拒绝安装", archiveName)
	}
	actual := sha256Hex(archiveBytes)
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("SHA-256 校验失败: expected %s, got %s", expected, actual)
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

func extractBinary(archiveBytes []byte, ext, binaryName string) ([]byte, error) {
	const binaryLimit = 128 << 20
	if ext == "zip" {
		reader, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
		if err != nil {
			return nil, err
		}
		for _, file := range reader.File {
			if filepath.Base(file.Name) == binaryName && !file.FileInfo().IsDir() {
				rc, err := file.Open()
				if err != nil {
					return nil, err
				}
				data, readErr := io.ReadAll(io.LimitReader(rc, binaryLimit+1))
				_ = rc.Close()
				if readErr != nil {
					return nil, readErr
				}
				if int64(len(data)) > binaryLimit {
					return nil, fmt.Errorf("%s exceeds %d-byte limit", binaryName, binaryLimit)
				}
				return data, nil
			}
		}
		return nil, fmt.Errorf("%s not found in zip archive", binaryName)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag == tar.TypeReg && filepath.Base(header.Name) == binaryName {
			data, readErr := io.ReadAll(io.LimitReader(tr, binaryLimit+1))
			if readErr != nil {
				return nil, readErr
			}
			if int64(len(data)) > binaryLimit {
				return nil, fmt.Errorf("%s exceeds %d-byte limit", binaryName, binaryLimit)
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("%s not found in tar.gz archive", binaryName)
}

func replaceBinary(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".sshw-upgrade-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	var backup string
	if runtime.GOOS == "windows" {
		backup = target + ".old"
		_ = os.Remove(backup)
		if err := os.Rename(target, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, target); err != nil {
		if backup != "" {
			// Roll back the original executable so a failed rename never orphans sshw.exe.
			_ = os.Rename(backup, target)
		}
		return err
	}
	cleanup = false
	return nil
}
