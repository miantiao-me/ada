package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/bubbles/v2/list"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
)

func TestPickerUsesStableValues(t *testing.T) {
	rows := []list.Item{
		choice{"/model  Show or set model", "/model "},
		choice{"/mode  Permissions", "/mode "},
		choice{"解决👩‍💻登录", "first"},
		choice{"解决👩‍💻登录", "second"},
	}
	p := &panel{query: editBuffer(), picker: newPicker(rows)}
	draft := "keep"
	fill := func(value string) { draft = value }
	for _, k := range "mode" {
		p.key(k, fill)
	}
	if got := p.picker.SelectedItem().(choice).value; got != "/mode " {
		t.Errorf("exact command lost to prefix: %q", got)
	}
	p.key(readline.CharCtrlU, fill)
	for _, k := range "💻登" {
		p.key(k, fill)
	}
	if view := ansi.Strip(p.view(30, 6)); !strings.Contains(view, "👩‍💻登录") {
		t.Fatalf("split a grapheme: %q", view)
	}
	p.key(keyDown, fill)
	if !p.key(readline.CharEnter, fill) || draft != "second" {
		t.Fatal("duplicate labels lost original value")
	}
	p.key(readline.CharCtrlU, fill)
	if got := p.picker.SelectedItem().(choice).value; got != "/model " {
		t.Fatalf("clearing filter changed order: %q", got)
	}
	for _, k := range "nomatch" {
		p.key(k, fill)
	}
	for _, k := range []rune{keyDown, pageDown, pageUp, readline.CharLineEnd, keyUp} {
		p.key(k, fill)
		p.view(10, 3)
	}
	draft = "unchanged"
	if !p.key(readline.CharEnter, fill) || draft != "unchanged" {
		t.Fatal("empty selection replaced draft")
	}
}

func TestNarrowPanelSearch(t *testing.T) {
	query := strings.Repeat("中文", 8) + "search👩‍💻尾"
	b := browser{history: []string{query}, reply: "a" + query + "\nsecond row"}
	for _, key := range []rune{readline.CharBckSearch, ctrlO} {
		p, err := b.panel(t.Context(), key, "")
		if err != nil {
			t.Fatal(err)
		}
		view := func(width int) []string {
			t.Helper()
			lines := strings.Split(ansi.Strip(p.view(width, 4)), "\n")
			if len(lines) != 4 {
				t.Fatalf("%s at width %d: wrapped rows %q", p.title, width, lines)
			}
			for _, line := range lines {
				if ansi.StringWidth(line) > width {
					t.Errorf("%s at width %d: row too wide %q", p.title, width, line)
				}
			}
			return lines
		}
		row := 0
		if key == ctrlO {
			p.key('/', nil)
			row = 3
		} else if line := view(12)[0]; !strings.Contains(line, "History") {
			t.Errorf("hid the title when it fits: %q", line)
		}
		for _, k := range query {
			p.key(k, nil)
		}
		for width := 7; width <= 24; width++ {
			line := view(width)[row]
			if !strings.HasSuffix(line, "👩‍💻尾▏") || key == ctrlO && !strings.HasPrefix(line, "/") {
				t.Errorf("%s at width %d: missing query tail or cursor %q", p.title, width, line)
			}
		}
		if line := view(80)[row]; !strings.HasSuffix(line, query+"▏") {
			t.Errorf("%s lost query after resize: %q", p.title, line)
		}
		controls := []string{"Enter", "Esc"}
		if key == ctrlO {
			p.key(readline.CharEnter, nil)
			if header := view(7)[0]; !strings.Contains(header, "1 match") {
				t.Errorf("missing search result count: %q", header)
			}
			p.key(readline.CharForward, nil) // Scroll into the middle of a wide glyph.
			if lines := view(7); !strings.Contains(lines[2], "row") {
				t.Errorf("horizontal scroll displaced next line: %q", lines)
			}
			controls = []string{"/", "n/N", "q"}
		} else {
			p.key('!', nil)
			view(7) // The empty list must also fit.
		}
		footer := view(16)[3]
		for _, control := range controls {
			if !strings.Contains(footer, control) {
				t.Errorf("%s missing %q in %q", p.title, control, footer)
			}
		}
	}
}

