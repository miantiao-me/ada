package ada

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

func TestToolResultBatchAndFollowUpRead(t *testing.T) {
	calls := make([]wire.Object, 8)
	for i := range calls {
		calls[i] = wire.Object{"name": "read", "input": wire.Object{"path": fmt.Sprintf("data%d.txt", i)}}
	}
	fixture := wire.JSON(wire.Object{"tools": calls}) + `
{"tool":"read","input":{"path":"data0.txt"}}
{"tool":"codemode","input":{"code":"return (await tools.read({path:'data0.txt'})).includes('last line')"}}
{"text":"Done."}`
	k, dir := mockKernel(t, fixture, func(c *Config) { c.Titles, c.CacheReads = false, true })
	for i := range calls {
		writeConfigFixture(t, filepath.Join(dir, fmt.Sprintf("data%d.txt", i)), strings.Repeat("中文示例📖\n", 500)+"last line\n")
	}
	_, requests := runProfile(t, k, dir, "coding")
	var results []string
	for _, m := range wire.Arr(requests[len(requests)-1]["messages"]) {
		for _, item := range wire.Arr(wire.Obj(m)["content"]) {
			if b := wire.Obj(item); b["type"] == "tool_result" {
				results = append(results, wire.Str(b["content"]))
			}
		}
	}
	if len(results) != 10 {
		t.Fatalf("got %d results", len(results))
	}
	total := 0
	for _, result := range results[:8] {
		total += len(result)
		if result != results[0] || !strings.Contains(result, "中文示例📖") || !strings.Contains(result, "continue with offset=") {
			t.Fatalf("unexpected read: %s", result)
		}
	}
	if total < 14<<10 || total > 16<<10 || len(results[8]) < 7<<10 || len(results[8]) > 8<<10 {
		t.Errorf("batch: %d bytes, single: %d bytes", total, len(results[8]))
	}
	if !strings.Contains(results[9], "→ true") {
		t.Errorf("Codemode lost its input before filtering: %s", results[9])
	}
	if _, err := os.Stat(filepath.Join(k.Config.env.dataDir(), "tool-output")); !os.IsNotExist(err) {
		t.Error("reading text should not create output files")
	}
}

