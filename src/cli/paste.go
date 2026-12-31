package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kballard/go-shellquote"
)

type pasteTarget uint8

const (
	noPaste pasteTarget = iota
	pasteDraft
	pasteDialog
)

// Collect a terminal paste before touching the draft. A read may end anywhere
// in a filename, a CRLF pair, a UTF-8 character or a paste delimiter.
func (e *lineEditor) appendPaste(text string) {
	if remaining := maxDraftBytes + 1 - e.paste.Len(); remaining > 0 {
		e.paste.WriteString(text[:min(len(text), remaining)])
	}
}

// Some terminals write dropped files directly, without paste delimiters.
// Only the conversation accepts images. A dialog or a pending sign-in must
// never probe the filesystem for a path supplied as an answer.
func (e *lineEditor) writeDraft(buf *lineBuffer, text string) {
	var path string
	if e.loginAt == 0 && len(text) > 1 {
		path = pastedImagePath(text)
	}
	if path != "" && buf.WriteImage(path) || path == "" && buf.WriteString(text) {
		return
	}
	fmt.Fprintln(promptWriter{e, e.tty}, "ada: draft limit is 1 MiB. Input unchanged. Use --prompt-file - for a longer prompt.")
}

// Terminals can paste a local file as a literal path or as one shell-quoted
// word. Never evaluate shell syntax or extract paths from prose and code.
func pastedImagePath(text string) string {
	text = strings.Trim(text, terminalWhitespace)
	if text == "" || len(text) > 4096 || strings.ContainsAny(text, "\r\n\t") {
		return ""
	}
	regularImage := func(path string) bool {
		if !filepath.IsAbs(path) {
			return false
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp":
			info, err := os.Stat(path)
			return err == nil && info.Mode().IsRegular()
		}
		return false
	}
	if regularImage(text) {
		return text
	}
	if strings.ContainsAny(text, `\"'`) {
		if words, err := shellquote.Split(text); err == nil && len(words) == 1 && regularImage(words[0]) {
			return words[0]
		}
	}
	return ""
}
