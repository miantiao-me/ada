package ada

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

const maxMentions = 20
const maxAttachedText = 1 << 20
const mentionWhitespace = " \t\r\n\v\f"
const mentionBoundary = mentionWhitespace + "([\"'"

type fileMention struct {
	path     string
	from, to int
}

func parseMentions(text string) []fileMention {
	var mentions []fileMention
	seen := map[fileMention]bool{}
	for pos := 0; pos < len(text); {
		next := strings.IndexByte(text[pos:], '@')
		if next < 0 {
			break
		}
		at := pos + next
		pos = at + 1
		if pos == len(text) {
			break
		}
		if at > 0 && !strings.ContainsRune(mentionBoundary, rune(text[at-1])) {
			continue
		}
		var path string
		if text[pos] == '"' {
			end := strings.IndexByte(text[pos+1:], '"')
			if end < 0 {
				continue
			}
			path = text[pos+1 : pos+1+end]
			pos += end + 2
		} else {
			path = mentionToken(text[pos:])
			pos += len(path)
		}
		if path == "" {
			continue
		}
		m := fileMention{path: path}
		if ranged := inlineMentionRange(path); ranged.from != 0 {
			m = ranged
		}
		if !seen[m] {
			seen[m] = true
			mentions = append(mentions, m)
		}
	}
	return mentions
}

func mentionToken(text string) string {
	if end := strings.IndexAny(text, mentionWhitespace); end >= 0 {
		return text[:end]
	}
	return text
}

func inlineMentionRange(path string) fileMention {
	if base, span, ok := strings.Cut(path, "#L"); ok {
		if from, to, valid := mentionRange(span); valid {
			return fileMention{path: base, from: from, to: to}
		}
	} else if colon := strings.LastIndexByte(path, ':'); colon > 0 {
		if from, to, valid := mentionRange(path[colon+1:]); valid {
			return fileMention{path: path[:colon], from: from, to: to}
		}
	}
	return fileMention{}
}

func mentionRange(span string) (int, int, bool) {
	span = strings.TrimRight(span, ".,;:!?)]}")
	first, last, hasEnd := strings.Cut(span, "-")
	from := mentionLineNumber(first)
	if from == 0 {
		return 0, 0, false
	}
	if !hasEnd {
		return from, from, true
	}
	to := mentionLineNumber(last)
	return from, to, to >= from
}

func mentionLineNumber(text string) int {
	if strings.HasPrefix(strings.TrimPrefix(text, "+"), "_") || strings.HasSuffix(text, "_") {
		return 0
	}
	number, err := strconv.Atoi(strings.ReplaceAll(text, "_", ""))
	if err != nil || number <= 0 {
		return 0
	}
	return number
}

func localAttachmentPath(cwd, path string) string {
	label := filepath.FromSlash(path)
	sep := string(filepath.Separator)
	prefix := strings.TrimSuffix(filepath.FromSlash(cwd), sep) + sep
	if cwd != "" && len(label) > len(prefix) {
		base := label[:len(prefix)]
		if base == prefix || filepath.Separator == '\\' && ASCIILower(base) == ASCIILower(prefix) {
			return label[len(prefix):]
		}
	}
	return label
}

func textAttachment(attribute, name, content string, from, to int) wire.Block {
	rangeAttr := ""
	if from > 0 {
		rangeAttr = fmt.Sprintf(" lines=\"%d-%d\"", from, to)
	}
	// The model needs the path spelling for file tools. Keep the trust boundary intact.
	name = taintEscapes.Replace(name)
	return wire.Block{Type: "text", Text: fmt.Sprintf("<attached-file %s=\"%s\"%s>\n%s\n</attached-file>",
		attribute, name, rangeAttr, taint("file:"+name, content))}
}

func (env environment) resolveMention(cwd, raw string) (string, string, os.FileInfo) {
	for {
		if path, err := env.resolvePath(cwd, raw); err == nil {
			if info, err := os.Stat(path); err == nil {
				return raw, path, info
			}
		}
		if len(raw) <= 1 || !strings.ContainsRune(".,;:!?)]}'\"", rune(raw[len(raw)-1])) {
			return "", "", nil
		}
		raw = raw[:len(raw)-1]
	}
}

func (c Config) attachmentDenial(cwd, raw, path string) string {
	if c.env.protectedWorkspacePath(cwd, path) {
		return "credential store"
	}
	call := permissionCall{tool: "read", arg: raw, cwd: cwd, path: path, env: c.env}
	if rule := call.matchingRule(c.Permissions.Deny, true); rule != "" {
		return "denied by " + rule
	}
	return ""
}

func mentions(s Scope, prompt string) ([]wire.Block, string) {
	var blocks []wire.Block
	var notices []string
	note := func(raw, reason string) {
		notices = append(notices, fmt.Sprintf("@%s not attached (%s)", raw, reason))
	}
	cwd := s.Session.CWD
	attachmentCWD := cwd
	if workspace := s.workspacePath(); filepath.IsAbs(workspace) {
		attachmentCWD = workspace
	}
	env := s.Config.env
	type resolvedMention struct {
		fileMention
		resolved string
		info     os.FileInfo
	}
	var files []resolvedMention
	plain := 0
	for _, m := range parseMentions(prompt) {
		raw, path, info := env.resolveMention(cwd, m.path)
		if info == nil {
			continue
		}
		if reason := s.Config.attachmentDenial(cwd, raw, path); reason != "" {
			note(raw, reason)
			continue
		}
		if len(files) < maxMentions && m.from == 0 && (info.IsDir() || info.Size() <= maxMediaFileBytes) {
			plain++
		}
		m.path = raw
		files = append(files, resolvedMention{m, path, info})
	}
	page := previewBytes(s.modelContext, plain)
	used, attached := 0, 0
	for _, m := range files {
		if attached >= maxMentions {
			note(m.path, fmt.Sprintf("at most %d files", maxMentions))
			continue
		}
		path, info := m.resolved, m.info
		name := localAttachmentPath(attachmentCWD, path)
		size := info.Size()
		if !info.IsDir() && size > maxMediaFileBytes {
			blocks = append(blocks, binaryAttachment(name, "", size))
			attached++
			continue
		}
		limit, budget := 0, maxToolOutput
		if m.from > 0 {
			limit = m.to - m.from + 1
		} else {
			budget = max(160, page-len(textAttachment("path", name, "", 0, 0).Text))
		}
		result := s.readPage(context.Background(), path, path, m.from, limit, budget)
		if result.IsError {
			if !info.IsDir() && !strings.HasPrefix(result.Content, "cannot read ") {
				blocks = append(blocks, binaryAttachment(name, "", size))
				attached++
			} else {
				note(m.path, firstLine(result.Content, 120))
			}
			continue
		}
		if len(result.Media) != 0 {
			for _, b := range result.Media {
				if b.Type != "image" {
					b.Title = name
				}
				blocks = append(blocks, b)
			}
			attached++
			continue
		}
		result.Content = s.redact(result.Content)
		if info.IsDir() && len(result.Content) > budget {
			result.Content = truncateMiddle(result.Content, budget-48)
		}
		if used+len(result.Content) > maxAttachedText {
			note(m.path, "attachments are limited to 1 MB")
			continue
		}
		blocks = append(blocks, textAttachment("path", name, result.Content, m.from, m.to))
		used += len(result.Content)
		attached++
	}
	return blocks, Redact(strings.Join(notices, "; "))
}
