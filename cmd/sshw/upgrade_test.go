package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindChecksumAndExtractBinary(t *testing.T) {
	sums := []byte("abcd1234  sshw_0.3.0_darwin_arm64.tar.gz\n9999eeee *sshw_0.3.0_windows_amd64.zip\n")
	if got := findChecksum(sums, "sshw_0.3.0_darwin_arm64.tar.gz"); got != "abcd1234" {
		t.Fatalf("findChecksum tar.gz = %q", got)
	}
	if got := findChecksum(sums, "sshw_0.3.0_windows_amd64.zip"); got != "9999eeee" {
		t.Fatalf("findChecksum binary-mode *zip = %q", got)
	}
	if got := findChecksum(sums, "missing.tar.gz"); got != "" {
		t.Fatalf("expected empty checksum for missing file, got %q", got)
	}

	var tarBuf bytes.Buffer
	gw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gw)
	payload := []byte("fake-binary")
	if err := tw.WriteHeader(&tar.Header{Name: "sshw_0.3.0_darwin_arm64/sshw", Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gw.Close()
	archiveDirectory := t.TempDir()
	stageDirectory := t.TempDir()
	tarPath := filepath.Join(archiveDirectory, "sshw_0.3.0_darwin_arm64.tar.gz")
	if err := os.WriteFile(tarPath, tarBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	stagedTar, err := extractBinaryToFile(tarPath, "tar.gz", "sshw", stageDirectory)
	if err != nil {
		t.Fatal(err)
	}
	gotTar, err := os.ReadFile(stagedTar)
	if err != nil || !bytes.Equal(gotTar, payload) {
		t.Fatalf("extract tar.gz = %q, %v", gotTar, err)
	}
	tarInfo, err := os.Stat(stagedTar)
	if err != nil {
		t.Fatal(err)
	}
	if mode := tarInfo.Mode().Perm(); mode != 0o755 {
		t.Fatalf("staged tar binary mode = %o, want 755", mode)
	}

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	fw, err := zw.Create("sshw_0.3.0_windows_amd64/sshw.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	zipPath := filepath.Join(archiveDirectory, "sshw_0.3.0_windows_amd64.zip")
	if err := os.WriteFile(zipPath, zipBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	stagedZip, err := extractBinaryToFile(zipPath, "zip", "sshw.exe", stageDirectory)
	if err != nil {
		t.Fatal(err)
	}
	gotZip, err := os.ReadFile(stagedZip)
	if err != nil || !bytes.Equal(gotZip, payload) {
		t.Fatalf("extract zip = %q, %v", gotZip, err)
	}

	beforeEntries, err := os.ReadDir(stageDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if missingPath, missingErr := extractBinaryToFile(tarPath, "tar.gz", "missing-binary", stageDirectory); missingErr == nil || missingPath != "" {
		t.Fatalf("expected missing binary failure, got path=%q err=%v", missingPath, missingErr)
	}
	afterEntries, err := os.ReadDir(stageDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("staging directory leaked temporary files: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}
}

func TestTagFromReleaseURL(t *testing.T) {
	cases := map[string]string{
		"https://github.com/xxddccaa/ssh-workbench/releases/tag/v0.3.0":           "v0.3.0",
		"https://github.com/xxddccaa/ssh-workbench/releases/tag/v0.3.1/?utm=test": "v0.3.1",
		"/xxddccaa/ssh-workbench/releases/tag/v1.0.0#top":                         "v1.0.0",
		"https://github.com/xxddccaa/ssh-workbench/releases":                      "",
	}
	for input, want := range cases {
		if got := tagFromReleaseURL(input); got != want {
			t.Fatalf("tagFromReleaseURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestUpgradeValidationAndFailClosedChecksum(t *testing.T) {
	if err := validateUpgradeRepo("xxddccaa/ssh-workbench"); err != nil {
		t.Fatalf("valid repo rejected: %v", err)
	}
	for _, bad := range []string{"", "no-slash", "a/b/c", "../evil/repo", "owner/repo?x=1"} {
		if validateUpgradeRepo(bad) == nil {
			t.Fatalf("invalid repo accepted: %q", bad)
		}
	}
	if err := validateUpgradeTag("v0.5.1-beta.1"); err != nil {
		t.Fatalf("valid tag rejected: %v", err)
	}
	for _, bad := range []string{"", "../v1", "v1/v2", "v1?foo=bar"} {
		if validateUpgradeTag(bad) == nil {
			t.Fatalf("invalid tag accepted: %q", bad)
		}
	}

	payload := []byte("release-archive-bytes")
	goodSum := sha256Hex(payload)
	sums := []byte(goodSum + "  sshw_0.5.0_darwin_arm64.tar.gz\n")
	if err := verifyArchiveChecksumDigest(goodSum, sums, "sshw_0.5.0_darwin_arm64.tar.gz"); err != nil {
		t.Fatalf("valid checksum rejected: %v", err)
	}
	if err := verifyArchiveChecksumDigest(goodSum, sums, "missing.tar.gz"); err == nil {
		t.Fatal("missing checksum entry did not fail closed")
	}
	if err := verifyArchiveChecksumDigest(goodSum, []byte("not-hex  sshw_0.5.0_darwin_arm64.tar.gz\n"), "sshw_0.5.0_darwin_arm64.tar.gz"); err == nil {
		t.Fatal("malformed checksum did not fail closed")
	}
	if err := verifyArchiveChecksumDigest(sha256Hex([]byte("tampered")), sums, "sshw_0.5.0_darwin_arm64.tar.gz"); err == nil {
		t.Fatal("mismatched checksum did not fail closed")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789ABCDEF"))
	}))
	defer srv.Close()
	if _, err := downloadBytes(srv.Client(), srv.URL, 8); err == nil {
		t.Fatal("oversized download silently truncated instead of failing")
	}
	got, err := downloadBytes(srv.Client(), srv.URL, 16)
	if err != nil || string(got) != "0123456789ABCDEF" {
		t.Fatalf("exact-limit download failed: %q %v", got, err)
	}
}

func TestUpgradeClientSeparation(t *testing.T) {
	metadataClient := newUpgradeMetadataClient()
	if metadataClient.Timeout <= 0 {
		t.Fatalf("metadata client must keep a finite timeout, got %v", metadataClient.Timeout)
	}
	downloadClient := newUpgradeDownloadClient()
	if downloadClient.Timeout != 0 {
		t.Fatalf("download client must not set overall Timeout, got %v", downloadClient.Timeout)
	}
	transport, ok := downloadClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport on download client, got %T", downloadClient.Transport)
	}
	if transport.DialContext == nil || transport.TLSHandshakeTimeout <= 0 || transport.ResponseHeaderTimeout <= 0 {
		t.Fatalf("download client transport timeouts incomplete: dial=%v tls=%v header=%v",
			transport.DialContext != nil, transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout)
	}
}

func TestUpgradeStreamingDownloadProgressAndIdleTimeout(t *testing.T) {
	t.Run("slow stream succeeds past idle window with TTY progress", func(t *testing.T) {
		chunks := []string{"0123456789", "abcdefghij", "0123456789", "abcdefghij", "0123456789"}
		total := len(chunks) * 10
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", total))
			flusher := w.(http.Flusher)
			for i, chunk := range chunks {
				if _, err := w.Write([]byte(chunk)); err != nil {
					return
				}
				flusher.Flush()
				if i < len(chunks)-1 {
					select {
					case <-time.After(30 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
				}
			}
		}))
		defer srv.Close()

		var progress bytes.Buffer
		start := time.Now()
		got, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 1024, downloadOptions{
			idleTimeout:      80 * time.Millisecond,
			progressOut:      &progress,
			progressTTY:      true,
			progressInterval: 10 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("slow stream failed unexpectedly: %v", err)
		}
		if want := strings.Join(chunks, ""); string(got) != want {
			t.Fatalf("downloaded %q, want %q", got, want)
		}
		if elapsed < 100*time.Millisecond {
			t.Fatalf("expected slow stream to span longer than idleTimeout (80ms), took %v", elapsed)
		}
		out := progress.String()
		if !strings.Contains(out, "\r") || !strings.Contains(out, "%") || !strings.Contains(out, "MiB") || !strings.Contains(out, "100%") || !strings.HasSuffix(out, "\n") {
			t.Fatalf("unexpected TTY progress output: %q", out)
		}
	})

	t.Run("non-TTY known length emits concise milestones without carriage returns", func(t *testing.T) {
		chunks := []string{"0123456789", "abcdefghij", "0123456789", "abcdefghij", "0123456789"}
		total := len(chunks) * 10
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", total))
			flusher := w.(http.Flusher)
			for i, chunk := range chunks {
				if _, err := w.Write([]byte(chunk)); err != nil {
					return
				}
				flusher.Flush()
				if i < len(chunks)-1 {
					select {
					case <-time.After(15 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
				}
			}
		}))
		defer srv.Close()

		var progress bytes.Buffer
		got, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 1024, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &progress,
			progressTTY: false,
		})
		if err != nil {
			t.Fatalf("non-TTY download failed: %v", err)
		}
		if want := strings.Join(chunks, ""); string(got) != want {
			t.Fatalf("downloaded %q, want %q", got, want)
		}
		out := progress.String()
		if strings.Contains(out, "\r") {
			t.Fatalf("non-TTY progress must not contain carriage returns: %q", out)
		}
		if !strings.Contains(out, "MiB") || !strings.Contains(out, "100%") || !strings.HasSuffix(out, "\n") {
			t.Fatalf("unexpected non-TTY progress output: %q", out)
		}
		if lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n"); len(lines) < 2 || len(lines) > 4 {
			t.Fatalf("expected 2..4 milestone lines in non-TTY mode, got %d: %q", len(lines), out)
		}
	})

	t.Run("unknown Content-Length formats MiB for TTY and non-TTY", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			flusher := w.(http.Flusher)
			_, _ = w.Write([]byte("chunk-one-"))
			flusher.Flush()
			_, _ = w.Write([]byte("chunk-two"))
		}))
		defer srv.Close()

		var ttyBuf, nonTTYBuf bytes.Buffer
		if got, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 1024, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &ttyBuf,
			progressTTY: true,
		}); err != nil || string(got) != "chunk-one-chunk-two" {
			t.Fatalf("TTY unknown-length download failed: %q %v", got, err)
		}
		if out := ttyBuf.String(); !strings.Contains(out, "\r") || !strings.Contains(out, "MiB") || strings.Contains(out, "%") || !strings.HasSuffix(out, "\n") {
			t.Fatalf("unexpected TTY unknown-length output: %q", out)
		}
		if got, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 1024, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &nonTTYBuf,
			progressTTY: false,
		}); err != nil || string(got) != "chunk-one-chunk-two" {
			t.Fatalf("non-TTY unknown-length download failed: %q %v", got, err)
		}
		if out := nonTTYBuf.String(); strings.Contains(out, "\r") || !strings.Contains(out, "MiB") || strings.Contains(out, "%") || !strings.HasSuffix(out, "\n") {
			t.Fatalf("unexpected non-TTY unknown-length output: %q", out)
		}
	})

	t.Run("stalled server triggers idle timeout promptly", func(t *testing.T) {
		handlerDone := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(handlerDone)
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		var progress bytes.Buffer
		start := time.Now()
		_, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 2048, downloadOptions{
			idleTimeout:      60 * time.Millisecond,
			progressOut:      &progress,
			progressTTY:      true,
			progressInterval: 1 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected idle timeout error on stalled stream")
		}
		if !strings.Contains(err.Error(), "idle timeout") {
			t.Fatalf("expected idle timeout error, got %v", err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("idle timeout took too long: %v", elapsed)
		}
		if out := progress.String(); out != "" && !strings.HasSuffix(out, "\n") {
			t.Fatalf("aborted TTY progress did not end with newline: %q", out)
		}
		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("server handler did not exit after client idle timeout")
		}
	})

	t.Run("oversized streaming download fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("0123456789ABCDEF"))
		}))
		defer srv.Close()

		var progress bytes.Buffer
		if _, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 8, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &progress,
			progressTTY: true,
		}); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error, got %v", err)
		}
		if out := progress.String(); out != "" && !strings.HasSuffix(out, "\n") {
			t.Fatalf("aborted oversized TTY progress did not end with newline: %q", out)
		}
		got, err := downloadBytesWithProgressForTest(srv.Client(), srv.URL, 16, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &progress,
			progressTTY: false,
		})
		if err != nil || string(got) != "0123456789ABCDEF" {
			t.Fatalf("exact-limit streaming download failed: %q %v", got, err)
		}
	})
}

