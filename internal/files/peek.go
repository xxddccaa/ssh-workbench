package files

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"sshworkbench/internal/fault"
	"sshworkbench/internal/textdoc"
)

// PeekResult describes a read-only snapshot of a file or directory opened
// from a clicked terminal path.
type PeekResult struct {
	Kind       string    `json:"kind"`
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Mode       string    `json:"mode"`
	ModifiedAt time.Time `json:"modifiedAt"`
	Local      bool      `json:"local"`
	Content    string    `json:"content,omitempty"`
	LineEnding string    `json:"lineEnding,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Entries    []Entry   `json:"entries,omitempty"`
}

func resolveRemoteCandidate(remote Remote, raw, base string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", fault.New(400, "invalid_path", "路径不能为空。")
	}
	if err := ValidatePath(cleaned); err != nil {
		return "", err
	}
	switch {
	case cleaned == "~":
		home, err := remote.RealPath(".")
		if err != nil {
			return "", FileError(err)
		}
		return home, nil
	case strings.HasPrefix(cleaned, "~/"):
		home, err := remote.RealPath(".")
		if err != nil {
			return "", FileError(err)
		}
		return path.Clean(path.Join(home, cleaned[2:])), nil
	case strings.HasPrefix(cleaned, "/"):
		return path.Clean(cleaned), nil
	default:
		if base != "" && ValidatePath(base) == nil {
			if strings.HasPrefix(base, "/") {
				return path.Clean(path.Join(base, cleaned)), nil
			}
		}
		home, err := remote.RealPath(".")
		if err != nil {
			return "", FileError(err)
		}
		return path.Clean(path.Join(home, cleaned)), nil
	}
}

func resolveLocalCandidate(raw, base string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" || strings.ContainsRune(cleaned, '\x00') {
		return "", fault.New(400, "invalid_path", "路径无效。")
	}
	switch {
	case cleaned == "~":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fault.New(500, "home_unavailable", "无法确定当前用户主目录。")
		}
		return home, nil
	case strings.HasPrefix(cleaned, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fault.New(500, "home_unavailable", "无法确定当前用户主目录。")
		}
		return filepath.Clean(filepath.Join(home, filepath.FromSlash(cleaned[2:]))), nil
	case filepath.IsAbs(cleaned):
		return filepath.Clean(cleaned), nil
	default:
		if base != "" && filepath.IsAbs(base) {
			return filepath.Clean(filepath.Join(base, filepath.FromSlash(cleaned))), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fault.New(500, "home_unavailable", "无法确定当前用户主目录。")
		}
		return filepath.Clean(filepath.Join(home, filepath.FromSlash(cleaned))), nil
	}
}

// Peek inspects a path on either a remote SSH terminal (via SFTP) or, when
// allowLocal is true, a local PTY terminal. If alt is supplied (for example,
// a line-wrapped path continuation like ".../handoff-r1." + "md"), alt is
// tried first and raw is used as fallback.
func (service *Service) Peek(ctx context.Context, owner, terminalID, rawPath, base, alt string, allowLocal bool) (PeekResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	target, err := service.targets.Target(owner, terminalID)
	if err != nil {
		return PeekResult{}, err
	}
	if target.Local {
		if !allowLocal {
			return PeekResult{}, fault.New(403, "local_files_disabled", "当前模式禁止读取服务端本机文件。")
		}
		return PeekLocal(rawPath, base, alt)
	}
	var result PeekResult
	err = service.withControl(ctx, owner, terminalID, true, func(remote Remote) error {
		candidates := uniqueCandidates(rawPath, alt)
		var lastErr error
		for _, candidate := range candidates {
			resolved, resolveErr := resolveRemoteCandidate(remote, candidate, base)
			if resolveErr != nil {
				lastErr = resolveErr
				continue
			}
			peeked, peekErr := peekRemote(ctx, remote, resolved)
			if peekErr == nil {
				result = peeked
				return nil
			}
			lastErr = peekErr
		}
		return lastErr
	})
	return result, err
}

func uniqueCandidates(rawPath, alt string) []string {
	var list []string
	if strings.TrimSpace(alt) != "" && strings.TrimSpace(alt) != strings.TrimSpace(rawPath) {
		list = append(list, alt)
	}
	list = append(list, rawPath)
	return list
}

func peekRemote(ctx context.Context, remote Remote, candidate string) (PeekResult, error) {
	info, err := remote.Stat(candidate)
	if err != nil {
		return PeekResult{}, FileError(err)
	}
	canonical := candidate
	if real, realErr := remote.RealPath(candidate); realErr == nil && real != "" {
		canonical = real
	}
	name := path.Base(canonical)
	if name == "" || name == "." {
		name = canonical
	}
	baseResult := PeekResult{
		Path:       canonical,
		Name:       name,
		Size:       info.Size(),
		Mode:       fmt.Sprintf("%04o", info.Mode().Perm()),
		ModifiedAt: info.ModTime().UTC(),
		Local:      false,
	}
	if info.IsDir() {
		items, err := remote.ReadDir(ctx, canonical)
		if err != nil {
			return PeekResult{}, FileError(err)
		}
		if len(items) > 1000 {
			items = items[:1000]
			baseResult.Truncated = true
			baseResult.Reason = "目录项超过 1000 个，仅显示前 1000 项，可在文件面板查看完整内容。"
		}
		entries := make([]Entry, 0, len(items))
		for _, item := range items {
			valid := utf8.ValidString(item.Name()) && !strings.ContainsAny(item.Name(), "\x00/\\")
			entry := Entry{
				Name:       item.Name(),
				Path:       path.Join(canonical, item.Name()),
				Size:       item.Size(),
				Directory:  item.IsDir(),
				Symlink:    item.Mode()&fs.ModeSymlink != 0,
				Accessible: valid,
				Mode:       fmt.Sprintf("%04o", item.Mode().Perm()),
				ModifiedAt: item.ModTime().UTC(),
			}
			if !valid {
				entry.Name = "[非 UTF-8 或不支持的文件名]"
				entry.Path = ""
			}
			entries = append(entries, entry)
		}
		sortEntries(entries)
		baseResult.Kind = "directory"
		baseResult.Entries = entries
		return baseResult, nil
	}
	baseResult.Kind = "file"
	if !info.Mode().IsRegular() {
		baseResult.Truncated = true
		baseResult.Reason = "不是普通文件，无法预览。"
		return baseResult, nil
	}
	if info.Size() > textdoc.Limit {
		baseResult.Truncated = true
		baseResult.Reason = "文件超过 2 MiB，请下载或打开所在目录查看。"
		return baseResult, nil
	}
	reader, err := remote.Open(canonical)
	if err != nil {
		return PeekResult{}, FileError(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, textdoc.Limit+1))
	if err != nil {
		return PeekResult{}, FileError(err)
	}
	fillTextPreview(&baseResult, data)
	return baseResult, nil
}

// PeekLocal reads a local file or directory for click-to-peek inside a local
// PTY terminal when local file access is enabled.
func PeekLocal(rawPath, base, alt string) (PeekResult, error) {
	candidates := uniqueCandidates(rawPath, alt)
	var lastErr error
	for _, candidate := range candidates {
		resolved, resolveErr := resolveLocalCandidate(candidate, base)
		if resolveErr != nil {
			lastErr = resolveErr
			continue
		}
		result, peekErr := peekLocalOne(resolved)
		if peekErr == nil {
			return result, nil
		}
		lastErr = peekErr
	}
	return PeekResult{}, lastErr
}

func peekLocalOne(candidate string) (PeekResult, error) {
	info, err := os.Stat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return PeekResult{}, fault.New(404, "file_not_found", "未找到该文件或目录。")
		}
		if os.IsPermission(err) {
			return PeekResult{}, fault.New(403, "file_unreadable", "当前用户无权访问该路径。")
		}
		return PeekResult{}, fault.New(500, "file_stat_failed", "无法读取该路径信息。")
	}
	canonical := candidate
	if real, realErr := filepath.EvalSymlinks(candidate); realErr == nil && real != "" {
		canonical = real
	}
	name := filepath.Base(canonical)
	if name == "" || name == "." {
		name = canonical
	}
	baseResult := PeekResult{
		Path:       canonical,
		Name:       name,
		Size:       info.Size(),
		Mode:       fmt.Sprintf("%04o", info.Mode().Perm()),
		ModifiedAt: info.ModTime().UTC(),
		Local:      true,
	}
	if info.IsDir() {
		dirEntries, err := os.ReadDir(canonical)
		if err != nil {
			return PeekResult{}, fault.New(403, "directory_unreadable", "当前用户无权读取该目录。")
		}
		if len(dirEntries) > 1000 {
			dirEntries = dirEntries[:1000]
			baseResult.Truncated = true
			baseResult.Reason = "目录项超过 1000 个，仅显示前 1000 项。"
		}
		entries := make([]Entry, 0, len(dirEntries))
		for _, item := range dirEntries {
			itemInfo, infoErr := item.Info()
			if infoErr != nil {
				continue
			}
			valid := utf8.ValidString(item.Name()) && !strings.ContainsRune(item.Name(), '\x00')
			entry := Entry{
				Name:       item.Name(),
				Path:       filepath.Join(canonical, item.Name()),
				Size:       itemInfo.Size(),
				Directory:  itemInfo.IsDir(),
				Symlink:    item.Type()&fs.ModeSymlink != 0,
				Accessible: valid,
				Mode:       fmt.Sprintf("%04o", itemInfo.Mode().Perm()),
				ModifiedAt: itemInfo.ModTime().UTC(),
			}
			if !valid {
				entry.Name = "[非 UTF-8 文件名]"
				entry.Path = ""
			}
			entries = append(entries, entry)
		}
		sortEntries(entries)
		baseResult.Kind = "directory"
		baseResult.Entries = entries
		return baseResult, nil
	}
	baseResult.Kind = "file"
	if !info.Mode().IsRegular() {
		baseResult.Truncated = true
		baseResult.Reason = "不是普通文件，无法预览。"
		return baseResult, nil
	}
	if info.Size() > textdoc.Limit {
		baseResult.Truncated = true
		baseResult.Reason = "文件超过 2 MiB，暂不直接预览。"
		return baseResult, nil
	}
	file, err := os.Open(canonical)
	if err != nil {
		return PeekResult{}, fault.New(403, "file_unreadable", "当前用户无法读取此文件。")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, textdoc.Limit+1))
	if err != nil {
		return PeekResult{}, fault.New(403, "file_unreadable", "无法读取此文件内容。")
	}
	fillTextPreview(&baseResult, data)
	return baseResult, nil
}

func fillTextPreview(result *PeekResult, data []byte) {
	if len(data) > textdoc.Limit {
		result.Truncated = true
		result.Reason = "文件超过 2 MiB，请下载或打开所在目录查看。"
		return
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		result.Truncated = true
		result.Reason = "文件是二进制或非 UTF-8 编码，暂不支持文本预览。"
		return
	}
	content := strings.TrimPrefix(string(data), "\ufeff")
	lineEnding := "lf"
	withoutCRLF := strings.ReplaceAll(content, "\r\n", "")
	if strings.Contains(content, "\r\n") {
		lineEnding = "crlf"
		if strings.Contains(withoutCRLF, "\n") {
			lineEnding = "mixed"
		}
	}
	if strings.Contains(withoutCRLF, "\r") {
		lineEnding = "mixed"
	}
	result.Content = strings.ReplaceAll(content, "\r\n", "\n")
	result.LineEnding = lineEnding
}

func sortEntries(entries []Entry) {
	sort.SliceStable(entries, func(first, second int) bool {
		if entries[first].Directory != entries[second].Directory {
			return entries[first].Directory
		}
		return strings.ToLower(entries[first].Name) < strings.ToLower(entries[second].Name)
	})
}
