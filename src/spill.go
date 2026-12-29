package ada

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

func (r *ToolResult) spill(s Scope, callID, name string, save bool) (batchFile string) {
	content := r.Content
	limit := s.previewLimit()
	if len(content) <= limit {
		return
	}
	path := ""
	if save {
		dataDir := s.Config.env.dataDir()
		pruneToolOutputOnce.Do(func() { pruneToolOutput(dataDir, time.Now().Add(-toolOutputRetention)) })
		saved, err := saveToolOutput(filepath.Join(dataDir, "tool-output", s.Session.ID), callID, content)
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

func saveToolOutput(dir, callID, content string) (string, error) {
	if callID != "" {
		base := []byte(callID[:min(len(callID), 80)])
		for i, c := range base {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				base[i] = '_'
			}
		}
		path := filepath.Join(dir, string(base)+".txt")
		// Calls can reuse an ID after a rewind or model switch. Keep earlier previews pointing to their original output.
		if err := writeAtomicFile(path, []byte(content), 0600, os.Link); err == nil {
			return path, nil
		}
	}
	path := filepath.Join(dir, NewID("out")+".txt")
	return path, atomicWrite(path, []byte(content), 0600)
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
