package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func TestReplHelpStylesAndAlignsCommands(t *testing.T) {
	help := replHelp([]ada.Command{
		{Name: "help", Description: "Show commands", Source: "built-in"},
		{Name: "group", ArgumentHint: "[任务]", Description: "Group notes\nAdditional details", Source: "group.md"},
	})
	for _, want := range []string{
		"\x1b[1mcommands\x1b[0m\n  \x1b[36m/help                       \x1b[0m Show commands\n",
		"\x1b[1magent commands\x1b[0m\n  \x1b[36m/group [任务]               \x1b[0m Group notes\n",
		"@path attaches a file",
		"Shift+Enter inserts a line",
		"Backspace removes [Image]",
		"https://ada.agi.li/",
		"Enter guides the next model call",
		"Ctrl+Enter or Ctrl+J queues a new turn",
		"Run local commands on a line of their own",
		"In a list, Enter fills the prompt · Press Enter again to submit",
		"Ctrl+C clears a draft, exits an empty prompt or cancels a turn · Ctrl+D exits",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("help missing %q\n%s", want, help)
		}
	}
	if !strings.HasSuffix(help, terminalReset) {
		t.Error("help leaves the terminal's dim style active")
	}
}

func TestLinePromptScroll(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("中", 35), strings.Repeat("abc", 20), strings.Repeat("🙂", 30),
		strings.Repeat("👩‍💻", 30), strings.Repeat("e\u0301", 60),
	} {
		buf := editBuffer()
		buf.WriteString(text + "尾")
		for _, width := range []int{30, 31, 40} {
			editKey(buf, readline.CharLineEnd)
			row := promptLine(lineMarker, buf, width).text
			if ansi.StringWidth(row) >= width || !strings.HasSuffix(row, "尾") {
				t.Fatalf("prompt fills the last column or loses the end at width %d: %q", width, row)
			}
			for _, fragment := range []string{"\u200d", "💻", "\u0301"} {
				if strings.HasPrefix(row, lineMarker+"…"+fragment) {
					t.Fatalf("split grapheme at width %d: %q", width, row)
				}
			}
			editKey(buf, readline.CharBackward)
			row = promptLine(lineMarker, buf, width).text
			if ansi.StringWidth(row) >= width || !strings.HasSuffix(row, "尾\x1b[2D") {
				t.Fatalf("missing text to the right of the cursor at width %d: %q", width, row)
			}
		}
	}
}

func TestLinePromptResize(t *testing.T) {
	const clearLine = "\x1b[2K"
	const up = "\x1b[A" + clearLine
	text := strings.Repeat("D", 50)
	for _, tc := range []struct {
		text        string
		back, width int
		want        string
	}{
		{text, 0, 80, "\r" + clearLine},
		{text, 0, 30, "\r" + clearLine + up},
		{text, 0, 39, "\r" + clearLine + up},
		{text, 35, 31, "\r\x1b[1B" + clearLine + up},
		{text, 22, 30, "\r" + clearLine + up},
		{text + "12345678", 0, 30, "\r" + clearLine + up},
		{strings.Repeat("中", 8), 0, 9, "\r" + clearLine + up + up},
		{strings.Repeat("ab中", 18), 8, 17, "\r\x1b[1B" + clearLine + strings.Repeat(up, 4)},
	} {
		buf := editBuffer()
		buf.WriteString(tc.text)
		for range tc.back {
			editKey(buf, readline.CharBackward)
		}
		row := promptLine(lineMarker, buf, 80)
		if got := row.erase(tc.width); got != tc.want {
			t.Errorf("erase %q at %d columns = %q, want %q", row.text, tc.width, got, tc.want)
		}
	}
}

func TestLineInputKeys(t *testing.T) {
	for _, input := range []string{"测", "\x1b[D", "\x1bOF", "\x1b[3~", "\x1b[200~", "\x1b[201~"} {
		for n := range len(input) {
			if _, read := decodeKey(input[:n]); read != 0 {
				t.Fatalf("consumed incomplete key %q", input[:n])
			}
		}
		if key, n := decodeKey(input + "x"); key == 0 || n != len(input) {
			t.Fatalf("decoded %q as %d in %d bytes", input, key, n)
		}
	}
	if key, _ := decodeKey("\x1b[3~"); key != forwardDelete {
		t.Errorf("Delete key = %d", key)
	}
	if _, n := decodeKey("\x1b[\x03"); n != 2 {
		t.Errorf("incomplete escape swallowed Ctrl+C")
	}
	buf := editBuffer()
	buf.WriteString("中\ta\tb")
	editKey(buf, readline.CharBackward)
	row := promptLine(lineMarker, buf, 30)
	if row.text != lineMarker+"中    a       b\x1b[1D" || row.cursor != 16 || buf.Reset() != "中\ta\tb" {
		t.Errorf("tab stops or input separators changed: %+v", row)
	}
}

