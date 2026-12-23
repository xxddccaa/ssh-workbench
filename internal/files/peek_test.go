package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeekLocalFileDirectoryAltAndLimits(test *testing.T) {
	root := test.TempDir()
	nested := filepath.Join(root, "reports")
	if err := os.Mkdir(nested, 0o755); err != nil {
		test.Fatal(err)
	}
	mdPath := filepath.Join(nested, "handoff-r1.md")
	if err := os.WriteFile(mdPath, []byte("# Title\r\nhello world\r\n"), 0o644); err != nil {
		test.Fatal(err)
	}
	binPath := filepath.Join(nested, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x00, 0x01, 0x02}, 0o644); err != nil {
		test.Fatal(err)
	}
	bigPath := filepath.Join(nested, "big.log")
	if err := os.WriteFile(bigPath, make([]byte, EditorLimit+10), 0o644); err != nil {
		test.Fatal(err)
	}

	// alt resolves hard-wrapped "handoff-r1." -> "handoff-r1.md".
	peek, err := PeekLocal(filepath.Join(nested, "handoff-r1."), "", mdPath)
	if err != nil {
		test.Fatal(err)
	}
	if peek.Kind != "file" || !peek.Local || peek.LineEnding != "crlf" || !strings.Contains(peek.Content, "# Title\nhello world") {
		test.Fatalf("unexpected file peek: %+v", peek)
	}

	// Relative path resolves against base cwd.
	rel, err := PeekLocal("./handoff-r1.md", nested, "")
	if err != nil || rel.Name != "handoff-r1.md" {
		test.Fatalf("relative peek failed: %+v %v", rel, err)
	}

	// Directory returns entries sorted with files accessible.
	dir, err := PeekLocal(nested, "", "")
	if err != nil {
		test.Fatal(err)
	}
	if dir.Kind != "directory" || len(dir.Entries) != 3 {
		test.Fatalf("unexpected dir peek: %+v", dir)
	}

	// Binary and oversized files return metadata without content.
	bin, err := PeekLocal(binPath, "", "")
	if err != nil || !bin.Truncated || bin.Content != "" {
		test.Fatalf("expected binary file marked truncated: %+v %v", bin, err)
	}
	big, err := PeekLocal(bigPath, "", "")
	if err != nil || !big.Truncated || big.Content != "" {
		test.Fatalf("expected oversized file marked truncated: %+v %v", big, err)
	}
}