func TestLargeBatchSharesOutputDirectory(t *testing.T) {
	calls := make([]wire.Object, 32)
	for i := range calls {
		calls[i] = wire.Object{"name": "grep", "input": wire.Object{"path": "data.txt", "pattern": "match", "output_mode": "content"}}
	}
	k, dir := mockKernel(t, wire.JSON(wire.Object{"tools": calls})+"\n"+`{"text":"Done."}`, func(c *Config) { c.Titles = false })
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	writeConfigFixture(t, filepath.Join(dir, "data.txt"), strings.Repeat("matching text in the fixture\n", 90))
	session, requests := runProfile(t, k, dir, "coding")
	output := filepath.Join(k.Config.env.dataDir(), "tool-output", session.ID)
	var batch strings.Builder
	for _, m := range wire.Arr(requests[1]["messages"]) {
		for _, item := range wire.Arr(wire.Obj(m)["content"]) {
			if block := wire.Obj(item); block["type"] == "tool_result" {
				batch.WriteString(wire.Str(block["content"]))
			}
		}
	}
	files, err := os.ReadDir(output)
	if err != nil || len(files) != len(calls) || batch.Len() > 16<<10 || strings.Count(batch.String(), output) != 1 {
		t.Fatalf("batch of %d files, %d bytes, %v", len(files), batch.Len(), err)
	}
	for _, file := range files {
		if !strings.Contains(batch.String(), file.Name()) {
			t.Errorf("missing output reference %q", file.Name())
		}
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for _, e := range events {
		if e.Kind == "tool_result" {
			last = e.ID
		}
	}
	scope := Scope{Session: session, Config: k.Config, state: &scopeState{}}
	writeConfigFixture(t, filepath.Join(output, ".env"), "matching text")
	for _, call := range []wire.Block{
		{Name: "read", Input: wire.Object{"path": output}},
		{Name: "glob", Input: wire.Object{"path": output, "pattern": "*"}},
		{Name: "grep", Input: wire.Object{"path": output, "pattern": "matching text"}},
	} {
		result := k.dispatch(t.Context(), scope, call)
		if result.IsError || !strings.Contains(result.Content, files[0].Name()) || strings.Contains(result.Content, ".env") {
			t.Errorf("%s of own saved output: %q", call.Name, result.Content)
		}
		other := scope
		other.Session.ID = NewID("s")
		if result := k.dispatch(t.Context(), other, call); !result.IsError {
			t.Errorf("%s exposed another session's output: %q", call.Name, result.Content)
		}
	}
	page := k.searchHistory(scope, wire.Object{"id": last})
	var matches []transcriptLine
	if wire.UnmarshalExact([]byte(page.Content), &matches) != nil || len(matches) != 1 || !strings.Contains(matches[0].Text, output) {
		t.Error("a single result retrieved by ID lost the directory needed to read its output")
	}
}

func TestSavedOutputWithAliasedDataDirectory(t *testing.T) {
	k, dir := mockKernel(t, "")
	data := filepath.Join(dir, "store")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "data-link")
	createTestSymlink(t, data, alias)
	t.Setenv("XDG_DATA_HOME", alias)
	s := Scope{Session: Session{ID: "s_own", CWD: dir}, Config: k.Config, state: &scopeState{}}
	own := filepath.Join(alias, "ada", "tool-output", s.Session.ID)
	other := filepath.Join(data, "ada", "tool-output", "s_other", "other.txt")
	writeConfigFixture(t, other, "private")
	for _, name := range []string{"own.txt", "denied.txt", "keys.txt"} {
		writeConfigFixture(t, filepath.Join(own, name), "match")
	}
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(own, "keys.txt"))
	createTestSymlink(t, other, filepath.Join(own, "link.txt"))
	s.Config.Permissions.Deny = []string{"read(**/denied.txt)"}
	for _, call := range []wire.Block{
		{Name: "read", Input: wire.Object{"path": own}},
		{Name: "glob", Input: wire.Object{"path": own, "pattern": "*"}},
		{Name: "grep", Input: wire.Object{"path": own, "pattern": "."}},
	} {
		result := k.dispatch(t.Context(), s, call)
		if result.IsError || !strings.Contains(result.Content, "own.txt") || strings.Count(result.Content, ".txt") != 1 {
			t.Errorf("%s with aliased storage: %q", call.Name, result.Content)
		}
	}
	for _, path := range []string{other, filepath.Join(own, "link.txt"), filepath.Join(own, "keys.txt")} {
		if result := k.dispatch(t.Context(), s, wire.Block{Name: "read", Input: wire.Object{"path": path}}); !result.IsError {
			t.Errorf("read of %s allowed", path)
		}
	}
	if result := k.dispatch(t.Context(), s, wire.Block{Name: "write", Input: wire.Object{"path": filepath.Join(own, "own.txt"), "content": "replacement"}}); !result.IsError {
		t.Error("saved output was writable")
	}
	for _, id := range []string{"", ".", "..", "../s_other", "x/../s_other", dir} {
		if got := toolOutputDir(data, id); got != "" {
			t.Errorf("unsafe output directory for %q: %s", id, got)
		}
	}
}