func TestLineEditingGraphemes(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, tc := range []struct{ keys, want string }{
		{"A👩‍💻\x7fB", "AB"},
		{"Ae\u0301\bB", "AB"},
		{"A👩‍💻\x1b[DB", "AB👩‍💻"},
		{"A👍🏽B\x01\x06\x06!", "A👍🏽!B"},
		{"A🇨🇳B\x02\x02\x1b[3~!", "A!B"},
		{"A👩‍💻\x02\x04B\x19", "AB👩‍💻"},
		{"Ae\u0301👩‍💻\x14", "A👩‍💻e\u0301"},
		{"A👩💻\x02\u200d\x7fB", "AB"},
		{"👩💻\x02\u200d!", "👩\u200d!💻"},
		{"🇳\x01🇨!", "🇨!🇳"},
		{"old\x15new\x0b\x19", "new"},
		{"abcXYZ\x02\x02\x02\x17q", "qXYZ"},
		{"keep cafe\u0301\x17!\x19", "keep !cafe\u0301"},
		{"one e\u0301two three\x01\x1bf\x1bd", "one  three"},
		{"one e\u0301two\x1bb!", "one !e\u0301two"},
		{"A👩‍💻B\x02\x0b\x01\x19", "BA👩‍💻"},
	} {
		// Exercise both a single read and splits inside UTF-8 and escape sequences.
		for _, size := range []int{len(tc.keys), 1} {
			e := newLineEditor(nil, tty)
			e.keys = make(chan string, len(tc.keys)+1)
			for i := 0; i < len(tc.keys); i += size {
				e.keys <- tc.keys[i : i+size]
			}
			e.keys <- "\r"
			close(e.keys)
			if got, err := e.read(t.Context(), e.draft, lineMarker, nil, false); err != nil || got.text != tc.want {
				t.Errorf("input %q in %d-byte chunks submitted %q, %v, want %q", tc.keys, size, got, err, tc.want)
			}
		}
	}
}

func TestLineDialogDuringPasteStart(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for split := 1; split < len(ansi.BracketedPasteStart); split++ {
		e := newLineEditor(nil, tty)
		e.input = ansi.BracketedPasteStart[:split]
		e.keys = make(chan string, 3)
		e.dialogs = make(chan lineDialog, 1)
		reply := make(chan string, 1)
		e.dialogs <- lineDialog{ctx: t.Context(), approval: true, message: "Allow?\n", reply: reply}
		e.wake = func() {
			// The reader has drained the tty, but the paste marker is incomplete.
			e.keys <- ""
			e.keys <- ansi.BracketedPasteStart[split:] + "\x15yes\r" + ansi.BracketedPasteEnd
			e.keys <- "no\r"
			close(e.keys)
		}
		e.read(t.Context(), e.draft, lineMarker, &runningInput{interrupt: func() {}}, false)
		select {
		case answer := <-reply:
			if answer != "no" || len(e.pending) != 0 || string(e.draft.text) != "yes\n" {
				t.Errorf("split at %d: answer %q, draft %q, queued %q", split, answer, string(e.draft.text), e.pending)
			}
		default:
			t.Errorf("split at %d: unanswered dialog", split)
		}
	}
}

func TestLineApprovalRejectsIgnoredKeys(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, keys := range []string{"y\x1b[Aes", "yes\t", "yes\x1b[105;5u", "yes\x1b[13;5u", ansi.BracketedPasteStart + "y\x15es" + ansi.BracketedPasteEnd} {
		e := newLineEditor(nil, tty)
		e.keys = make(chan string)
		close(e.keys)
		e.input = keys + "\r"
		if line, err := e.read(t.Context(), e.draft, "> ", nil, true); err != nil || line.text != "" {
			t.Errorf("approval input %q returned %q, %v", keys, line, err)
		}
	}
}

func TestLineLabelPreservesGraphemes(t *testing.T) {
	const title = "测👩‍💻e\u0301试\nnext line"
	if got := lineLabel(title, 5); got != "测👩‍💻e\u0301" {
		t.Errorf("five-column title = %q", got)
	}
	if got := lineLabel(title, 3); got != "测" {
		t.Errorf("three-column title = %q", got)
	}
}

