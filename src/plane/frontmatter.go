package plane

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ParseFrontmatter splits a Markdown prompt and reads one YAML mapping. Keep
// nodes unexpanded so unused metadata and aliases never affect prompt fields.
func ParseFrontmatter(text string) (map[string]*yaml.Node, string, error) {
	const space = " \t\r\n"
	text = strings.Trim(strings.TrimPrefix(text, "\ufeff"), space)
	first, rest, _ := strings.Cut(text, "\n")
	if strings.TrimRight(first, space) != "---" {
		return nil, text, nil
	}
	end := 0
	for line := range strings.Lines(rest) {
		if strings.TrimRight(line, space) == "---" {
			fields, err := promptFields(rest[:end])
			return fields, strings.Trim(rest[end+len(line):], space), err
		}
		end += len(line)
	}
	return nil, "", errors.New("unterminated frontmatter (add a closing --- line)")
}

func promptFields(header string) (map[string]*yaml.Node, error) {
	dec := yaml.NewDecoder(strings.NewReader(header))
	var doc yaml.Node
	if err := dec.Decode(&doc); err == io.EOF {
		return nil, nil
	} else if err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || dec.Decode(new(yaml.Node)) != io.EOF {
		return nil, errors.New("invalid YAML frontmatter (expected one mapping)")
	}
	fields := make(map[string]*yaml.Node)
	for pair := range slices.Chunk(doc.Content[0].Content, 2) {
		key := pair[0]
		if key.Kind != yaml.ScalarNode || fields[key.Value] != nil {
			return nil, fmt.Errorf("invalid or duplicate frontmatter key on line %d", key.Line+1)
		}
		fields[key.Value] = pair[1]
	}
	return fields, nil
}