func TestSavedOutputReadsPreUpgradeDirectory(t *testing.T) {
	k, dir := mockKernel(t, "")
	const id = "s_archive.v1"
	s := Scope{Session: Session{ID: id, CWD: dir}, Config: k.Config, state: &scopeState{}}
	data := s.Config.env.dataDir()
	root := filepath.Join(data, "tool-output")
	old := filepath.Join(root, id, "old.txt")
	writeConfigFixture(t, old, "first\narchived line\n")
	fresh, err := saveToolOutput(data, id, "fresh", "new output")
	if err != nil || filepath.Dir(fresh) != filepath.Join(root, "session."+snapshotHash([]byte(id))) {
		t.Fatalf("new output = %q, %v", fresh, err)
	}
	for _, call := range []wire.Block{
		{Name: "read", Input: wire.Object{"path": old, "offset": 2, "limit": 1}},
		{Name: "grep", Input: wire.Object{"path": filepath.Dir(old), "pattern": "archived", "output_mode": "content"}},
	} {
		if result := k.dispatch(t.Context(), s, call); result.IsError || !strings.Contains(result.Content, "archived line") {
			t.Errorf("%s of legacy output: %s", call.Name, result.Content)
		}
	}
	for _, other := range []string{"s_other.v1", "s_Archive.v1", "../" + id, filepath.Base(filepath.Dir(fresh))} {
		guard := s.Config.env.workspaceGuard(dir, other)
		if !guard(old) || !guard(fresh) || !guard(filepath.Join(root, other, "old.txt")) {
			t.Errorf("session %q can read another session's output", other)
		}
	}
	createTestSymlink(t, filepath.Dir(old), filepath.Join(root, "s_link.v1"))
	if !s.Config.env.workspaceGuard(dir, "s_link.v1")(filepath.Join(root, "s_link.v1", "old.txt")) {
		t.Error("accepted redirected legacy directory")
	}
	if result := k.dispatch(t.Context(), s, wire.Block{Name: "write", Input: wire.Object{"path": old, "content": "replacement"}}); !result.IsError {
		t.Error("legacy output was writable")
	}
	s.Config.Permissions.Deny = []string{"read(**/old.txt)"}
	if result := k.dispatch(t.Context(), s, wire.Block{Name: "read", Input: wire.Object{"path": old}}); !result.IsError {
		t.Error("legacy output bypassed read denial")
	}
	t.Setenv("ADA_KEYCHAIN_FILE", old)
	if !s.readGuard()(old) {
		t.Error("legacy output bypassed keychain protection")
	}
}

func TestSavedOutputRejectsLegacyAliases(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "tool-output")
	for _, pair := range [][2]string{{"s_own", "s_Own"}, {"s_Café.v1", "s_Cafe\u0301.v1"}, {"s_Archive.v1", "s_archive.v1"}} {
		original, alias := pair[0], pair[1]
		file := filepath.Join(root, original, "old.txt")
		writeConfigFixture(t, file, "old")
		if toolOutputReader(dir, alias)(filepath.Join(root, alias, "old.txt")) {
			t.Errorf("legacy reader for %q accepted a spelling of %q", alias, original)
		}
	}
	// An old non-native directory can also alias a current native session.
	writeConfigFixture(t, filepath.Join(root, "s_Upper", "old.txt"), "old")
	if _, err := os.Stat(filepath.Join(root, "s_upper")); err == nil && toolOutputReader(dir, "s_Upper")(filepath.Join(root, "s_Upper", "old.txt")) {
		t.Error("legacy reader accepted a directory shared with a native ID")
	}
}

func TestSavedOutputSeparatesSessionSpellings(t *testing.T) {
	dir := t.TempDir()
	first, err := saveToolOutput(dir, "s_owned", "first", "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := saveToolOutput(dir, "s_Owned", "second", "second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(first), filepath.Base(second))); !os.IsNotExist(err) {
		t.Errorf("other session's output visible in %s: %v", filepath.Dir(first), err)
	}
	for id, path := range map[string]string{"s_owned": first, "s_Owned": second} {
		if filepath.Dir(path) != toolOutputDir(dir, id) {
			t.Errorf("unexpected output path for %s: %s", id, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("missing output for %s: %v", id, err)
		}
	}
}

func TestSavedOutputRespectsEmbeddedAndHostRoots(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host")
	t.Setenv("XDG_DATA_HOME", host)
	alias := filepath.Join(dir, "alias")
	if err := os.MkdirAll(host, 0700); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, host, alias)
	for _, root := range []string{host, alias, filepath.Join(DataDir(), "private")} {
		env := environment{"XDG_DATA_HOME": root}
		path := filepath.Join(toolOutputDir(env.dataDir(), "s_own"), "out.txt")
		writeConfigFixture(t, path, "saved")
		resolved, err := ResolveExistingPath(path)
		if err != nil {
			t.Fatal(err)
		}
		wantBlocked := root != host && root != alias
		if env.workspaceGuard(dir, "s_own")(resolved) != wantBlocked {
			t.Errorf("guard for %s, want blocked=%v", root, wantBlocked)
		}
	}
}

