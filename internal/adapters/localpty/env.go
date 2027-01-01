package localpty

import (
	"errors"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf16"
)

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

func buildLocalEnv(base []string, caseInsensitive bool) []string {
	env := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, found := strings.Cut(entry, "=")
		if found && isTerminalEnvKey(key, caseInsensitive) {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
}

func isTerminalEnvKey(key string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strings.EqualFold(key, "TERM") || strings.EqualFold(key, "COLORTERM")
	}
	return key == "TERM" || key == "COLORTERM"
}

func clampConPTYCoord(rows, cols int) (x, y int16) {
	if cols < 1 {
		cols = 80
	} else if cols > 32767 {
		cols = 32767
	}
	if rows < 1 {
		rows = 24
	} else if rows > 32767 {
		rows = 32767
	}
	return int16(cols), int16(rows)
}

func windowsShellArgs(shellPath string) []string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(shellPath, "\\", "/")))
	switch base {
	case "pwsh.exe", "pwsh", "powershell.exe", "powershell":
		return []string{"-NoLogo"}
	default:
		return nil
	}
}

// encodeWindowsEnvBlock converts key=value entries into a CreateProcess
// CREATE_UNICODE_ENVIRONMENT block: case-insensitively sorted by variable name,
// NUL-separated, and terminated by an extra NUL.
func encodeWindowsEnvBlock(env []string) ([]uint16, error) {
	if len(env) == 0 {
		return []uint16{0, 0}, nil
	}
	sorted := make([]string, len(env))
	copy(sorted, env)
	sort.SliceStable(sorted, func(i, j int) bool {
		ki := envKeyUpper(sorted[i])
		kj := envKeyUpper(sorted[j])
		if ki != kj {
			return ki < kj
		}
		return sorted[i] < sorted[j]
	})

	length := 1
	for _, entry := range sorted {
		if strings.IndexByte(entry, 0) != -1 {
			return nil, errors.New("environment entry contains NUL byte")
		}
		length += len(entry) + 1
	}
	block := make([]uint16, 0, length)
	for _, entry := range sorted {
		for _, r := range entry {
			block = utf16.AppendRune(block, r)
		}
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}

func envKeyUpper(entry string) string {
	// Windows drive-relative hidden vars start with '=' (e.g. "=C:=C:\Users").
	if strings.HasPrefix(entry, "=") {
		if idx := strings.IndexByte(entry[1:], '='); idx >= 0 {
			return strings.ToUpper(entry[:idx+1])
		}
	}
	if key, _, found := strings.Cut(entry, "="); found {
		return strings.ToUpper(key)
	}
	return strings.ToUpper(entry)
}
