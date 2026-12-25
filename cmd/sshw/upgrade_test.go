package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	got, err := extractBinary(tarBuf.Bytes(), "tar.gz", "sshw")
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("extract tar.gz = %q, %v", got, err)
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
	gotZip, err := extractBinary(zipBuf.Bytes(), "zip", "sshw.exe")
	if err != nil || !bytes.Equal(gotZip, payload) {
		t.Fatalf("extract zip = %q, %v", gotZip, err)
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
	if err := verifyArchiveChecksum(payload, sums, "sshw_0.5.0_darwin_arm64.tar.gz"); err != nil {
		t.Fatalf("valid checksum rejected: %v", err)
	}
	if err := verifyArchiveChecksum(payload, sums, "missing.tar.gz"); err == nil {
		t.Fatal("missing checksum entry did not fail closed")
	}
	if err := verifyArchiveChecksum(payload, []byte("not-hex  sshw_0.5.0_darwin_arm64.tar.gz\n"), "sshw_0.5.0_darwin_arm64.tar.gz"); err == nil {
		t.Fatal("malformed checksum did not fail closed")
	}
	if err := verifyArchiveChecksum([]byte("tampered"), sums, "sshw_0.5.0_darwin_arm64.tar.gz"); err == nil {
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
		got, err := downloadBytesWithProgress(srv.Client(), srv.URL, 1024, downloadOptions{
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
		got, err := downloadBytesWithProgress(srv.Client(), srv.URL, 1024, downloadOptions{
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
		if got, err := downloadBytesWithProgress(srv.Client(), srv.URL, 1024, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &ttyBuf,
			progressTTY: true,
		}); err != nil || string(got) != "chunk-one-chunk-two" {
			t.Fatalf("TTY unknown-length download failed: %q %v", got, err)
		}
		if out := ttyBuf.String(); !strings.Contains(out, "\r") || !strings.Contains(out, "MiB") || strings.Contains(out, "%") || !strings.HasSuffix(out, "\n") {
			t.Fatalf("unexpected TTY unknown-length output: %q", out)
		}
		if got, err := downloadBytesWithProgress(srv.Client(), srv.URL, 1024, downloadOptions{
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
		_, err := downloadBytesWithProgress(srv.Client(), srv.URL, 2048, downloadOptions{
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
		if _, err := downloadBytesWithProgress(srv.Client(), srv.URL, 8, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &progress,
			progressTTY: true,
		}); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error, got %v", err)
		}
		if out := progress.String(); out != "" && !strings.HasSuffix(out, "\n") {
			t.Fatalf("aborted oversized TTY progress did not end with newline: %q", out)
		}
		got, err := downloadBytesWithProgress(srv.Client(), srv.URL, 16, downloadOptions{
			idleTimeout: 200 * time.Millisecond,
			progressOut: &progress,
			progressTTY: false,
		})
		if err != nil || string(got) != "0123456789ABCDEF" {
			t.Fatalf("exact-limit streaming download failed: %q %v", got, err)
		}
	})
}
