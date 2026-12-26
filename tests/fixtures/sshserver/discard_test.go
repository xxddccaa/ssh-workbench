package sshserver

import (
	"errors"
	"os"
	"testing"

	"github.com/pkg/sftp"
)

func discardTestHandlers(t *testing.T) sftp.Handlers {
	t.Helper()
	handlers := withDiscard(sftp.InMemHandler())
	for _, directory := range []string{"/workspace", DiscardDirectory} {
		if err := handlers.FileCmd.Filecmd(sftp.NewRequest("Mkdir", directory)); err != nil {
			t.Fatalf("mkdir %s: %v", directory, err)
		}
	}
	return handlers
}

func renameRequest(method, source, target string) *sftp.Request {
	request := sftp.NewRequest(method, source)
	request.Target = target
	return request
}

func discardPathExists(handlers sftp.Handlers, name string) bool {
	_, err := handlers.FileList.Filelist(sftp.NewRequest("Stat", name))
	return err == nil
}

func writeDiscardPart(t *testing.T, handlers sftp.Handlers, name string) {
	t.Helper()
	writer, err := handlers.FilePut.Filewrite(sftp.NewRequest("Put", name))
	if err != nil {
		t.Fatalf("open discard write %s: %v", name, err)
	}
	if _, err := writer.WriteAt([]byte("discarded upload bytes"), 0); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestIsDiscardPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "direct child", path: "/discard/.sshwb-up-test.part", want: true},
		{name: "nested child", path: "/discard/nested/file.bin", want: true},
		{name: "directory itself", path: "/discard", want: false},
		{name: "directory with slash", path: "/discard/", want: false},
		{name: "parent traversal", path: "/discard/../workspace/a.txt", want: false},
		{name: "workspace", path: "/workspace/a.txt", want: false},
		{name: "prefix collision", path: "/discardish/a.txt", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isDiscardPath(test.path); got != test.want {
				t.Fatalf("isDiscardPath(%q) = %v, want %v", test.path, got, test.want)
			}
		})
	}
}

func TestDiscardRename(t *testing.T) {
	t.Run("rename inside discard succeeds", func(t *testing.T) {
		handlers := discardTestHandlers(t)
		writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
		if err := handlers.FileCmd.Filecmd(renameRequest("Rename", "/discard/.sshwb-up-test.part", "/discard/bench.bin")); err != nil {
			t.Fatalf("rename inside discard: %v", err)
		}
	})

	t.Run("posix rename inside discard succeeds", func(t *testing.T) {
		handlers := discardTestHandlers(t)
		writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
		commands, ok := handlers.FileCmd.(sftp.PosixRenameFileCmder)
		if !ok {
			t.Fatal("wrapped file commands do not implement PosixRenameFileCmder")
		}
		if err := commands.PosixRename(renameRequest("PosixRename", "/discard/.sshwb-up-test.part", "/discard/bench.bin")); err != nil {
			t.Fatalf("posix rename inside discard: %v", err)
		}
	})

	t.Run("rename does not overwrite existing discard target", func(t *testing.T) {
		handlers := discardTestHandlers(t)
		if err := handlers.FileCmd.Filecmd(sftp.NewRequest("Mkdir", "/discard/existing")); err != nil {
			t.Fatal(err)
		}
		writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
		err := handlers.FileCmd.Filecmd(renameRequest("Rename", "/discard/.sshwb-up-test.part", "/discard/existing"))
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("rename to existing target = %v, want os.ErrExist", err)
		}
	})

	t.Run("posix rename replaces existing discard target", func(t *testing.T) {
		handlers := discardTestHandlers(t)
		if err := handlers.FileCmd.Filecmd(sftp.NewRequest("Mkdir", "/discard/existing")); err != nil {
			t.Fatal(err)
		}
		writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
		commands, ok := handlers.FileCmd.(sftp.PosixRenameFileCmder)
		if !ok {
			t.Fatal("wrapped file commands do not implement PosixRenameFileCmder")
		}
		if err := commands.PosixRename(renameRequest("PosixRename", "/discard/.sshwb-up-test.part", "/discard/existing")); err != nil {
			t.Fatalf("posix rename to existing discard target: %v", err)
		}
	})

	for _, test := range []struct {
		name   string
		source string
		target string
	}{
		{name: "target outside discard", source: "/discard/.sshwb-up-test.part", target: "/workspace/a.txt"},
		{name: "target traversal", source: "/discard/.sshwb-up-test.part", target: "/discard/../workspace/a.txt"},
		{name: "source traversal", source: "/discard/../workspace/.sshwb-up-test.part", target: "/discard/a.txt"},
	} {
		t.Run("rename out of discard rejected: "+test.name, func(t *testing.T) {
			handlers := discardTestHandlers(t)
			writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
			if err := handlers.FileCmd.Filecmd(renameRequest("Rename", test.source, test.target)); err == nil {
				t.Fatalf("rename %q -> %q unexpectedly succeeded", test.source, test.target)
			}
			if discardPathExists(handlers, "/workspace/a.txt") {
				t.Fatal("cross-boundary rename created /workspace/a.txt")
			}
		})

		t.Run("posix rename out of discard rejected: "+test.name, func(t *testing.T) {
			handlers := discardTestHandlers(t)
			writeDiscardPart(t, handlers, "/discard/.sshwb-up-test.part")
			commands, ok := handlers.FileCmd.(sftp.PosixRenameFileCmder)
			if !ok {
				t.Fatal("wrapped file commands do not implement PosixRenameFileCmder")
			}
			if err := commands.PosixRename(renameRequest("PosixRename", test.source, test.target)); err == nil {
				t.Fatalf("posix rename %q -> %q unexpectedly succeeded", test.source, test.target)
			}
			if discardPathExists(handlers, "/workspace/a.txt") {
				t.Fatal("cross-boundary posix rename created /workspace/a.txt")
			}
		})
	}

	t.Run("directory setstat remains a no-op", func(t *testing.T) {
		handlers := discardTestHandlers(t)
		for _, directory := range []string{DiscardDirectory, "/workspace"} {
			if err := handlers.FileCmd.Filecmd(sftp.NewRequest("Setstat", directory)); err != nil {
				t.Fatalf("setstat %s: %v", directory, err)
			}
		}
	})
}
