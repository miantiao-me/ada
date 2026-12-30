package ada

import (
	"errors"
	"io"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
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
	// Walk scalar pairs in source order. Decoding into a map would reject
	// duplicate keys and expand aliases, neither of which we need here.
	var doc yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(strings.Join(lines, "\n")))
	// An explicit YAML end marker can precede more legacy fields.
	if dec.Decode(&doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode || dec.Decode(new(yaml.Node)) != io.EOF {
		return legacyFrontmatterFields(lines)
	}
	root := doc.Content[0]
	fields := map[string]string{}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if _, exists := fields[key.Value]; exists || key.Kind != yaml.ScalarNode {
			continue
		}
		// A plain key can mix legacy values with other YAML fields. Preserve
		// literal escapes, inline # text and Ada's block folding per field.
		if root.Style == 0 && key.Style == 0 {
			if key.Column != 1 || key.Line > len(lines) {
				return legacyFrontmatterFields(lines)
			}
			name, raw, _ := strings.Cut(lines[key.Line-1], ":")
			if strings.Trim(name, frontmatterSpace) != key.Value {
				return legacyFrontmatterFields(lines)
			}
			raw = strings.Trim(raw, frontmatterSpace)
			if value.Kind != yaml.ScalarNode || raw != value.Value {
				fields[key.Value] = literalFrontmatterValue(raw, lines[key.Line:])
				continue
			}
		}
		if value.Kind == yaml.ScalarNode {
			fields[key.Value] = value.Value
		}
	}
	return fields
}

func literalFrontmatterValue(value string, rest []string) string {
	if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	if !strings.HasPrefix(value, ">") && !strings.HasPrefix(value, "|") {
		return value
	}
	sep := byte('\n')
	if value[0] == '>' {
		sep = ' '
	}
	var block strings.Builder
	for _, next := range rest {
		next = strings.TrimRight(next, "\r")
		if next != "" && next[0] != ' ' && next[0] != '\t' {
			break
		}
		if block.Len() > 0 {
			block.WriteByte(sep)
		}
		block.WriteString(strings.Trim(next, frontmatterSpace))
	}
	return block.String()
}

func legacyFrontmatterFields(lines []string) map[string]string {
	fields := map[string]string{}
	for i, line := range lines {
		if line == "" || strings.ContainsRune(" \t#", rune(line[0])) {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		key = strings.Trim(key, frontmatterSpace)
		if _, exists := fields[key]; ok && !exists {
			fields[key] = literalFrontmatterValue(strings.Trim(value, frontmatterSpace), lines[i+1:])
		}
	}
	return fields
}