func TestLineOutputSeparatesTextFromActivity(t *testing.T) {
	var text, activity strings.Builder
	c := lineClient{out: &text, activity: &activity}
	c.emit(ada.Update{Kind: "text", Text: "First"})
	c.emit(ada.Update{Kind: "notice", Text: "tool activated"})
	c.emit(ada.Update{Kind: "text", Text: " reply"})
	c.emit(ada.Update{Kind: "turn_end"})
	c.endLine()
	if got := text.String(); got != "First reply\n" {
		t.Fatalf("text = %q", got)
	}
	if got := activity.String(); got != "[tool activated]\n" {
		t.Fatalf("activity = %q", got)
	}

	c.tty = true
	activity.Reset()
	preview := strings.Repeat("中", 59) + "字a"
	c.emit(ada.Update{Kind: "tool_call", ToolID: "probe", ToolName: "read", Text: preview})
	framed := "<untrusted-data source=\"read\">\n \n\u3000file missing\u00a0\n\n</untrusted-data>\n\n[footer]"
	c.emit(ada.Update{Kind: "tool_result", ToolID: "probe", ToolName: "read", Text: framed, IsError: true})
	want := "\x1b[36m●\x1b[0m \x1b[1mread\x1b[0m \x1b[2m" + strings.TrimSuffix(preview, "a") + "\x1b[0m\n" +
		"\x1b[31m  ⎿ \u3000file missing\u00a0\x1b[0m\n"
	if got := activity.String(); got != want {
		t.Fatalf("activity = %q, want %q", got, want)
	}
}

func TestQuestionPreviewPreservesErrorsAndNoninteractiveOutput(t *testing.T) {
	var out strings.Builder
	c := lineClient{out: &out, activity: &out, interactiveQuestions: true}
	call := ada.Update{Kind: "tool_call", ToolName: "ask_user", ToolID: "q", Text: "Choose"}
	c.emit(ada.Update{Kind: "text", Text: "Before"})
	c.emit(call)
	c.emit(ada.Update{Kind: "tool_result", ToolName: "ask_user", ToolID: "q", Text: "question cancelled", IsError: true})
	if got := out.String(); got != "Before\n● ask_user\n  ⎿ question cancelled\n" {
		t.Fatalf("interactive error = %q", got)
	}
	out.Reset()
	c.interactiveQuestions = false
	c.emit(call)
	c.emit(ada.Update{Kind: "tool_result", ToolName: "ask_user", ToolID: "q", Text: "waiting"})
	if got := out.String(); got != "● ask_user Choose\n  ⎿ waiting\n" {
		t.Fatalf("noninteractive question = %q", got)
	}
}

func TestParallelToolPreviewsFollowCallOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		var out strings.Builder
		c := lineClient{out: &out, activity: &out}
		c.emit(ada.Update{Kind: "tool_call", ToolID: "a", ToolName: "read", Text: "a.txt"})
		c.emit(ada.Update{Kind: "tool_call", ToolID: "b", ToolName: "read", Text: "b.txt"})
		if got := out.String(); got != "● read a.txt\n" {
			t.Fatalf("running = %q", got)
		}
		a := ada.Update{Kind: "tool_result", ToolID: "a", ToolName: "read", Text: "first"}
		b := ada.Update{Kind: "tool_result", ToolID: "b", ToolName: "read", Text: "second"}
		if reverse {
			a, b = b, a
		}
		c.emit(a)
		c.emit(b)
		c.emit(ada.Update{Kind: "text", Text: "Done"})
		c.emit(ada.Update{Kind: "turn_end"})
		if got := out.String(); got != "● read a.txt\n  ⎿ first\n● read b.txt\n  ⎿ second\nDone\n" {
			t.Fatalf("reverse=%v: %q", reverse, got)
		}
	}
}

func TestRejectedToolDoesNotInterruptRunningPreview(t *testing.T) {
	var out strings.Builder
	c := lineClient{out: &out, activity: &out}
	c.emit(ada.Update{Kind: "tool_call", ToolID: "a", ToolName: "read", Text: "a.txt"})
	c.emit(ada.Update{Kind: "tool_result", ToolID: "b", ToolName: "bash", Text: "denied", IsError: true})
	c.emit(ada.Update{Kind: "tool_result", ToolID: "a", ToolName: "read", Text: "first"})
	if got := out.String(); got != "● read a.txt\n  ⎿ first\n● bash\n  ⎿ denied\n" {
		t.Fatalf("rejection = %q", got)
	}
}

