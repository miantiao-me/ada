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

const maxToolOutput = 30_000
const toolOutputRetention = 14 * 24 * time.Hour

var pruneToolOutputOnce sync.Once

func outputLines(text string) int {
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	return lines
}

func (r *ToolResult) spill(env environment, session, callID, name string, save bool) {
	content := r.Content
	if len(content) <= maxToolOutput {
		return
	}
	if !save {
		r.Content = truncateMiddle(content, maxToolOutput)
		return
	}
	dataDir := env.dataDir()
	pruneToolOutputOnce.Do(func() { pruneToolOutput(dataDir, time.Now().Add(-toolOutputRetention)) })
	path, err := saveToolOutput(filepath.Join(dataDir, "tool-output", session), callID, content)
	if err != nil {
		r.Content = truncateMiddle(content, maxToolOutput)
		return
	}

	headLimit, tailLimit := 12<<10, 4<<10
	if name == "bash" || name == "bash_output" {
		headLimit, tailLimit = tailLimit, headLimit
	}
	head := utf8Cut(content, headLimit)
	if newline := strings.LastIndexByte(content[:head], '\n'); newline > 0 {
		head = newline + 1
	}
	tail := len(content) - tailLimit
	for tail < len(content) && !utf8.RuneStart(content[tail]) {
		tail++
	}
	if newline := strings.IndexByte(content[tail:], '\n'); newline >= 0 && tail+newline+1 < len(content) {
		tail += newline + 1
	}
	lines := outputLines(content)
	shown := strings.Count(content[:head], "\n") + outputLines(content[tail:])
	r.Content = fmt.Sprintf("%s\n[… %d lines (%d bytes) not shown …]\n%s", strings.TrimSuffix(content[:head], "\n"), max(lines-shown, 0), tail-head, content[tail:])
	note := fmt.Sprintf("[ada] The output above is %d bytes (%d lines), too long to show whole: only its beginning and end are shown. The full output is saved at %s; page through it with read (offset/limit) or search it with grep (path).", len(content), lines, path)
	if r.note != "" {
		note += "\n" + r.note
	}
	r.note = note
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
