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
	page := k.searchHistory(Scope{Config: k.Config, Session: session}, wire.Object{"id": last})
	var matches []transcriptLine
	if wire.UnmarshalExact([]byte(page.Content), &matches) != nil || len(matches) != 1 || !strings.Contains(matches[0].Text, output) {
		t.Error("a single result retrieved by ID lost the directory needed to read its output")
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
	first, err := saveToolOutput(dir, callID, "Original command output.")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := filepath.Base(first), "call_report________preview.txt"; got != want {
		t.Fatalf("saved filename = %q, want %q", got, want)
	}
	second, err := saveToolOutput(dir, callID, "Command output after rewind.")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(second) != dir {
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