func TestSavedOutputRejectsRedirectedDirectories(t *testing.T) {
	for _, redirect := range []string{"tool-output", "session"} {
		t.Run(redirect, func(t *testing.T) {
			k, dir := mockKernel(t, "")
			s := Scope{Session: Session{ID: "s_own", CWD: dir}, Config: k.Config}
			root := filepath.Join(s.Config.env.dataDir(), "tool-output")
			link, target := root, filepath.Join(dir, "outside")
			if redirect == "session" {
				link, target = filepath.Join(root, s.Session.ID), filepath.Join(root, "s_other")
			}
			if err := os.MkdirAll(target, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			createTestSymlink(t, target, link)
			result := k.prepareToolResult(s, wire.Block{Name: "grep", ID: "report"}, ToolResult{Content: strings.Repeat("log\n", 3000)})
			files, err := os.ReadDir(target)
			if err != nil || len(files) != 0 || strings.Contains(result.result.note, "saved at") {
				t.Fatalf("redirected output: %v, %v, %q", files, err, result.result.note)
			}
		})
	}
}

func TestToolPreviewKeepsRedactedOutputReadable(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: session, Config: k.Config, toolBatchSize: 2, state: &scopeState{}}
	const secret = "sk-ant-api03-abcdefghijklmnop"
	content := "start\n" + strings.Repeat("行📖\n", 400) + "middle " + secret + "\n" + strings.Repeat("more\n", 1800) + "failed\n[exit code 4]"
	total := 0
	var path string
	for i := range 2 {
		result := k.prepareToolResult(scope, wire.Block{Name: "bash", ID: fmt.Sprint(i)}, ToolResult{Content: content, IsError: true})
		text := wire.Str(result.payload["content"])
		total += len(text)
		if !result.result.IsError || !utf8.ValidString(text) || !strings.Contains(text, "start\n") || !strings.HasSuffix(TaintBody(text), "failed\n[exit code 4]") || strings.Contains(text, "middle") {
			t.Fatalf("missing status or unexpected content: %s", text)
		}
		_, note, _ := strings.Cut(text, "The full output is saved at ")
		path, _, _ = strings.Cut(note, ";")
	}
	if total > 16<<10 {
		t.Fatalf("batch: %d bytes", total)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != scope.redact(content) || strings.Contains(string(saved), secret) {
		t.Fatalf("expected a complete redacted copy: %v", err)
	}
	result := k.dispatch(t.Context(), scope, wire.Block{Name: "read", Input: wire.Object{"path": path, "offset": 402, "limit": 1}})
	if result.IsError || !strings.Contains(result.Content, "middle") || strings.Contains(result.Content, secret) {
		t.Fatalf("cannot retrieve the omitted line: %s", result.Content)
	}
}

func TestBackgroundReportHistoryPages(t *testing.T) {
	k, _ := mockKernel(t, "")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("📖中文\n\t\"quoted\"\n", 350)
	event, err := k.Store.Append(t.Context(), session.ID, "agent_report", wire.Object{"report": body, "agent": "general"}, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: session, Config: k.Config}
	var got strings.Builder
	for {
		result := k.searchHistory(scope, wire.Object{"id": event.ID, "offset": got.Len()})
		var page []struct {
			Text string
			Next int `json:"next_offset"`
		}
		if len(result.framed("history_search")) > 8<<10 || wire.UnmarshalExact([]byte(result.Content), &page) != nil || len(page) != 1 || page[0].Text == "" {
			t.Fatalf("invalid page: %s", result.Content)
		}
		got.WriteString(page[0].Text)
		if page[0].Next == 0 {
			break
		}
		if page[0].Next != got.Len() {
			t.Fatalf("next offset %d, got %d bytes", page[0].Next, got.Len())
		}
	}
	if got.String() != body {
		t.Fatal("history pages lost part of the report")
	}
}

func TestNestedReadPreservesLongLineBoundaries(t *testing.T) {
	input := strings.Repeat("x", 1999) + strings.Repeat("\r", 240) + "rest\r\n" + strings.Repeat("y", 1999) + strings.Repeat("\r", 240) + "\n"
	got, err := readText(t.Context(), strings.NewReader(input), 0, 0, maxToolOutput, Redact)
	want := "     1\t" + strings.Repeat("x", 1999) + "\r… [line truncated]\n     2\t" + strings.Repeat("y", 1999) + "\n"
	if err != nil || got != want {
		t.Fatalf("long lines with carriage returns: %q, %v", got, err)
	}
}

func TestSavedToolOutputRetainsResultsWhenACallIDIsReused(t *testing.T) {
	dir := t.TempDir()
	callID := "call.report:测试/preview"
	first, err := saveToolOutput(dir, "s_reuse", callID, "Original command output.")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := filepath.Base(first), "call_report________preview.txt"; got != want {
		t.Fatalf("saved filename = %q, want %q", got, want)
	}
	second, err := saveToolOutput(dir, "s_reuse", callID, "Command output after rewind.")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(second) != toolOutputDir(dir, "s_reuse") {
		t.Fatalf("the second result used %q after the first used %q", second, first)
	}
	for path, want := range map[string]string{first: "Original command output.", second: "Command output after rewind."} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Errorf("saved output %s = %q, %v, want %q", path, data, err, want)
		}
	}
}

