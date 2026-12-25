package textdoc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"sshworkbench/internal/fault"
)

func TestFormatIsPreservedAndMixedEndingsAreReadOnly(test *testing.T) {
	modified := time.Unix(1700000000, 0)
	document, err := Decode("/a.txt", []byte("\ufeff一\r\n二\r\n"), modified, 0644)
	if err != nil || !document.BOM || document.LineEnding != "crlf" || document.Content != "一\r\n二\r\n" {
		test.Fatalf("decode: %+v %v", document, err)
	}
	encoded, err := Encode(document, "三\n四\n")
	if err != nil || string(encoded) != "\ufeff三\r\n四\r\n" {
		test.Fatalf("encode: %q %v", encoded, err)
	}
	other, _ := Decode("/a.txt", []byte("\ufeff一\r\n二\r\n"), modified.Add(time.Second), 0644)
	if other.Version == document.Version {
		test.Fatal("version ignores modification time")
	}
	mixed, _ := Decode("/b.txt", []byte("a\r\nb\nc\r"), modified, 0644)
	if mixed.LineEnding != "mixed" {
		test.Fatal("mixed endings not detected")
	}
	if _, err := Encode(mixed, "x"); err == nil {
		test.Fatal("mixed endings rewritten")
	}
	for _, data := range [][]byte{{0xff, 0xfe}, []byte("nul\x00")} {
		if _, err := Decode("/c", data, modified, 0644); err == nil {
			test.Fatalf("accepted %q", data)
		}
	}
	if _, err := Encode(document, string(make([]byte, Limit+1))); err == nil {
		test.Fatal("oversized content accepted")
	}
}

func TestEncodeWithLineEndingConvertsMixedToLFOnlyWhenExplicit(test *testing.T) {
	modified := time.Unix(1700000000, 0)
	mixed, err := Decode("/mixed.txt", []byte("\ufeffa\r\nb\nc\rd"), modified, 0644)
	if err != nil {
		test.Fatal(err)
	}
	if !mixed.BOM || mixed.LineEnding != "mixed" {
		test.Fatalf("unexpected mixed doc: %+v", mixed)
	}

	for _, target := range []string{"", "mixed", "crlf"} {
		_, err := EncodeWithLineEnding(mixed, "a\r\nb\nc\rd", target)
		var problem *fault.Error
		if !errors.As(err, &problem) || problem.Status != 409 || problem.Code != "mixed_line_endings" {
			test.Fatalf("target=%q: expected 409 mixed_line_endings, got %v", target, err)
		}
	}

	encoded, err := EncodeWithLineEnding(mixed, "a\r\nb\nc\rd", "lf")
	if err != nil {
		test.Fatalf("explicit lf conversion failed: %v", err)
	}
	if string(encoded) != "\ufeffa\nb\nc\nd" {
		test.Fatalf("unexpected converted bytes: %q", encoded)
	}

	// Preserve 2 MiB limit after prepending the 3-byte UTF-8 BOM.
	if _, err := EncodeWithLineEnding(mixed, strings.Repeat("x", Limit-2), "lf"); err == nil {
		test.Fatal("expected BOM to push Limit-2 content over Limit")
	}
}
