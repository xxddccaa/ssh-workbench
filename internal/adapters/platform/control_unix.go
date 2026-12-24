//go:build !windows

package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// ErrAlreadyRunning means another server already owns the control channel
// for this data directory.
var ErrAlreadyRunning = errors.New("a server is already running for this data directory")

// maxUnixSocketPath stays safely under macOS's 104-byte sun_path limit.
const maxUnixSocketPath = 96

func controlPath(dataDirectory string) string {
	direct := filepath.Join(dataDirectory, "control.sock")
	if len(direct) <= maxUnixSocketPath {
		return direct
	}
	absDir := dataDirectory
	if resolved, err := filepath.Abs(dataDirectory); err == nil {
		absDir = resolved
	}
	digest := sha256.Sum256([]byte(absDir))
	shortName := "s-" + hex.EncodeToString(digest[:8]) + ".sock"
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		privateDir := filepath.Join(runtimeDir, fmt.Sprintf("sshw-%d", os.Getuid()))
		candidate := filepath.Join(privateDir, shortName)
		if len(candidate) <= maxUnixSocketPath {
			return candidate
		}
	}
	// Always place fallback sockets inside a private 0700 user-owned directory,
	// never directly inside world-writable /tmp.
	tmpPrivateDir := filepath.Join(os.TempDir(), fmt.Sprintf("sshw-%d", os.Getuid()))
	candidate := filepath.Join(tmpPrivateDir, shortName)
	if len(candidate) <= maxUnixSocketPath {
		return candidate
	}
	return filepath.Join("/tmp", fmt.Sprintf("sshw-%d", os.Getuid()), shortName)
}

func verifyPrivateDir(directory string) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe control socket directory: " + directory)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return errors.New("control socket directory owned by another user: " + directory)
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("control socket directory must be private (0700): " + directory)
	}
	return nil
}

func ensurePrivateDir(directory string) error {
	if _, err := os.Lstat(directory); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe control socket directory: " + directory)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return errors.New("control socket directory owned by another user: " + directory)
	}
	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(directory, 0700); err != nil {
			return err
		}
	}
	return verifyPrivateDir(directory)
}

type lockedControlListener struct {
	net.Listener
	socketPath string
	lockFile   *os.File
	closeOnce  sync.Once
}

func (l *lockedControlListener) Close() error {
	var err error
	l.closeOnce.Do(func() {
		err = l.Listener.Close()
		_ = os.Remove(l.socketPath)
		if l.lockFile != nil {
			_ = syscall.Flock(int(l.lockFile.Fd()), syscall.LOCK_UN)
			_ = l.lockFile.Close()
		}
	})
	return err
}

// ListenControl acquires an exclusive non-blocking flock inside dataDirectory
// and creates a private Unix socket restricted to the current user.
func ListenControl(dataDirectory string) (net.Listener, error) {
	if err := ensurePrivateDir(dataDirectory); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dataDirectory, "sshw.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrAlreadyRunning
		}
		return nil, err
	}

	releaseLock := func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}

	filename := controlPath(dataDirectory)
	socketDir := filepath.Dir(filename)
	if socketDir != dataDirectory {
		if err := ensurePrivateDir(socketDir); err != nil {
			releaseLock()
			return nil, err
		}
	}
	if connection, err := (&net.Dialer{Timeout: time.Second}).Dial("unix", filename); err == nil {
		connection.Close()
		releaseLock()
		return nil, ErrAlreadyRunning
	}
	if info, err := os.Lstat(filename); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			releaseLock()
			return nil, errors.New("control path exists and is not a socket: " + filename)
		}
		_ = os.Remove(filename)
	}
	listener, err := net.Listen("unix", filename)
	if err != nil {
		releaseLock()
		return nil, err
	}
	if err := os.Chmod(filename, 0600); err != nil {
		_ = listener.Close()
		_ = os.Remove(filename)
		releaseLock()
		return nil, err
	}
	return &lockedControlListener{
		Listener:   listener,
		socketPath: filename,
		lockFile:   lockFile,
	}, nil
}

func DialControl(ctx context.Context, dataDirectory string) (net.Conn, error) {
	filename := controlPath(dataDirectory)
	if err := verifyPrivateDir(filepath.Dir(filename)); err != nil {
		return nil, err
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("control path is not a socket: " + filename)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return nil, errors.New("control socket owned by another user: " + filename)
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", filename)
}