func TestPanelKeepsInputWithEditor(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, test := range []struct{ input, want string }{
		{"\x12\x1b[B\r\n!\r", "first!"},
		{"draft\x12\x03!\r", "draft!"},
		{"draft\x0f/汉字\rNq!\r", "draft!"},
		{"\x12" + ansi.BracketedPasteStart + "fi\x10\x12\r\nrst" + ansi.BracketedPasteEnd + "\r!\r", "first!"},
		{"draft\x12" + ansi.BracketedPasteStart + "\r/exit\r\x03" + ansi.BracketedPasteEnd + "\x03!\r", "draft!"},
		{"draft\x0f/" + ansi.BracketedPasteStart + "a\r\nq\x03" + ansi.BracketedPasteEnd + "\r\nnq!\r", "draft!"},
		{"draft\x0f" + ansi.BracketedPasteStart + "q\r/exit\n" + ansi.BracketedPasteEnd + "q!\r", "draft!"},
		{"draft\x12\x1b!\r", "draft!"},
		{ansi.BracketedPasteStart + "x\x0f\x12\x10\x07\x0e" + ansi.BracketedPasteEnd + "\r", "x"},
	} {
		e := newLineEditor(nil, tty)
		e.browse = &browser{profile: colorprofile.ASCII, history: []string{"first", "second"}}
		e.keys = make(chan string, len(test.input))
		for i := 0; i < len(test.input); i++ {
			e.keys <- test.input[i : i+1]
		}
		close(e.keys)
		if got, err := e.read(t.Context(), e.draft, lineMarker, nil, false); got.text != test.want || err != nil || e.frame != "" {
			t.Errorf("%q gave %q, %v, want %q", test.input, got, err, test.want)
		}
	}
	for _, k := range "\x0f\x12\x10\x07\x0e" {
		e := newLineEditor(nil, tty)
		e.browse = &browser{profile: colorprofile.ANSI}
		e.input = "y" + string(k) + "es\r"
		if got, err := e.read(t.Context(), e.draft, "> ", nil, true); got.text != "" || err != nil {
			t.Fatalf("shortcut %#x in approval gave %q, %v", k, got, err)
		}
	}
}

func TestHighlightReplyViewportStartsInsideTemplate(t *testing.T) {
	const source = "```js\nconst s = `前缀\nconst x = 42;\n后缀`;\n```"
	for _, colors := range []bool{false, true} {
		v := replyViewport(source, colors)
		v.SetWidth(24)
		v.SetHeight(1)
		v.SetYOffset(2)
		line := strings.TrimRight(v.View(), " ")
		if colors {
			if !strings.HasPrefix(line, "\x1b[38;5;") || !strings.HasSuffix(line, "const x = 42;"+terminalReset) {
				t.Errorf("template literal parsed as a separate statement: %q", line)
			}
		} else if line != "const x = 42;" {
			t.Errorf("plain viewport: %q", line)
		}
	}
}

func TestHistorySubmitAfterEnter(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, keys := range []string{"\x12\r", "\x12\r\x1b[106;5u", "\x12\x1b[13u\n"} {
		e := newLineEditor(nil, tty)
		e.browse = &browser{history: []string{"hello"}}
		e.input = keys
		e.keys = make(chan string, 2)
		e.wake = func() {
			e.keys <- ""
			e.keys <- "\n" // Ctrl+J after the selection was accepted.
			close(e.keys)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		line, err := e.read(ctx, e.draft, lineMarker, nil, false)
		cancel()
		if err != nil || line.text != "hello" {
			t.Errorf("history keys %q: line %q, draft %q, %v", keys, line, e.draft.text, err)
		}
	}
}

func TestHistorySubmitOnRedraw(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.browse = &browser{history: []string{"hello"}}
		e.input = "\x12\r"
		e.keys = make(chan string)
		e.wake = func() {
			go func() {
				synctest.Wait()
				// Type Ctrl+J as soon as the selected draft appears. The keyboard
				// delivers readable keys before acknowledging a pending wake.
				if e.prompt.text == "" {
					e.keys <- ""
					synctest.Wait()
				}
				e.keys <- "\n"
				close(e.keys)
			}()
		}
		if line, err := e.read(t.Context(), e.draft, lineMarker, nil, false); err != nil || line.text != "hello" {
			t.Fatalf("Ctrl+J after history selection: %q, %v", line.text, err)
		}
	})
}

