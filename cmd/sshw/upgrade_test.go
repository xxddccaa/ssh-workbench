package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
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
