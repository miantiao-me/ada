package ada

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectoryInstructionUpdatesAndPermissions(t *testing.T) {
	const step = `{"tool":"read","input":{"path":"pkg/lib/file"}}
{"text":"ok"}
`
	k, dir := mockKernel(t, strings.Repeat(step, 3), func(c *Config) { c.Titles = false; c.Permissions.Deny = []string{"read(pkg/lib/AGENTS.md)"} })
	writeConfigFixture(t, filepath.Join(dir, "pkg/lib/file"), "data")
	writeConfigFixture(t, filepath.Join(dir, "pkg/lib/AGENTS.md"), "private rules")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"first rules", "first rules", "second rules"} {
		writeConfigFixture(t, filepath.Join(dir, "pkg/AGENTS.md"), value)
		if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "read"}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var contexts []string
	for _, e := range events {
		if e.Kind == "context" {
			contexts = append(contexts, string(e.Payload))
		}
	}
	if len(contexts) != 2 || !strings.Contains(contexts[0], "first rules") || !strings.Contains(contexts[1], "second rules") {
		t.Fatal(contexts)
	}
}

func TestDirectoryInstructionBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		depth, size int
		wantWarning string
	}{
		{"exact", 4, instructionLimit, ""},
		{"over total", 5, instructionLimit, "128 KiB"},
		{"oversized file", 1, instructionLimit + 1, "32 KiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := strings.Repeat("pkg/", tc.depth) + "file"
			change := `{"tool":"write","input":{"path":"` + target + `","content":"ok"}}` + "\n"
			k, dir := mockKernel(t, change+change+`{"text":"done"}`, func(c *Config) { c.Titles = false; c.PermissionMode = "auto" })
			for i := 1; i <= tc.depth; i++ {
				prefix := "outer"
				if i == tc.depth {
					prefix = "innermost-rule"
				}
				writeConfigFixture(t, filepath.Join(dir, strings.Repeat("pkg/", i), "AGENTS.md"), prefix+strings.Repeat("x", tc.size-len(prefix)))
			}
			s, err := k.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			if _, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "write"}); err != nil {
				t.Fatal(err)
			}
			req, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(req)), "\n")
			if len(lines) < 2 || !strings.Contains(lines[1], "innermost-rule") || !strings.Contains(lines[1], tc.wantWarning) {
				t.Fatalf("missing rules or warning %q", tc.wantWarning)
			}
			_, err = os.Stat(filepath.Join(dir, target))
			if tc.wantWarning != "" && !os.IsNotExist(err) || tc.wantWarning == "" && err != nil {
				t.Fatalf("write result: %v", err)
			}
		})
	}
}

func TestDirectoryInstructionsBeforeWrite(t *testing.T) {
	const change = `{"tool":"write","input":{"path":"pkg/lib/file","content":"ok"}}` + "\n"
	k, dir := mockKernel(t, change+change+`{"text":"done"}
{"tool":"read","input":{"path":"pkg/lib/file"}}
{"text":"read"}
`, func(c *Config) { c.Titles = false; c.PermissionMode = "auto" })
	writeConfigFixture(t, filepath.Join(dir, "pkg", "AGENTS.md"), "pkg rules")
	writeConfigFixture(t, filepath.Join(dir, "pkg", "lib", "AGENTS.md"), "lib rules")
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	for _, text := range []string{"write", "read"} {
		if _, err = k.Prompt(t.Context(), s.ID, Prompt{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "pkg/lib/file"))
	if err != nil || string(data) != "ok" {
		t.Fatal(string(data), err)
	}
	req, _ := os.ReadFile(k.llm.record)
	lines := strings.Split(strings.TrimSpace(string(req)), "\n")
	if len(lines) != 5 || strings.Contains(lines[0], "pkg rules") || !strings.Contains(lines[1], "No changes made") || strings.Index(lines[1], "pkg rules") >= strings.Index(lines[1], "lib rules") || strings.Count(lines[4], "pkg rules") != 1 {
		t.Fatalf("requests: %.500s", req)
	}
}