func downloadBytesWithProgressForTest(client *http.Client, url string, limit int64, opts downloadOptions) ([]byte, error) {
	var buffer bytes.Buffer
	_, _, err := downloadStreamWithProgress(client, url, limit, &buffer, opts)
	return buffer.Bytes(), err
}

func TestDownloadArchiveWithProgressStreamsToDiskAndCleansUp(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	directory := t.TempDir()
	var progress bytes.Buffer
	archivePath, digest, err := downloadArchiveWithProgress(srv.Client(), srv.URL, directory, 4096, downloadOptions{
		idleTimeout: 500 * time.Millisecond,
		progressOut: &progress,
		progressTTY: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(archivePath) != directory {
		t.Fatalf("archive temp file created in %s, want %s", filepath.Dir(archivePath), directory)
	}
	if want := sha256Hex(payload); digest != want {
		t.Fatalf("archive digest = %s, want %s", digest, want)
	}
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("archive content mismatch: got %d bytes", len(data))
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("archive temp mode = %o, want 600", mode)
	}
	if out := progress.String(); !strings.Contains(out, "100%") {
		t.Fatalf("progress output missing completion: %q", out)
	}

	cleanupDirectory := t.TempDir()
	if _, _, err := downloadArchiveWithProgress(srv.Client(), srv.URL, cleanupDirectory, 16, downloadOptions{
		idleTimeout: 500 * time.Millisecond,
	}); err == nil || !strings.Contains(err.Error(), "safety limit") {
		t.Fatalf("expected safety limit error, got %v", err)
	}
	entries, err := os.ReadDir(cleanupDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("oversized download left temporary files: %v", entries)
	}
}

func TestReplaceBinarySyncsAndInstallsStagedFile(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "sshw")
	staged := filepath.Join(directory, ".sshw-binary-test")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("new-binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceBinary(target, staged); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new-binary" {
		t.Fatalf("target content = %q", data)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o755 {
		t.Fatalf("target mode = %o, want 755", mode)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged file still present after rename: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sshw" {
		t.Fatalf("unexpected files after replace: %v", entries)
	}
}

func TestWindowsReplacementBackupPath(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "sshw.exe")
	fixed := time.Unix(1700000000, 123)
	if got := windowsReplacementBackupPath(target, 42, fixed); got != target+".old" {
		t.Fatalf("missing .old should use default backup path, got %q", got)
	}
	if err := os.WriteFile(target+".old", []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := windowsReplacementBackupPath(target, 42, fixed); got != target+".old" {
		t.Fatalf("removable .old should use default backup path, got %q", got)
	}
	if _, err := os.Stat(target + ".old"); !os.IsNotExist(err) {
		t.Fatalf("default .old was not removed: %v", err)
	}
	// A non-empty directory cannot be removed by os.Remove, mirroring a locked .old file.
	if err := os.Mkdir(target+".old", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target+".old", "locked"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%s.old.%d.%d", target, 42, fixed.UnixNano())
	if got := windowsReplacementBackupPath(target, 42, fixed); got != want {
		t.Fatalf("locked .old should use unique backup path, got %q want %q", got, want)
	}
}

func TestCleanupStaleWindowsBackups(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "sshw.exe")
	staleDefault := target + ".old"
	staleUnique := target + ".old.11.22"
	keep := target + ".old.33.44"
	unrelated := filepath.Join(directory, "other.old")
	for _, path := range []string{target, staleDefault, staleUnique, keep, unrelated} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupStaleWindowsBackups(target, keep)
	for _, path := range []string{target, keep, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s to remain: %v", path, err)
		}
	}
	for _, path := range []string{staleDefault, staleUnique} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", path, err)
		}
	}
}

func TestUpgradeRunningServerHint(t *testing.T) {
	cases := []struct {
		name     string
		goos     string
		pid      int
		contains []string
	}{
		{
			name:     "darwin",
			goos:     "darwin",
			pid:      123,
			contains: []string{"PID 123", "launchctl kickstart -k gui/$(id -u)/com.sshworkbench.sshw"},
		},
		{
			name:     "linux",
			goos:     "linux",
			pid:      456,
			contains: []string{"PID 456", "systemctl --user restart sshw.service"},
		},
		{
			name:     "windows without pid",
			goos:     "windows",
			pid:      0,
			contains: []string{"重启服务"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			hint := upgradeRunningServerHint(testCase.goos, testCase.pid)
			for _, want := range testCase.contains {
				if !strings.Contains(hint, want) {
					t.Fatalf("hint %q missing %q", hint, want)
				}
			}
			if testCase.pid == 0 && strings.Contains(hint, "PID") {
				t.Fatalf("hint %q should not include PID when unknown", hint)
			}
		})
	}
}