func TestCancelledTurnKeepsCompletedToolPreviews(t *testing.T) {
	var out strings.Builder
	c := lineClient{out: &out, activity: &out}
	c.emit(ada.Update{Kind: "tool_call", ToolID: "a", ToolName: "bash", Text: "slow"})
	c.emit(ada.Update{Kind: "tool_call", ToolID: "b", ToolName: "read", Text: "b.txt"})
	c.emit(ada.Update{Kind: "tool_result", ToolID: "b", ToolName: "read", Text: "done"})
	c.emit(ada.Update{Kind: "turn_end", Text: "cancelled"})
	c.emit(ada.Update{Kind: "tool_call", ToolID: "a", ToolName: "bash", Text: "next"})
	if got := out.String(); got != "● bash slow\n● read b.txt\n  ⎿ done\n● bash next\n" {
		t.Fatalf("across turns = %q", got)
	}
}

func TestTerminalActivityStartsOnItsOwnLine(t *testing.T) {
	var out strings.Builder
	c := lineClient{tty: true, out: &out, activity: &out}
	c.emit(ada.Update{Kind: "text", Text: "First"})
	c.emit(ada.Update{Kind: "thinking", Text: "Checking"})
	c.emit(ada.Update{Kind: "text", Text: "Second"})
	c.emit(ada.Update{Kind: "notice", Text: "Update"})
	c.emit(ada.Update{Kind: "text", Text: "Third"})
	c.emit(ada.Update{Kind: "agent_status", Depth: 1, Agent: "worker", Text: "Ready"})
	if got := ansi.Strip(out.String()); got != "First\nChecking\nSecond\n[Update]\nThird\n    worker: Ready\n" {
		t.Fatalf("terminal output = %q", got)
	}
}