func TestHistoryConsumesCancelledDialogWake(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.browse = &browser{history: []string{"hello"}}
		e.state = new(readline.State)
		e.keys = make(chan string, 3)
		ask := func(keys ...string) (string, error) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			e.wake = func() {
				for _, batch := range keys {
					e.keys <- batch
				}
			}
			stop := e.collect(ctx, runningInput{interrupt: cancel})
			defer stop()
			return e.dialog(ctx, "Allow?\n", true)
		}
		// Cancel the task and open history before the first wake is delivered.
		if _, err := ask("\x03\x12", "", "\x03second\r"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if line, err := e.next(t.Context()); err != nil || line.text != "second" {
			t.Fatalf("next line = %q, %v", line, err)
		}
		if answer, err := ask("", "n\r"); err != nil || answer != "n" {
			t.Fatalf("second approval = %q, %v, waiting = %v", answer, err, e.waiting)
		}
	})
}

func TestReplyResizeClampsOffsets(t *testing.T) {
	b := browser{reply: "first\nsecond\nthird\nfourth\nlast " + strings.Repeat("x", 35)}
	p, err := b.panel(t.Context(), ctrlO, "")
	if err != nil {
		t.Fatal(err)
	}
	p.view(32, 4)
	p.key('G', nil)
	p.key(readline.CharForward, nil)
	if p.pager.XOffset() == 0 || p.pager.YOffset() == 0 {
		t.Fatal("did not scroll to the bottom right")
	}
	view := ansi.Strip(p.view(80, 12))
	if !strings.Contains(view, "first") || !strings.Contains(view, "last "+strings.Repeat("x", 35)) {
		t.Fatalf("reply after resize = %q", view)
	}
}

func TestReplySearchAndScroll(t *testing.T) {
	b := browser{profile: colorprofile.ANSI256, reply: "标题\x1b]52;c;YWJj\a\n模型 1\n" + strings.Repeat("中👩‍💻文\n", 100) + strings.Repeat("x", 80) + "模型 2\n"}
	p, err := b.panel(t.Context(), ctrlO, "")
	if err != nil {
		t.Fatal(err)
	}
	p.view(32, 8)
	if strings.Contains(p.source, "YWJj") {
		t.Fatalf("control sequence leaked into reply: %q", p.source)
	}
	p.key(pageDown, nil)
	if p.pager.YOffset() < 2 {
		t.Fatal("PageDown did not scroll")
	}
	for _, k := range "/模型\rn" {
		p.key(k, nil)
	}
	if p.matches != 2 || p.pager.XOffset() == 0 || !strings.Contains(ansi.Strip(p.view(32, 8)), "模型 2") {
		t.Fatalf("last match not visible: %q", p.view(32, 8))
	}
	p.key('N', nil)
	if p.pager.XOffset() != 0 || !strings.Contains(ansi.Strip(p.view(32, 8)), "模型 1") {
		t.Fatal("did not return to first match")
	}
	for _, k := range "/💻\rn/\r" {
		p.key(k, nil)
		p.view(16, 4)
	}
	if p.pager.GetContent() != p.source {
		t.Fatal("empty search did not restore source")
	}
}

func TestReplyMatchBoundaries(t *testing.T) {
	for _, tc := range []struct{ text, query, want string }{
		{"中\n用户👩‍💻的回答", "💻", "👩‍💻"},
		{"cafe\u0301", "e", "e\u0301"},
		{"cafe\u0301🇨🇳", "\u0301🇨", "e\u0301🇨🇳"},
	} {
		hits, more := replyMatches(tc.text, tc.query)
		if more || len(hits) != 1 || tc.text[hits[0][0]:hits[0][1]] != tc.want {
			t.Errorf("%q matched %q at %v", tc.text, tc.query, hits)
		}
	}
	for _, n := range []int{1024, 1025} {
		hits, more := replyMatches(strings.Repeat("x\n", n), "x")
		if len(hits) != 1024 || more != (n > 1024) {
			t.Fatalf("got %d matches, more=%v for %d lines", len(hits), more, n)
		}
	}
	if hits, more := replyMatches(strings.Repeat("x", 1<<20), "x"); len(hits) != 4 || !more {
		t.Fatalf("repeated long line rendered %d matches, more=%v", len(hits), more)
	}
}

