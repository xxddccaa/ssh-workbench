//go:build !windows

package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestControlSocketIsPrivateAndSingleInstance(test *testing.T) {
	directory, err := os.MkdirTemp("", "sshwb")
	if err != nil {
		test.Fatal(err)
	}
	defer os.RemoveAll(directory)
	listener, err := ListenControl(directory)
	if err != nil {
		test.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, "control.sock"))
	if err != nil || info.Mode().Perm() != 0600 {
		test.Fatalf("socket permissions: %v %v", info.Mode(), err)
	}
	if _, err := ListenControl(directory); !errors.Is(err, ErrAlreadyRunning) {
		test.Fatalf("second instance not detected: %v", err)
	}
	connection, err := DialControl(context.Background(), directory)
	if err != nil {
		test.Fatal(err)
	}
	connection.Close()
	listener.Close()
	replacement, err := ListenControl(directory)
	if err != nil {
		test.Fatal("stale socket not replaced", err)
	}
	replacement.Close()
}

func TestControlSocketSupportsLongDataDirectoryPaths(test *testing.T) {
	base, err := os.MkdirTemp("", "sshwb-long")
	if err != nil {
		test.Fatal(err)
	}
	defer os.RemoveAll(base)
	longDir := filepath.Join(base, "very-long-directory-segment-0123456789", "another-very-long-directory-segment-0123456789", "nested-data-dir")
	if err := os.MkdirAll(longDir, 0700); err != nil {
		test.Fatal(err)
	}
	listener, err := ListenControl(longDir)
	if err != nil {
		test.Fatalf("ListenControl failed for long path (%d bytes): %v", len(longDir), err)
	}
	defer listener.Close()
	if _, err := ListenControl(longDir); !errors.Is(err, ErrAlreadyRunning) {
		test.Fatalf("flock did not reject duplicate listener on long path: %v", err)
	}
	conn, err := DialControl(context.Background(), longDir)
	if err != nil {
		test.Fatalf("DialControl failed for long path: %v", err)
	}
	conn.Close()
}