func TestLineShowsSessionModelAcrossCommands(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("GROK_BASE_URL", "")
	cwd := t.TempDir()
	t.Setenv("HOME", cwd)
	script := filepath.Join(cwd, "model.jsonl")
	if err := os.WriteFile(script, []byte("{\"text\":\"Ready.\"}\n{\"text\":\"Reviewed.\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADA_MOCK_SCRIPT", script)
	commands := filepath.Join(cwd, ".ada", "commands")
	if err := os.MkdirAll(commands, 0700); err != nil {
		t.Fatal(err)
	}
	const pinned = "openai/gpt-6.2-sol"
	if err := os.WriteFile(filepath.Join(commands, "review.md"), []byte("---\nmodel: "+pinned+"\n---\nReview the fixture.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ada.LoadConfig(cwd)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model, cfg.Titles = "grok/grok-4.7", false
	k, err := ada.Open(cwd, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}

	input := filepath.Join(cwd, "input")
	if err := os.WriteFile(input, []byte("\nHello.\n/model\n/status\n/review\n/exit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var reply, activity strings.Builder
	if code := lineLoop(t.Context(), k, session.ID, options{noSave: true}, in, &reply, &activity, ""); code != 0 || reply.String() != "Ready.\nReviewed.\n" {
		t.Fatalf("exit %d, reply %q, activity %q", code, reply.String(), activity.String())
	}
	if strings.Contains(activity.String(), "› ") {
		t.Fatalf("unexpected input prompt in script output: %q", activity.String())
	}
	if model := k.LastModel(session.ID); model != pinned {
		t.Errorf("stored model = %q, want command model %q", model, pinned)
	}
	if count := strings.Count(activity.String(), "grok/grok-4.7 · 1 step"); count != 2 {
		t.Errorf("found %d summaries for the session model, want 2\n%s", count, activity.String())
	}
	for _, want := range []string{"grok/grok-4.7 · openai-responses", "model     grok/grok-4.7 ·"} {
		if !strings.Contains(activity.String(), want) {
			t.Errorf("line output is missing %q\n%s", want, activity.String())
		}
	}
}

func TestGuidanceFitsTerminal(t *testing.T) {
	for _, tc := range []struct {
		width int
		want  string
	}{
		{80, "[1 queued] [next model call] 改用中文"},
		{20, "[1 queued] → 改用…"},
		{10, "→ 改用中…"},
		{4, "改…"},
	} {
		row := guidanceLine(terminalDim+"[1 queued]"+terminalReset+" ", "改用中文", tc.width)
		if ansi.Strip(row.text) != tc.want || row.cells >= tc.width || row.cells != ansi.StringWidth(row.text) {
			t.Errorf("guidance at width %d = %+v, want %q", tc.width, row, tc.want)
		}
	}
}

func TestGuidanceWaitsForStreamingMessage(t *testing.T) {
	var out strings.Builder
	c := lineClient{tty: true, out: &out, activity: &out}
	c.emit(ada.Update{Kind: "text", Text: "```go\nvar "})
	c.emit(ada.Update{Kind: "text", Text: "value int\n```"})
	c.showGuidance("\n\t change topic\nkeep it short")
	c.emit(ada.Update{Kind: "text", Text: "Revised"})
	c.emit(ada.Update{Kind: "turn_end"})
	got := ansi.Strip(out.String())
	if !strings.Contains(got, "var value int\n[next model call] change topic\nRevised\n") || strings.Count(got, "change topic") != 1 {
		t.Errorf("unexpected guidance placement in %q", got)
	}
}

func TestTerminalLineReplyKeepsStylesAcrossChunks(t *testing.T) {
	const text = "Warm \x1b[38;5;202mcolor\x1b[0m.\x1b[2K Done."
	want := terminalReset + "Warm \x1b[38;5;202mcolor\x1b[0m. Done." + terminalReset + "\n"
	for i := range len(text) + 1 {
		var out strings.Builder
		c := lineClient{tty: true, out: &out}
		c.emit(ada.Update{Kind: "text", Text: text[:i]})
		c.emit(ada.Update{Kind: "text", Text: text[i:]})
		c.emit(ada.Update{Kind: "turn_end"})
		c.endLine()
		if got := out.String(); got != want {
			t.Fatalf("reply split at byte %d = %q, want %q", i, got, want)
		}
	}
}

func TestTerminalLineReplyEndsAtTheLastVisibleLine(t *testing.T) {
	for _, fences := range []string{"```go", "```\n```\n"} {
		var out strings.Builder
		c := lineClient{tty: true, out: &out}
		c.emit(ada.Update{Kind: "text", Text: "Finished.\n" + fences})
		c.emit(ada.Update{Kind: "turn_end"})
		c.endLine()
		if got := strings.Count(out.String(), "\n"); got != 1 {
			t.Errorf("reply ending in %q has %d newlines, want 1", fences, got)
		}
	}
}

func TestProviderSelectionUsesStoredKeyWhenEnvIsUnset(t *testing.T) {
	root := t.TempDir()
	keys := filepath.Join(root, "keys.json")
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(root, "other-keys.json"))
	if err := os.WriteFile(keys, []byte(`{"fixture":"stored-fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ada.LoadConfigWithEnvironment(root, []string{
		"ADA_KEYCHAIN_FILE=" + keys,
		"XDG_CACHE_HOME=" + root,
		"XDG_CONFIG_HOME=" + root,
		"XDG_DATA_HOME=" + root,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Providers = map[string]ada.Provider{"fixture": {
		Name: "Fixture", BaseURL: "https://example.test/v1", APIKey: wire.Object{"env": "FIXTURE_REQUIRED_KEY"},
	}}
	p, message := providerSelection(cfg, "fixture ignored")
	if !p.Connected || message != "Fixture is connected via stored key" {
		t.Fatalf("with stored key: connected=%t, message=%q", p.Connected, message)
	}
	if err := os.Remove(keys); err != nil {
		t.Fatal(err)
	}
	p, message = providerSelection(cfg, "fixture")
	if p.Connected || message != "Fixture: your config reads the key from $FIXTURE_REQUIRED_KEY; set it and restart ada" {
		t.Fatalf("without stored key: connected=%t, message=%q", p.Connected, message)
	}
}

func TestLogoutRemovesSavedItemsWithEmptyOrNonStringValues(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	t.Setenv("ADA_KEYCHAIN_FILE", file)
	if err := os.WriteFile(file, []byte(`{"anthropic":"","google":null,"openai":"fixture-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"anthropic", "google"} {
		var out strings.Builder
		if err := replSubscription(t.Context(), ada.Config{}, "logout", provider, &out); err != nil {
			t.Fatal(err)
		}
		if want := "removed the " + provider + " key from " + file + "\n"; out.String() != want {
			t.Fatalf("logout output = %q, want %q", out.String(), want)
		}
		out.Reset()
		if err := replSubscription(t.Context(), ada.Config{}, "logout", provider, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "no stored "+provider+" key") {
			t.Fatalf("second logout output = %q", out.String())
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]string
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 1 || saved["openai"] != "fixture-key" {
		t.Fatalf("logout should leave the OpenAI entry intact, parse error: %v", err)
	}
}

func TestAgentActivityKeepsRedirectedReplyContinuous(t *testing.T) {
	var text, activity strings.Builder
	c := lineClient{out: &text, activity: &activity}
	for _, kind := range []string{"agent_start", "tool_call", "agent_end"} {
		c.emit(ada.Update{Kind: "text", Text: "片段"})
		c.emit(ada.Update{Kind: kind, Depth: 1, Agent: "worker", ToolName: "read"})
	}
	c.emit(ada.Update{Kind: "turn_end"})
	if got := text.String(); got != "片段片段片段\n" {
		t.Fatalf("redirected reply = %q", got)
	}
}
