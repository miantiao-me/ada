package ada

import (
	"path/filepath"
	"testing"
)

func TestFrontmatterYAMLCommandsAndSkills(t *testing.T) {
	k, dir := mockKernel(t, "")
	writeConfigFixture(t, filepath.Join(dir, ".ada", "commands", "review.md"),
		"---\n{description: 'Review: changes', argument-hint: '[file]'}\n---\nReview $1.\n")
	writeConfigFixture(t, filepath.Join(dir, ".ada", "skills", "other", "SKILL.md"),
		"---\n\"name\": review-guide\n'description': 'Reviewer''s guide'\nmetadata:\n  version: 1\n---\nRead this first.\n")
	commands := map[string]Command{}
	for _, command := range k.AvailableCommands(t.Context()) {
		commands[command.Name] = command
	}
	if got := commands["review"]; got.Description != "Review: changes" || got.ArgumentHint != "[file]" || got.Prompt != "Review $1." {
		t.Errorf("command = %+v", got)
	}
	if got := commands["review-guide"].Description; got != "Reviewer's guide" {
		t.Errorf("skill description = %q", got)
	}
}

func TestFrontmatterLiteralValues(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{"first\ndescription: second", "first"},
		{`"one\ntwo"`, `one\ntwo`},
		{`'it''s'`, `it''s`},
		{"Review # notes", "Review # notes"},
		{"[a, b]", "[a, b]"},
		{"任务: 检查", "任务: 检查"},
		{">\n  one\n    two", "one two "},
		{"|\n  one\n\n  two", "one\n\ntwo\n"},
	} {
		meta, body, err := frontmatter("---\ndescription: " + tc.field + "\n---\nBody")
		if err != nil || meta["description"] != tc.want || body != "Body" {
			t.Errorf("%q = %q, %q, %v", tc.field, meta["description"], body, err)
		}
	}
}

func TestFrontmatterKeepsFieldsAfterYAMLEnd(t *testing.T) {
	meta, body, err := frontmatter("---\ndescription: Review changes\n...\nmodel: custom-model\nargument-hint: [file]\n---\nReview $1.")
	if err != nil || meta["description"] != "Review changes" || meta["model"] != "custom-model" || meta["argument-hint"] != "[file]" || body != "Review $1." {
		t.Fatalf("fields after document end = %v, %q, %v", meta, body, err)
	}
}

func TestFrontmatterPartialBOM(t *testing.T) {
	for _, prefix := range []string{"\xef", " \xbb\t\xbf\xef\r\n"} {
		meta, body, err := frontmatter(prefix + "---\r\ndescription: Review a file\r\n---\r\nReview $1.\r\n")
		if err != nil || meta["description"] != "Review a file" || body != "Review $1." {
			t.Errorf("parse after prefix %q = %v, %q, %v", prefix, meta, body, err)
		}
	}
	meta, body, err := frontmatter(" \t\xefPlain Markdown.\r\n")
	if err != nil || len(meta) != 0 || body != "\xefPlain Markdown." {
		t.Errorf("parse plain file = %v, %q, %v", meta, body, err)
	}
}
