package cli

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
)

func pasteKeys(text string) string {
	return ansi.BracketedPasteStart + text + ansi.BracketedPasteEnd
}

func TestPasteDraft(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, tc := range []struct{ keys, want string }{
		{"ac\x02" + pasteKeys("b\r\n\r/exit\n") + "!", "ab\n\n/exit\n!c"},
		{"中👩‍💻\x1b[13;2uXY\x1b[A!\x1b[B?", "中👩‍💻!\nXY?"},
		{pasteKeys("first\n\nlast") + "\x1b[A!", "first\n!\nlast"},
		{pasteKeys("first\n") + "\x7f", "first"},
		{pasteKeys("a\n\tb\x03\x04\x15\x1b[13;5uc") + "\x15\x19", "a\n\tbc"},
		{"kept" + pasteKeys(strings.Repeat("字", maxDraftBytes/3+1)), "kept"},
	} {
		e := newLineEditor(nil, tty)
		e.input = tc.keys
		e.keys = make(chan string)
		close(e.keys)
		if _, err := e.read(t.Context(), e.draft, lineMarker, nil, false); err != io.EOF || e.pasteTarget != noPaste || len(e.pending) != 0 {
			t.Fatalf("paste submitted or did not finish: %v, %v, %v", err, e.pasteTarget, e.pending)
		}
		if got := string(e.draft.text); got != tc.want || e.draft.breaks != strings.Count(tc.want, "\n") {
			t.Fatalf("draft %q with %d breaks, want %q", got, e.draft.breaks, tc.want)
		}
		for _, width := range []int{8, 25, 80} {
			row := promptLine(lineMarker, e.draft, width)
			if strings.ContainsAny(row.text, "\r\n\t") || row.cells >= width || row.cells != ansi.StringWidth(row.text) {
				t.Errorf("draft at width %d: %+v", width, row)
			}
		}
	}
}

func TestImagePromptCommands(t *testing.T) {
	for _, tc := range []struct {
		text, want string
		mixed      bool
	}{
		{"\x00/compact hello", "/compact hello", true},
		{"/compact\x00hello", "/compact hello", true},
		{" /compact hello\x00", "/compact hello", true},
		{"\x00/exit", "/exit", true},
		{"\x00compare /compact", "compare /compact", false},
		{"\x00", "", false},
	} {
		line := inputLine{text: tc.text, images: []string{"image.png"}}
		prompt := line.prompt()
		if prompt != tc.want {
			t.Errorf("%q submitted as %q, want %q", line.display(), prompt, tc.want)
			continue
		}
		command, arg := splitCommand(prompt)
		if mixed := commandPrefix(prompt) && line.mixedCommand(t.Context(), nil, command, arg); mixed != tc.mixed {
			t.Errorf("%q: mixed command = %v", line.display(), mixed)
		}
	}
}

func TestImageLoginMasksPreviewAndSubmission(t *testing.T) {
	for _, tc := range []struct{ text, command string }{
		{"\x00/login magpie private-fixture", "/login"},
		{" \x00 /provider magpie private-fixture", "/provider"},
		{"/login\x00magpie private-fixture", "/login"},
		{"/login magpie\x00private-fixture", "/login"},
	} {
		line := inputLine{text: tc.text, images: []string{"image.png"}}
		draft := newDraft()
		draft.restore(line)
		want := tc.command + " [arguments hidden]"
		if preview, display := draftText(draft.preview().text), draft.take().display(); preview != want || display != want {
			t.Errorf("%s preview = %q, submitted display = %q", tc.command, preview, display)
		}
	}
}

func TestImagePaste(t *testing.T) {
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	dir := filepath.Join(t.TempDir(), "Application Support", "rex", "uploads")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "CleanShot 2026-12-30 at 15.33.55@2x.jpg")
	other := filepath.Join(dir, "截图.PNG")
	for _, name := range []string{path, other} {
		if err := os.WriteFile(name, []byte("\xff\xd8\xff\xe0"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	escaped := strings.ReplaceAll(path, " ", `\ `)
	if filepath.Separator == '\\' {
		escaped = path
	}
	for _, tc := range []struct {
		keys, want string
		images     []string
	}{
		{pasteKeys(" "+escaped+" ") + "看这张图", "[Image]看这张图", []string{path}},
		{pasteKeys(`"` + path + `"`), "[Image]", []string{path}},
		{pasteKeys(path) + "\x7fok", "ok", nil},
		{"测" + pasteKeys(path) + "试\x02\x02\x1b[3~", "测试", nil},
		{pasteKeys(path) + "\x15再看\x19", "再看[Image]", []string{path}},
		{pasteKeys(path) + "\x02" + pasteKeys(other), "[Image][Image]", []string{other, path}},
		{pasteKeys(path) + "\x02\x1b[3~[Image]", "[Image]", nil},
	} {
		e := newLineEditor(nil, tty)
		e.keys = make(chan string, len(tc.keys))
		for i := range len(tc.keys) {
			e.keys <- tc.keys[i : i+1]
		}
		close(e.keys)
		if _, err := e.read(t.Context(), e.draft, lineMarker, nil, false); err != io.EOF {
			t.Fatal(err)
		}
		row := promptLine(lineMarker, e.draft, 80)
		if got := ansi.Strip(row.text); got != "› "+tc.want || row.cells != ansi.StringWidth(got) {
			t.Errorf("row = %+v, want %q", row, tc.want)
		}
		line := e.draft.take()
		if line.display() != tc.want || !slices.Equal(line.images, tc.images) {
			t.Fatalf("got %+v, want %q with images %q", line, tc.want, tc.images)
		}
		e.draft.restore(line)
		if restored := e.draft.take(); restored.text != line.text || !slices.Equal(restored.images, line.images) {
			t.Errorf("restoring %+v gave %+v", line, restored)
		}
	}
	data, err := os.ReadFile(tty.Name())
	if err != nil || strings.Contains(string(data), "CleanShot") || strings.Contains(string(data), "uploads") {
		t.Fatalf("raw path in terminal output: %q, %v", data, err)
	}
	for _, text := range []string{"[Image]", "file: " + escaped, "https://host/pic.png", "@" + path, path + "\n" + other, dir, path + ".png"} {
		if got := pastedImagePath(text); got != "" {
			t.Errorf("unexpected attachment %q from %q", got, text)
		}
	}
	e := newLineEditor(nil, tty)
	e.state = new(readline.State)
	e.input = " " + escaped + " "
	e.keys = make(chan string, 1)
	e.keys <- "说明\r"
	close(e.keys)
	line, err := e.next(t.Context())
	if err != nil || line.display() != "[Image]说明" || !slices.Equal(line.images, []string{path}) {
		t.Fatalf("unmarked drop = %+v, %v", line, err)
	}
}