func TestHistorySearchReturnsReadableToolPages(t *testing.T) {
	k, _ := mockKernel(t, "")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: session, Config: k.Config}
	body := taint("read", strings.Repeat("证据📖\n", 4400))
	event, err := k.Store.Append(t.Context(), session.ID, "tool_result", wire.Object{"content": body, "name": "read", "tool_use_id": "a"}, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, nested := range []bool{false, true} {
		scope.nested = nested
		var joined strings.Builder
		for {
			r := k.searchHistory(scope, wire.Object{"id": event.ID, "offset": joined.Len()})
			output := k.prepareToolResult(scope, wire.Block{Name: "history_search", ID: "search"}, r)
			raw := TaintBody(wire.Str(output.payload["content"]))
			var page []struct {
				Text string
				Next int `json:"next_offset"`
			}
			if wire.UnmarshalExact([]byte(raw), &page) != nil || len(page) != 1 || page[0].Text == "" {
				t.Errorf("nested=%v: unreadable history page: %.90s", nested, raw)
				break
			}
			joined.WriteString(page[0].Text)
			if page[0].Next == 0 {
				break
			}
			if page[0].Next != joined.Len() {
				t.Fatal("wrong continuation offset")
			}
		}
		if joined.String() != body {
			t.Errorf("nested=%v: returned %d of %d bytes", nested, joined.Len(), len(body))
		}
	}
}

func TestHistorySearchBoundsMatchesBeforeEncoding(t *testing.T) {
	k, _ := mockKernel(t, "")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	s := Scope{Session: session, Config: k.Config, modelContext: 8192}
	for range 8 {
		text := strings.Repeat("前文", 500) + "TARGET" + strings.Repeat("\t\n", 1800)
		if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": text}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	output := k.prepareToolResult(s, wire.Block{Name: "history_search", ID: "matches"}, k.searchHistory(s, wire.Object{"query": "target"}))
	raw := wire.Str(output.payload["content"])
	var hits []transcriptLine
	if len(raw) > 2<<10 || wire.UnmarshalExact([]byte(TaintBody(raw)), &hits) != nil || len(hits) != 8 {
		t.Fatalf("invalid search preview: %d bytes, %d matches", len(raw), len(hits))
	}
	for _, hit := range hits {
		if hit.ID == "" || !strings.Contains(hit.Text, "TARGET") {
			t.Fatalf("missing match: %+v", hit)
		}
	}
}

func TestReadPageStopsAtPreview(t *testing.T) {
	r := strings.NewReader("first\nsecond\n" + strings.Repeat("more\n", 100000))
	got, err := readText(t.Context(), r, 1, 1, maxToolOutput, Redact)
	if err != nil || !strings.Contains(got, "first") || !strings.Contains(got, "continue with offset=2") || r.Len() == 0 {
		t.Fatalf("page %q, unread bytes %d, error %v", got, r.Len(), err)
	}
}

func TestReadPageCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := strings.NewReader(strings.Repeat("x", 3000) + "\n" + strings.Repeat("y", 2*mediaProbeBytes))
	redact := func(line string) string { cancel(); return line }
	if _, err := readText(ctx, r, 1, 2, maxToolOutput, redact); err != context.Canceled || r.Len() == 0 {
		t.Fatalf("read continued after cancellation: %v", err)
	}
}