func TestPanelWaitIndicator(t *testing.T) {
	tty, err := os.CreateTemp(t.TempDir(), "display")
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.browse = &browser{}
		visible := func() string {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.prompt.text
		}
		defer e.startWait()()
		time.Sleep(300 * time.Millisecond)
		if visible() != "" {
			t.Fatal("indicator flashed during a short wait")
		}
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if !strings.Contains(visible(), "Waiting") {
			t.Fatal("missing waiting indicator")
		}
		fmt.Fprintln(promptWriter{e, tty}, "output")
		time.Sleep(time.Second)
		if e.indicator != nil || e.prompt.text != "" {
			t.Fatal("indicator remained after output")
		}
		e.draft.WriteString("未发送")
		defer e.startWait()()
		time.Sleep(time.Second)
		if e.indicator != nil || e.prompt.text != "" || e.draft.Reset() != "未发送" {
			t.Fatal("draft replaced by indicator")
		}
	})
}

func TestBrowserUsesOnlyCurrentWorkspaceAndLocalConfig(t *testing.T) {
	isolateModelCommandTest(t)
	cwd := t.TempDir()
	env := []string{"HOME=" + t.TempDir(), "ADA_OFFLINE=1", "ADA_KEYCHAIN_FILE=" + os.Getenv("ADA_KEYCHAIN_FILE")}
	cfg, err := ada.LoadConfigWithEnvironment(cwd, env)
	if err != nil {
		t.Fatal(err)
	}
	if rows := modelChoices(cfg); len(rows) == 0 || !strings.HasPrefix(rows[0].(choice).value, "/login ") {
		t.Fatal("first run without credentials offers no way to sign in")
	}
	cfg, err = ada.LoadConfigWithEnvironment(cwd, append(env, "OPENAI_API_KEY=fixture-openai-private-key"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := ada.Open(cwd, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	// The store keeps the path verbatim. Use the same resolved workspace as
	// the picker even when the platform's temporary directory is a symlink.
	for _, dir := range []string{k.CWD, filepath.Join(k.CWD, "other")} {
		s, err := k.Store.NewSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := k.Store.Append(t.Context(), s.ID, "user", map[string]string{"text": "hello"}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	b := browser{kernel: k}
	if b.remember("/login codex") || b.remember("fixture-openai-private-key") || len(b.history) > 0 {
		t.Fatal("recorded command or configured credential")
	}
	for i := range 110 {
		b.remember(fmt.Sprint(i))
	}
	if len(b.history) != 100 || b.history[0] != "10" {
		t.Fatal("history limit")
	}
	p, err := b.panel(t.Context(), readline.CharPrev, "/resume ")
	if err != nil || len(p.picker.VisibleItems()) != 1 {
		t.Fatalf("wrong session list: %v", err)
	}
	id := strings.TrimPrefix(p.picker.SelectedItem().(choice).value, "/resume ")
	if view := ansi.Strip(p.view(12, 3)); !strings.Contains(view, ada.ShortID(id)) {
		t.Errorf("narrow list hides untitled session ID: %q", view)
	}
	if err := k.Store.Title(id, "修复登录失败"); err != nil {
		t.Fatal(err)
	}
	p, err = b.panel(t.Context(), readline.CharNext, "")
	if err != nil {
		t.Fatal(err)
	}
	if view := ansi.Strip(p.view(12, 3)); !strings.Contains(view, "修复登录") {
		t.Errorf("narrow session list hides title: %q", view)
	}
	p, err = b.panel(t.Context(), readline.CharBell, "")
	if err != nil || !strings.HasPrefix(p.picker.SelectedItem().(choice).value, "/model openai/") || k.Config.Model != cfg.Model {
		t.Fatalf("did not prioritize connected models, or changed config: %v", err)
	}
	if terminalColors(io.Discard) {
		t.Error("non-terminal detected as color-capable")
	}
}
