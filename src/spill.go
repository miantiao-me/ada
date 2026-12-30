package ada

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxToolOutput       = 30_000
	toolPreviewBytes    = 8 << 10
	batchPreviewBytes   = 2 * toolPreviewBytes
	toolOutputRetention = 14 * 24 * time.Hour
	batchDirectoryNote  = "\n[ada] Output directory for this batch (read/grep): "
)

// At four bytes per token, aim for at most an eighth of a small window per batch.
func previewBytes(window, calls int) int {
	batch := batchPreviewBytes
	if window > 0 {
		batch = min(batch, max(4<<10, window/2))
	}
	return batch / max(2, calls)
}

func (s Scope) previewLimit() int {
	if s.nested {
		return maxToolOutput
	}
	return max(160, previewBytes(s.modelContext, s.toolBatchSize)-64) // reserve the data frame
}

var pruneToolOutputOnce sync.Once

func outputLines(text string) int {
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	return lines
}

var portableSessionName = regexp.MustCompile(`^[a-z0-9_-]+$`)

func toolOutputDir(dataDir, session string) string {
	// A checkpoint can supply its own session ID. It must be one directory name.
	if !filepath.IsLocal(session) || session == "." || filepath.Base(session) != session {
		return ""
	}
	// Preserve Ada's native IDs. Keep other IDs distinct on filesystems that
	// fold case or normalize Unicode. The dot reserves a separate namespace.
	if !portableSessionName.MatchString(session) {
		session = "session." + snapshotHash([]byte(session))
	}
	return filepath.Join(dataDir, "tool-output", session)
}

var hashedSessionName = regexp.MustCompile(`(?i)^session\.[a-f0-9]{64}$`)

// Older previews point at the literal session ID. Never grant a checkpoint
// access to a hashed directory or to another spelling of a directory on disk.
func toolOutputReader(dataDir, session string) func(string) bool {
	current := toolOutputDir(dataDir, session)
	if current == "" || filepath.Base(current) == session || hashedSessionName.MatchString(session) {
		return func(path string) bool { return current != "" && contained(current, path) }
	}
	root := filepath.Dir(current)
	legacy := filepath.Join(root, session)
	valid := sync.OnceValue(func() bool {
		if info, err := os.Lstat(root); err != nil || !info.IsDir() {
			return false
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if entry.Name() != session || !entry.IsDir() {
				continue
			}
			// A native ID may also write here on a case-insensitive volume.
			if lower := strings.ToLower(session); portableSessionName.MatchString(lower) {
				if native, err := os.Stat(filepath.Join(root, lower)); !os.IsNotExist(err) {
					old, statErr := entry.Info()
					return err == nil && statErr == nil && !os.SameFile(native, old)
				}
			}
			return true
		}
		return false
	})
	return func(path string) bool {
		return contained(current, path) || contained(legacy, path) && valid()
	}
}

func (r *ToolResult) spill(s Scope, callID, name string, save bool) (batchFile string) {
	content := r.Content
	limit := s.previewLimit()
	if len(content) <= limit {
		return
	}
	path := ""
	dataDir := s.Config.env.dataDir()
	if save && s.Session.ID != "" {
		pruneToolOutputOnce.Do(func() { pruneToolOutput(dataDir, time.Now().Add(-toolOutputRetention)) })
		saved, err := saveToolOutput(dataDir, s.Session.ID, callID, content)
		if err == nil {
			path = saved
		}
	}

	lines := 0
	if path != "" && s.toolBatchSize > batchPreviewBytes/toolPreviewBytes {
		batchFile = path
		limit -= len(filepath.Base(path)) + len("\n[ada] ")
	} else if path != "" {
		lines = outputLines(content)
		note := fmt.Sprintf("[ada] The output above is %d bytes (%d lines). The full output is saved at %s; use read (offset/limit) or grep.", len(content), lines, path)
		if r.note != "" {
			note += "\n" + r.note
		}
		r.note = note
	}
	// Keep the exit status even when the file path takes up most of the budget.
	available := max(40, limit-len(r.note)-64)
	headLimit := available * 3 / 4
	if name == "bash" || name == "bash_output" {
		headLimit = available / 4
	}
	head := utf8Cut(content, headLimit)
	if newline := strings.LastIndexByte(content[:head], '\n'); newline > 0 {
		head = newline + 1
	}
	tail := len(content) - (available - headLimit)
	for tail < len(content) && !utf8.RuneStart(content[tail]) {
		tail++
	}
	if newline := strings.IndexByte(content[tail:], '\n'); newline >= 0 && tail+newline+1 < len(content) {
		tail += newline + 1
	}
	marker := fmt.Sprintf("[... %d bytes elided ...]", tail-head)
	if batchFile != "" {
		marker = "…"
	} else if path != "" {
		shown := strings.Count(content[:head], "\n") + outputLines(content[tail:])
		marker = fmt.Sprintf("[… %d lines (%d bytes) not shown …]", max(lines-shown, 0), tail-head)
	}
	r.Content = strings.TrimSuffix(content[:head], "\n") + "\n" + marker + "\n" + content[tail:]
	return batchFile
}

func saveToolOutput(dataDir, session, callID, content string) (string, error) {
	dir := toolOutputDir(dataDir, session)
	if dir == "" {
		return "", fs.ErrInvalid
	}
	// The configured data directory may be an alias. Below it, pin each
	// directory and reject redirects, including links to another session.
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, name := range []string{"tool-output", filepath.Base(dir)} {
		if err := root.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() {
			return "", fs.ErrInvalid
		}
		root, err = root.OpenRoot(name)
		if err != nil {
			return "", err
		}
		defer root.Close()
		if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
			return "", fs.ErrInvalid
		}
	}
	tmp := NewID(".ada")
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.WriteString(content)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if callID != "" {
		base := []byte(callID[:min(len(callID), 80)])
		for i, c := range base {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				base[i] = '_'
			}
		}
		name := string(base) + ".txt"
		// Calls can reuse an ID after a rewind or model switch. Keep earlier previews pointing to their original output.
		if err := root.Link(tmp, name); err == nil {
			return filepath.Join(dir, name), nil
		}
	}
	name := NewID("out") + ".txt"
	return filepath.Join(dir, name), root.Rename(tmp, name)
}

func pruneToolOutput(dataDir string, cutoff time.Time) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return
	}
	defer data.Close()
	info, err := data.Lstat("tool-output")
	if err != nil || !info.IsDir() {
		return
	}
	root, err := data.OpenRoot("tool-output")
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err == nil && !info.ModTime().After(cutoff) && root.RemoveAll(entry.Name()) == nil {
			removed++
			if removed == 64 {
				break
			}
		}
	}
}
