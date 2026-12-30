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

func TestFrontmatterYAMLValues(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{`"one\ntwo"`, "one\ntwo"},
		{`'it''s'`, "it's"},
		{"Review # notes", "Review"},
		{"'Review # notes'", "Review # notes"},
		{"'任务: 检查'", "任务: 检查"},
		{">\n  one\n    two", "one\n  two"},
		{"|\n  one\n\n  two", "one\n\ntwo"},
	} {
		meta, body, err := frontmatter("---\ndescription: " + tc.field + "\n---\nBody")
		if err != nil || meta["description"] != tc.want || body != "Body" {
			t.Errorf("%q = %q, %q, %v", tc.field, meta["description"], body, err)
		}
	}
}

func TestFrontmatterRejectsAmbiguousFields(t *testing.T) {
	for _, header := range []string{"description: 任务: 检查", "model: [a, b]", "model: a\nmodel: b", "description: Review\n...\nmodel: custom-model"} {
		if _, _, err := frontmatter("---\n" + header + "\n---\nBody"); err == nil {
			t.Errorf("accepted %q", header)
		}
	}
}

func TestFrontmatterRequiresFenceLine(t *testing.T) {
	for _, text := range []string{"---heading", "----\nBody", "\xef---\nBody"} {
		if meta, body, err := frontmatter(text); err != nil || len(meta) != 0 || body != text {
			t.Errorf("parse %q = %v, %q, %v", text, meta, body, err)
		}
	}
}
