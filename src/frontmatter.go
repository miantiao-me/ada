package ada

import (
	"errors"
	"strconv"
	"strings"
)

const (
	frontmatterSpace    = " \t\r\n"
	promptMarkdownLimit = (1 << 20) - 1 // Ada's bounded read excludes exactly 1 MiB.
)

var promptNameUnescaper = strings.NewReplacer(`\\`, `\`, `\"`, `"`)

func quotePromptName(name string) string {
	// Keep the name's quotes and backslashes literal while escaping terminal controls.
	return promptNameUnescaper.Replace(strconv.Quote(name))
}

func frontmatter(text string) (map[string]string, string, error) {
	meta := map[string]string{}
	text = strings.Trim(text, frontmatterSpace)
	start := text
	for len(start) > 0 && strings.IndexByte(frontmatterSpace+"\xef\xbb\xbf", start[0]) >= 0 {
		start = start[1:]
	}
	if !strings.HasPrefix(start, "---") {
		return meta, text, nil
	}
	_, rest, _ := strings.Cut(start, "\n")
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		if strings.TrimRight(line, " \t\r") == "---" {
			// Splitting the header before the fence leaves the final empty line
			// in a folded or literal value at the end of the header.
			lines[i] = ""
			meta = frontmatterFields(lines[:i+1])
			return meta, strings.Trim(strings.Join(lines[i+1:], "\n"), frontmatterSpace), nil
		}
	}
	return nil, "", errors.New("unterminated frontmatter")
}

func frontmatterFields(lines []string) map[string]string {
	fields := map[string]string{}
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if line == "" || strings.ContainsRune(" \t#", rune(line[0])) {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key, value = strings.Trim(key, frontmatterSpace), strings.Trim(value, frontmatterSpace)
		if strings.HasPrefix(value, ">") || strings.HasPrefix(value, "|") {
			sep := "\n"
			if value[0] == '>' {
				sep = " "
			}
			var block strings.Builder
			for i+1 < len(lines) {
				next := strings.TrimRight(lines[i+1], "\r")
				if next != "" && next[0] != ' ' && next[0] != '\t' {
					break
				}
				i++
				if block.Len() > 0 {
					block.WriteString(sep)
				}
				block.WriteString(strings.Trim(next, frontmatterSpace))
			}
			value = block.String()
		} else if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if _, exists := fields[key]; !exists {
			fields[key] = value
		}
	}
	return fields
}
