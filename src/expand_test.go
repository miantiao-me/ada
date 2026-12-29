package ada

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestMentionPreviewsShareModelWindowAndRespectLines(t *testing.T) {
	k, dir := mockKernel(t, "")
	for _, name := range []string{"a", "b", "c", "d"} {
		writeConfigFixture(t, filepath.Join(dir, name), strings.Repeat("一行文字\n", 1000))
	}
	s := Scope{Config: k.Config, Session: Session{CWD: dir}, modelContext: 16384}
	files, notes := mentions(s, "@a @b @c @d @a @a:301-600")
	if len(files) != 5 || notes != "" {
		t.Fatalf("got %d attachments, %q", len(files), notes)
	}
	total := 0
	for _, f := range files[:4] {
		total += len(f.Text)
		if !strings.Contains(f.Text, "continue with offset=") || !strings.Contains(f.Text, taintClose) {
			t.Fatal("missing continuation or trust boundary")
		}
	}
	if total < 7<<10 || total > 8<<10 || strings.Count(files[4].Text, "一行文字") != 300 {
		t.Fatalf("unexpected page budget (%d) or clipped explicit range", total)
	}
	s.Config.Permissions.Deny = []string{"read(b)", "read(c)"}
	single, _ := mentions(s, "@a")
	mixed, _ := mentions(s, "@unknown @a @b @c @missing")
	if len(mixed) != 1 || mixed[0].Text != single[0].Text {
		t.Fatal("skipped mentions consumed the preview budget")
	}
}

