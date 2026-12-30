package ada

import (
	"fmt"
	"strings"

	"github.com/miantiao-me/ada/src/plane"
	"go.yaml.in/yaml/v3"
)

const promptMarkdownLimit = (1 << 20) - 1

func frontmatter(text string) (map[string]string, string, error) {
	fields, body, err := plane.ParseFrontmatter(text)
	if err != nil || len(fields) == 0 {
		return nil, body, err
	}
	meta := make(map[string]string)
	for _, key := range []string{"name", "description", "model", "argument-hint"} {
		if value := fields[key]; value != nil {
			if value.Kind != yaml.ScalarNode {
				return nil, "", fmt.Errorf("frontmatter %s must be a scalar (quote literal text)", key)
			}
			meta[key] = value.Value
		}
	}
	if desc, ok := meta["description"]; ok {
		meta["description"] = strings.TrimRight(desc, "\n")
	}
	return meta, body, nil
}