func TestResumedSessionUsesLaunchRulesForMentionsAndTools(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	launch, saved := filepath.Join(root, "launch [config]"), filepath.Join(root, "saved")
	configHome := filepath.Join(root, "config")
	writeConfigFixture(t, ProjectConfig(launch), `{"titles":false,"permissions":{"deny":["read(blocked.txt)"]}}`)
	writeConfigFixture(t, ProjectConfig(saved), `{invalid config`)
	writeConfigFixture(t, filepath.Join(configHome, "ada", "projects.json"),
		wire.JSON(map[string]any{launch: wire.Object{"permissions": Rules{Deny: []string{"read(anchored.txt)"}}}}))
	anchor := filepath.Join(launch, "anchored.txt")
	writeConfigFixture(t, filepath.Join(saved, "blocked.txt"), "BLOCKED_FIXTURE")
	writeConfigFixture(t, filepath.Join(saved, "anchored.txt"), "SESSION_FIXTURE")
	writeConfigFixture(t, anchor, "LAUNCH_FIXTURE")
	mock := filepath.Join(root, "model.jsonl")
	writeConfigFixture(t, mock, wire.JSON(wire.Object{"tools": []wire.Object{
		{"name": "read", "input": wire.Object{"path": "blocked.txt"}},
		{"name": "read", "input": wire.Object{"path": "anchored.txt"}},
		{"name": "read", "input": wire.Object{"path": anchor}},
	}})+"\n{\"text\":\"Done.\"}\n")
	cfg, err := LoadConfigWithEnvironment(launch, []string{
		"XDG_CONFIG_HOME=" + configHome, "ADA_MOCK_SCRIPT=" + mock, "ADA_OFFLINE=1",
	})
	if err != nil {
		t.Fatal(err)
	}
	k, err := Open(launch, filepath.Join(root, "sessions.db"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	s, err := k.NewSession(saved)
	if err != nil {
		t.Fatal(err)
	}
	results, err := k.Start(t.Context(), s.ID, Prompt{Text: `Read @blocked.txt, @anchored.txt, and @"` + anchor + `".`})
	if err != nil {
		t.Fatal(err)
	}
	if result := <-results; result.IsError {
		t.Fatalf("resume failed: %+v", result)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var user, tools string
	for _, event := range events {
		switch event.Kind {
		case "user":
			user = string(event.Payload)
		case "tool_result":
			tools += string(event.Payload)
		}
	}
	if !strings.Contains(user, "SESSION_FIXTURE") || strings.Contains(user, "BLOCKED_FIXTURE") || strings.Contains(user, "LAUNCH_FIXTURE") {
		t.Fatalf("unexpected attachments in resumed prompt: %s", user)
	}
	if !strings.Contains(tools, "SESSION_FIXTURE") || strings.Count(tools, "denied by permission rule") != 2 ||
		strings.Contains(tools, "BLOCKED_FIXTURE") || strings.Contains(tools, "LAUNCH_FIXTURE") {
		t.Fatalf("unexpected results from resumed tools: %s", tools)
	}
}

func TestMentionsApplyReadRules(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(cwd, "review.txt"), "Review fixture.")
	writeConfigFixture(t, filepath.Join(cwd, "blocked.txt"), "Denied fixture.")
	writeConfigFixture(t, filepath.Join(cwd, ".env.local"), "Protected fixture.")
	cfg := Config{Permissions: Rules{Ask: []string{"read(review.txt)"}, Deny: []string{"read(blocked.txt)"}}}
	blocks, notice := mentions(Scope{Session: Session{CWD: cwd}, Config: cfg}, "Check @review.txt @blocked.txt and @.env.local")
	if len(blocks) != 1 || !strings.Contains(blocks[0].Text, "Review fixture.") || !strings.Contains(notice, "@blocked.txt not attached") {
		t.Fatalf("attached %v with notice %q", blocks, notice)
	}
}

func TestMentionsSkipPrivateKeyFilesOutsideCredentialDirectories(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"id_rsa", "id_ed25519", "private/signing.pem", "id_ed25519.pub"} {
		writeConfigFixture(t, filepath.Join(cwd, filepath.FromSlash(path)), "Fixture "+path)
	}
	blocks, notice := mentions(Scope{Session: Session{CWD: cwd}}, "Check @id_rsa @id_ed25519 @private/signing.pem @id_ed25519.pub")
	if len(blocks) != 1 || !strings.Contains(blocks[0].Text, "Fixture id_ed25519.pub") || strings.Count(notice, "not attached (credential store)") != 3 {
		t.Fatalf("attached %v with notice %q", blocks, notice)
	}
}

func TestMentionsUseTheHostHomeForReadRules(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	processHome := filepath.Join(root, "process-home")
	t.Setenv("HOME", processHome)
	t.Setenv("USERPROFILE", processHome)
	hostHome := filepath.Join(root, "host [home]")
	writeConfigFixture(t, filepath.Join(hostHome, "notes.txt"), "First line.\nDenied fixture.\n")
	writeConfigFixture(t, filepath.Join(hostHome, "public.txt"), "Public fixture.")
	scope := Scope{
		Session: Session{CWD: root},
		Config: Config{
			env:         environment{"HOME": hostHome, "USERPROFILE": hostHome},
			Permissions: Rules{Deny: []string{"read(~/notes.txt)"}},
		},
	}
	for _, path := range []string{"~/notes.txt", "host [home]/notes.txt", filepath.ToSlash(filepath.Join(hostHome, "notes.txt"))} {
		blocks, notice := mentions(scope, `Review @"`+path+`:2" and @~/public.txt.`)
		if len(blocks) != 1 || !strings.Contains(blocks[0].Text, "Public fixture.") || notice != "@"+path+" not attached (denied by read(~/notes.txt))" {
			t.Errorf("%s attached %v with notice %q", path, blocks, notice)
		}
	}
}

func TestQuotedMentionsEndAtTheFirstDoubleQuote(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows file names cannot contain double quotes")
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		`report "draft".txt`: "first line\nselected line\nlast line\n",
		`report \`:           "a different file\n",
		`plain note.txt`:     "second attachment\n",
	} {
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	scope := Scope{Session: Session{CWD: cwd}}
	blocks, notices := mentions(scope, `Inspect @"report \"draft\".txt:2" and @"plain note.txt".`)
	if notices != "" || len(blocks) != 2 {
		t.Fatalf("attachments = %+v, notices = %q", blocks, notices)
	}
	if text := blocks[0].Text; !strings.Contains(text, "a different file") || strings.Contains(text, "selected line") {
		t.Fatalf("first quote should end the reference after the literal backslash: %q", text)
	}
	if !strings.Contains(blocks[1].Text, "second attachment") {
		t.Fatalf("following reference was lost: %q", blocks[1].Text)
	}
}

func TestQuotedMentionsPreserveLiteralBackslashes(t *testing.T) {
	text := `@"C:\notes folder\daily.txt" @"folder with a trailing slash\" and @"another file.txt"`
	want := []fileMention{{path: `C:\notes folder\daily.txt`}, {path: `folder with a trailing slash\`}, {path: "another file.txt"}}
	if got := parseMentions(text); !slices.Equal(got, want) {
		t.Fatalf("mentions = %+v, want %+v", got, want)
	}
}

func TestQuotedMentionsAttachFilesWithLiteralBackslashesInSequence(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows file names cannot contain backslashes or quotes")
	}
	cwd := t.TempDir()
	for name, text := range map[string]string{
		`release brief\`:   "first fixture",
		" second note.txt": "second fixture",
	} {
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	scope := Scope{Session: Session{CWD: cwd}}
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		{`Read @"release brief\" and @" second note.txt".`, []string{"first fixture", "second fixture"}},
		{`Read @"release brief\"@" second note.txt".`, []string{"first fixture", "second fixture"}},
		{`Read @"release brief\" and reply with "OK".`, []string{"first fixture"}},
	} {
		blocks, notices := mentions(scope, tc.prompt)
		if notices != "" || len(blocks) != len(tc.want) {
			t.Errorf("%s attached %+v with notices %q", tc.prompt, blocks, notices)
			continue
		}
		for i, want := range tc.want {
			if !strings.Contains(blocks[i].Text, want) {
				t.Errorf("%s attachment %d = %q, want %q", tc.prompt, i, blocks[i].Text, want)
			}
		}
	}
}

func TestQuotedMentionRangeEndsAtClosingQuote(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(cwd, "report notes.txt"), "first line\nsecond line\nthird line\n")
	scope := Scope{Session: Session{CWD: cwd}}
	for _, prompt := range []string{`@"report notes.txt":2`, `@"report notes.txt"#L2`} {
		blocks, notices := mentions(scope, prompt+` @"report notes.txt:2"`)
		if len(blocks) != 2 || notices != "" {
			t.Errorf("%s attached %v with notices %q", prompt, blocks, notices)
			continue
		}
		if full := blocks[0].Text; !strings.HasPrefix(full, "<attached-file path=\"report notes.txt\">\n") ||
			!strings.Contains(full, "first line") || !strings.Contains(full, "third line") {
			t.Errorf("%s should attach the complete file: %q", prompt, full)
		}
		if ranged := blocks[1].Text; !strings.HasPrefix(ranged, "<attached-file path=\"report notes.txt\" lines=\"2-2\">\n") ||
			!strings.Contains(ranged, "second line") || strings.Contains(ranged, "first line") || strings.Contains(ranged, "third line") {
			t.Errorf("range inside quotes attached %q", ranged)
		}
	}
}

func TestFileMentionsParseRangesBeforeResolvingPaths(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"report.txt":          "line one\nline two\nline three\n",
		"report.txt#L2":       "exact fragment\n",
		"report notes.txt":    "line one\nline two\nline three\n",
		"report notes.txt#L2": "exact fragment\n",
		"A&B's notes.txt":     "checklist\n",
		"missing base#L2":     "exact fragment\n",
	}
	type testCase struct {
		prompt, header, content string
	}
	tests := []testCase{
		{`@"A&B's notes.txt"`, `path="A&B's notes.txt"`, "checklist"},
		{`@report.txt#L2`, `path="report.txt" lines="2-2"`, "line two"},
		{`@"report notes.txt#L2"`, `path="report notes.txt" lines="2-2"`, "line two"},
		{`@"report notes.txt#L3"`, `path="report notes.txt" lines="3-3"`, "line three"},
		{`@"report notes.txt:3"`, `path="report notes.txt" lines="3-3"`, "line three"},
		{`@"report notes.txt:3" @"report notes.txt#L3"`, `path="report notes.txt" lines="3-3"`, "line three"},
	}
	if filepath.Separator != '\\' {
		files["report.txt:2"] = "exact colon\n"
		files["report notes.txt:2"] = "exact colon\n"
		tests = append(tests,
			testCase{`@report.txt:2`, `path="report.txt" lines="2-2"`, "line two"},
			testCase{`@"report notes.txt:2"`, `path="report notes.txt" lines="2-2"`, "line two"},
		)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	scope := Scope{Session: Session{CWD: cwd}}
	for _, tc := range tests {
		blocks, notices := mentions(scope, tc.prompt)
		if len(blocks) != 1 || notices != "" ||
			!strings.HasPrefix(blocks[0].Text, "<attached-file "+tc.header+">\n") ||
			!strings.Contains(blocks[0].Text, tc.content) || strings.Contains(blocks[0].Text, "line one") {
			t.Errorf("%s attached %+v with notices %q", tc.prompt, blocks, notices)
		}
	}
	if blocks, notices := mentions(scope, `@"missing base#L2"`); len(blocks) != 0 || notices != "" {
		t.Errorf("a missing base path should not fall back to the literal range: %+v, %q", blocks, notices)
	}
	if blocks, notices := mentions(scope, `@#L2 @"#L2"`); len(blocks) != 1 || notices != "" ||
		!strings.Contains(blocks[0].Text, `lines="2-2"`) || !strings.Contains(blocks[0].Text, "report notes.txt") {
		t.Errorf("ranges with an empty base should attach one working directory listing: %+v, %q", blocks, notices)
	}
}

func TestFileMentionsExpandHomeOnlyWithASlash(t *testing.T) {
	cwd, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	scope := Scope{Session: Session{CWD: cwd}, Config: Config{env: environment{"HOME": home}}}
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("home fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	blocks, notices := mentions(scope, "@~ @~/notes.txt")
	if notices != "" || len(blocks) != 1 || !strings.Contains(blocks[0].Text, "home fixture") {
		t.Fatalf("mentions = %+v, notices = %q", blocks, notices)
	}
	if err := os.WriteFile(filepath.Join(cwd, "~"), []byte("workspace fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	blocks, notices = mentions(scope, "@~")
	if notices != "" || len(blocks) != 1 || !strings.Contains(blocks[0].Text, "workspace fixture") {
		t.Fatalf("mentions = %+v, notices = %q", blocks, notices)
	}
}

func TestFileMentionKeepsWorkspaceTildeDirectory(t *testing.T) {
	cwd, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	const name = "case notes.txt"
	if err := os.Mkdir(filepath.Join(cwd, "~"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "~", name), []byte("workspace fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, name), []byte("home fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: Session{CWD: cwd}, Config: Config{env: environment{"HOME": home, "USERPROFILE": home}}}
	relative := `@"./~/` + name + `"`
	blocks, notices := mentions(scope, relative+` @"~/`+name+`"`)
	if len(blocks) != 2 || notices != "" || !strings.Contains(blocks[0].Text, "workspace fixture") || !strings.Contains(blocks[1].Text, "home fixture") {
		t.Fatalf("%q produced %+v, notices %q", relative, blocks, notices)
	}
}

func TestFileMentionKeepsTabsInPath(t *testing.T) {
	const path = "review\tdetails.txt"
	if got := parseMentions("Read " + `@"` + path + `"`); !slices.Equal(got, []fileMention{{path: path}}) {
		t.Fatalf("parsed attachments = %+v, want %q", got, path)
	}
}

func TestFileMentionsAttachNamesWithLiteralQuotes(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows file names cannot contain double quotes")
	}
	cwd := t.TempDir()
	for _, name := range []string{`report"draft".txt`, `"leading".txt`} {
		writeConfigFixture(t, filepath.Join(cwd, name), "Saved fixture.\n")
		mention := "@./" + name
		blocks, notice := mentions(Scope{Session: Session{CWD: cwd}}, "Read "+mention)
		if len(blocks) != 1 || notice != "" || !strings.Contains(blocks[0].Text, "Saved fixture.") {
			t.Errorf("%q did not attach %q: %+v (%s)", mention, name, blocks, notice)
		}
	}
}

func TestMentionAndReadRedactionBeforeClipping(t *testing.T) {
	k, dir := mockKernel(t, "")
	const token = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz"
	path := filepath.Join(dir, "notes")
	writeConfigFixture(t, path, "first "+token+"\n"+strings.Repeat(".", 815)+token+"\n")
	s := Scope{Config: k.Config, Session: Session{CWD: dir}, toolBatchSize: 16}
	blocks, _ := mentions(s, "@notes")
	if len(blocks) != 1 || strings.Contains(blocks[0].Text, "sk-ant-api03") || !strings.Contains(blocks[0].Text, "[REDACTED:sk-ant]") {
		t.Error("file mention included a credential")
	}
	r := s.readFile(t.Context(), path, "notes", wire.Object{"offset": 2})
	out := k.prepareToolResult(s, wire.Block{Name: "read", ID: "read"}, r)
	if text := wire.Str(out.payload["content"]); strings.Contains(text, "sk-ant-api03") || !strings.Contains(text, "[REDACTED:sk-ant]") {
		t.Error("clipped read was not redacted")
	}
}
