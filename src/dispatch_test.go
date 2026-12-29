package ada

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestCustomToolPreviewJSON(t *testing.T) {
	input := wire.ParseExact([]byte(`{"values":[1e-7,{"amount":1.25e-9},9007199254740993],"text":"\b\f\u007f<ok>"}`))
	original := wire.JSON(input)
	tool := wire.Block{Name: "custom", Input: input}
	want := `{"text":"\u0008\u000c\u007f<ok>","values":[0.0000001,{"amount":0.00000000125},9007199254740993]}`
	if got := ToolPreview(tool); got != want {
		t.Fatalf("preview = %q, want %q", got, want)
	}
	if got := wire.JSON(input); got != original {
		t.Fatalf("preview changed the tool arguments to %s", got)
	}
}

func TestHardLinkChangesFollowCallAndRewindOrder(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"edit","input":{"path":"primary.txt","old_string":"original","new_string":"middle"}},{"name":"read","input":{"path":"alias.txt"}},{"name":"write","input":{"path":"alias.txt","content":"final\n"}},{"name":"read","input":{"path":"primary.txt"}}]}
{"text":"done"}
`)
	primary, alias := filepath.Join(dir, "primary.txt"), filepath.Join(dir, "alias.txt")
	if err := os.WriteFile(primary, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(primary, alias); err != nil {
		t.Skipf("creating a test hard link: %v", err)
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var approvals []string
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Update the shared file", Mode: "ask", Approve: func(_ context.Context, ask Ask) Answer {
		for _, path := range ask.WritePaths {
			approvals = append(approvals, filepath.Base(path))
		}
		return Allow
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	if !slices.Equal(approvals, []string{"alias.txt", "primary.txt"}) {
		t.Fatalf("approval paths = %v", approvals)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var start string
	var reads []string
	for _, event := range events {
		switch event.Kind {
		case "user":
			start = event.ID
		case "tool_result":
			value := wire.Parse(string(event.Payload))
			if value["is_error"] == true {
				t.Fatalf("tool failed: %v", value)
			}
			if value["name"] == "read" {
				reads = append(reads, wire.Str(value["content"]))
			}
		}
	}
	if start == "" || len(reads) != 2 || !strings.Contains(reads[0], "middle") || !strings.Contains(reads[1], "final") {
		t.Fatalf("ordered reads = %q", reads)
	}
	assertShared := func(want string) {
		t.Helper()
		for _, path := range []string{primary, alias} {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Fatalf("%s = %q, %v", path, data, err)
			}
		}
		a, errA := os.Stat(primary)
		b, errB := os.Stat(alias)
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			t.Fatal("the paths no longer share the file")
		}
	}
	assertShared("final\n")
	for _, step := range []struct{ head, content string }{{start, "original\n"}, {events[len(events)-1].ID, "final\n"}} {
		r, err := k.Rewind(session.ID, step.head, true, false)
		if err != nil || len(r.Restored) != 1 || len(r.Conflicts) != 0 || len(r.Failed) != 0 {
			t.Fatalf("rewind: %+v, %v", r, err)
		}
		assertShared(step.content)
	}
}

func TestRewindDifferentSpellingsOfOneFile(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"Notes.txt","content":"first"}},{"name":"write","input":{"path":"notes.txt","content":"second"}}]}
{"text":"done"}
`)
	path := filepath.Join(dir, "Notes.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); errors.Is(err, os.ErrNotExist) {
		t.Skip("the test workspace uses a case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "Update the file", Mode: "yolo"}); err != nil {
		t.Fatal(err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, content string }{{events[0].ID, "original"}, {events[len(events)-1].ID, "second"}} {
		result, err := k.Rewind(s.ID, step.head, true, false)
		if err != nil || len(result.Restored) != 1 || len(result.Conflicts) != 0 || len(result.Failed) != 0 {
			t.Fatalf("rewind: %+v, %v", result, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != step.content {
			t.Fatalf("file = %q, %v, want %q", data, err, step.content)
		}
	}
}

func TestRewindKeepsHardLinkChangesIndependent(t *testing.T) {
	k, dir := mockKernel(t, "")
	file, alias := filepath.Join(dir, "notes.txt"), filepath.Join(dir, "archive.txt")
	writeConfigFixture(t, file, "edited")
	if err := os.Link(file, alias); err != nil {
		t.Skipf("creating a test hard link: %v", err)
	}
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	start, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "Edit the note and add an archive."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), s.ID, "tool_result", wire.Object{"files": storedFilesFixture(t, k.Store, dir,
		Change{Path: file, Before: []byte("original"), After: []byte("edited"), Existed: true},
		Change{Path: alias, After: []byte("edited")},
	)}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(s.ID, start.ID, true, false)
	if err != nil || len(result.Restored) != 2 || len(result.Conflicts)+len(result.Failed) != 0 {
		t.Fatalf("rewind: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("restored note = %q, %v", data, err)
	}
	if _, err := os.Lstat(alias); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive still exists: %v", err)
	}
}

func TestFileUpdatesRemainVisibleThroughAnOpenFile(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"notes/file.txt","content":"written text"}}
{"tool":"edit","input":{"path":"notes/file.txt","old_string":"written text","new_string":"edited"}}
{"text":"done"}
`)
	parent := filepath.Join(dir, "notes")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "file.txt")
	const original = "original text with more bytes"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	open, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := os.Chmod(parent, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "Update the existing file", Mode: "yolo"}); err != nil {
		t.Fatal(err)
	}
	assertContent := func(want string) {
		t.Helper()
		buf := make([]byte, len(want)+1)
		n, err := open.ReadAt(buf, 0)
		if !errors.Is(err, io.EOF) || string(buf[:n]) != want {
			t.Fatalf("contents through the open file = %q, %v, want %q", buf[:n], err, want)
		}
	}
	assertContent("edited")
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, content string }{{events[0].ID, original}, {events[len(events)-1].ID, "edited"}} {
		result, err := k.Rewind(s.ID, step.head, true, false)
		if err != nil || len(result.Restored) != 1 || len(result.Conflicts) != 0 || len(result.Failed) != 0 {
			t.Fatalf("rewind: %+v, %v", result, err)
		}
		assertContent(step.content)
	}
}

func TestHardLinkWriteHonorsAliasRules(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"primary.txt","content":"changed"}}
{"text":"done"}
`)
	primary, alias := filepath.Join(dir, "primary.txt"), filepath.Join(dir, "alias.txt")
	if err := os.WriteFile(primary, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(primary, alias); err != nil {
		t.Skipf("creating a test hard link: %v", err)
	}
	k.Config.Permissions.Deny = append(k.Config.Permissions.Deny, "edit(alias.txt)")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var update Update
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Write the shared file", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" {
			update = u
		}
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	if !update.IsError || !strings.Contains(update.Text, "edit(alias.txt)") {
		t.Fatalf("linked path was not checked: %+v", update)
	}
	if data, err := os.ReadFile(alias); err != nil || string(data) != "original" {
		t.Fatalf("alias = %q, %v", data, err)
	}
}

func TestHardLinkWriteKeepsAliasesOutsideWriteRootsPrivate(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"primary.txt","content":"changed"}}
{"text":"done"}
`)
	primary := filepath.Join(dir, "primary.txt")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(primary, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(primary, outside); err != nil {
		t.Skipf("creating a test hard link: %v", err)
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Write the file in the project", Mode: "yolo"})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	for _, file := range []struct{ path, content string }{{primary, "changed"}, {outside, "original"}} {
		if data, err := os.ReadFile(file.path); err != nil || string(data) != file.content {
			t.Fatalf("%s = %q, %v", file.path, data, err)
		}
	}
}

func TestWriteApprovalPreviewsDanglingLink(t *testing.T) {
	cwd, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(cwd, "alias.txt")); err != nil {
		t.Skipf("creating a test symlink: %v", err)
	}
	var approval Ask
	scope := Scope{
		Session: Session{CWD: cwd},
		Config:  Config{PermissionMode: "ask"},
		Approve: func(_ context.Context, ask Ask) Answer {
			approval = ask
			return Deny
		},
	}
	k := &Kernel{}
	result := k.dispatch(t.Context(), scope, wire.Block{
		Name:  "write",
		Input: wire.Object{"path": "alias.txt", "content": "new line\n"},
	})
	if want := "--- /dev/null\n+++ b/alias.txt\n@@ -0,0 +1 @@\n+new line\n"; approval.Diff != want {
		t.Fatalf("preview = %q, want %q", approval.Diff, want)
	}
	if !result.IsError || !strings.Contains(result.Content, "the user denied this call") {
		t.Fatalf("rejected write = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(cwd, "target.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target after rejecting the write: %v", err)
	}
}

func TestWriteReportsNonDirectoryParent(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"note.txt/sub","content":"replaced"}}
{"text":"done"}
`)
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var update Update
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Update note", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" {
			update = u
		}
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	if !update.IsError || update.Text != "cannot create parent of note.txt/sub: NotDir" {
		t.Fatalf("unexpected write result: %+v", update)
	}
}

func TestFileToolsFollowMissingSymbolicLinkTargets(t *testing.T) {
	k, cwd := mockKernel(t, `{"tool":"write","input":{"path":"note-link.txt","content":"created\n"}}
{"text":"done"}
`)
	if err := os.MkdirAll(filepath.Join(cwd, "one", "two"), 0700); err != nil {
		t.Fatal(err)
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(cwd, name)); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("creating a symbolic link: %v", err)
			}
			t.Fatal(err)
		}
	}
	link(filepath.Join(cwd, "one", "two"), "folder-link")
	const name = "note-link.txt"
	sep := string(filepath.Separator)
	target := "folder-link" + sep + ".." + sep + "note.txt"
	wantPath := filepath.Join(cwd, "one", "note.txt")
	if runtime.GOOS == "windows" {
		target = "note.txt"
		wantPath = filepath.Join(cwd, target)
	}
	link(target, name)
	if _, err := os.Readlink(filepath.Join(cwd, name)); err != nil && runtime.GOOS == "windows" {
		t.Skipf("reading a symbolic link with a missing target: %v", err)
	}
	link(".env.local", "protected-link.txt")
	scope := Scope{Session: Session{CWD: cwd}, Config: Config{PermissionMode: "yolo"}}
	for _, tool := range []string{"read", "edit"} {
		result := k.dispatch(t.Context(), scope, wire.Block{Name: tool, Input: wire.Object{"path": name, "old_string": "before", "new_string": "after"}})
		if !result.IsError || result.Content != "cannot read "+name+": FileNotFound" {
			t.Errorf("%s through a dangling link: %+v", tool, result)
		}
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var write Update
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Create the linked note", Mode: "yolo", Emit: func(update Update) {
		if update.Kind == "tool_result" {
			write = update
		}
	}})
	if err != nil || result.IsError || write.IsError || write.Text != "Created note-link.txt (8 bytes, 2 lines)" {
		t.Fatalf("write through a dangling link: %+v, %v", write, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil || len(events) == 0 {
		t.Fatalf("saved turn = %v, %v", events, err)
	}
	rewound, err := k.Rewind(session.ID, events[0].ID, true, false)
	if err != nil || !slices.Equal(rewound.Failed, []string{filepath.Join(cwd, name)}) || len(rewound.Restored) != 0 {
		t.Fatalf("rewind through the recorded alias: %+v, %v", rewound, err)
	}
	if got, err := os.ReadFile(wantPath); err != nil || string(got) != "created\n" {
		t.Errorf("target = %q, %v", got, err)
	}
	if got, err := os.Readlink(filepath.Join(cwd, name)); err != nil || got != target {
		t.Errorf("symbolic link = %q, %v", got, err)
	}
	protected := k.dispatch(t.Context(), scope, wire.Block{Name: "write", Input: wire.Object{"path": "protected-link.txt", "content": "fixture"}})
	if !protected.IsError || !strings.Contains(protected.Content, "blocked by policy (credential store)") {
		t.Errorf("write through a link to a protected path: %+v", protected)
	}
	if _, err := os.Stat(filepath.Join(cwd, ".env.local")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("protected target changed: %v", err)
	}
	if runtime.GOOS != "windows" {
		link("missing-directory"+sep, "directory-link")
		result := k.dispatch(t.Context(), scope, wire.Block{Name: "write", Input: wire.Object{"path": "directory-link", "content": "fixture"}})
		want := "cannot write directory-link: FileNotFound"
		if runtime.GOOS == "linux" {
			want = "cannot write directory-link: IsDir"
		}
		if !result.IsError || result.Content != want {
			t.Errorf("link that requires a directory = %+v", result)
		}
	}
	link("planned.txt", "reviewed-link.txt")
	scope.Config.PermissionMode = "ask"
	scope.Approve = func(_ context.Context, ask Ask) Answer {
		if got := ask.ApprovalSummary(); got != "write planned.txt" {
			t.Errorf("approval summary = %q, want the resolved target", got)
		}
		if err := os.Remove(filepath.Join(cwd, "reviewed-link.txt")); err != nil {
			t.Fatal(err)
		}
		link("unreviewed.txt", "reviewed-link.txt")
		return Allow
	}
	changed := k.dispatch(t.Context(), scope, wire.Block{Name: "write", Input: wire.Object{"path": "reviewed-link.txt", "content": "fixture"}})
	if !changed.IsError || changed.Content != "target changed before update" {
		t.Errorf("retargeted link: %+v", changed)
	}
	for _, name := range []string{"planned.txt", "unreviewed.txt"} {
		if _, err := os.Stat(filepath.Join(cwd, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected file at %s: %v", name, err)
		}
	}
}

func TestFileToolReadLimitsAreExclusive(t *testing.T) {
	k, cwd := mockKernel(t, "")
	scope := Scope{Session: Session{CWD: cwd}, Config: Config{PermissionMode: "yolo"}}
	for _, test := range []struct {
		tool, verb string
		size       int64
	}{{"write", "write", maxFileSnapshot}, {"edit", "read", maxEditBytes}, {"edit", "read", maxEditBytes + 1}} {
		path := filepath.Join(cwd, "limit.txt")
		if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, test.size); err != nil {
			t.Fatal(err)
		}
		result := k.dispatch(t.Context(), scope, wire.Block{Name: test.tool, Input: wire.Object{
			"path": "limit.txt", "content": "replacement", "old_string": "missing", "new_string": "replacement",
		}})
		if !result.IsError || result.Content != "cannot "+test.verb+" limit.txt: StreamTooLong" {
			t.Errorf("%s at %d bytes: %+v", test.tool, test.size, result)
		}
		if info, err := os.Stat(path); err != nil || info.Size() != test.size {
			t.Fatalf("file changed after hitting the limit: %v, %v", info, err)
		}
	}
}

func TestFileToolApprovalBeforePreparationErrors(t *testing.T) {
	k, dir := mockKernel(t, "")
	note := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(note, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, tool string
		input      wire.Object
		answer     Answer
		summary    string
		diff       string
		rule       string
		result     string
	}{
		{
			name: "deny a missing edit", tool: "edit", answer: Deny,
			input:   wire.Object{"path": "missing.txt", "old_string": "old", "new_string": "new"},
			summary: "edit missing.txt", rule: "edit(*)", result: "permission denied: the user denied this call",
		},
		{
			name: "allow a missing edit", tool: "edit", answer: Allow,
			input:   wire.Object{"path": "missing.txt", "old_string": "old", "new_string": "new"},
			summary: "edit missing.txt", rule: "edit(*)", result: "cannot read missing.txt: FileNotFound",
		},
		{
			name: "allow invalid content", tool: "write", answer: Allow,
			input:   wire.Object{"path": "note.txt", "content": 42},
			summary: "write note.txt", diff: "--- a/note.txt\n+++ b/note.txt\n@@ -1 +0,0 @@\n-original\n",
			rule: "edit(*)", result: "content (string) is required",
		},
		{
			name: "deny a write with a file as parent", tool: "write", answer: Deny,
			input:   wire.Object{"path": "note.txt/child", "content": "added\n"},
			summary: "write note.txt/child", diff: "--- /dev/null\n+++ b/note.txt/child\n@@ -0,0 +1 @@\n+added\n",
			rule: "edit(note.txt/**)", result: "permission denied: the user denied this call",
		},
		{
			name: "deny a write without a path", tool: "write", answer: Deny,
			input:   wire.Object{"content": "added\n"},
			summary: "write " + filepath.ToSlash(dir),
			diff:    "--- /dev/null\n+++ b/" + filepath.ToSlash(dir) + "\n@@ -0,0 +1 @@\n+added\n",
			rule:    "edit(" + filepath.ToSlash(filepath.Dir(dir)) + "/**)", result: "permission denied: the user denied this call",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var asks []Ask
			scope := Scope{Session: Session{CWD: dir}, Config: Config{PermissionMode: "ask"}, Approve: func(_ context.Context, ask Ask) Answer {
				asks = append(asks, ask)
				return test.answer
			}}
			result := k.dispatch(t.Context(), scope, wire.Block{Name: test.tool, Input: test.input})
			if len(asks) != 1 || asks[0].ApprovalSummary() != test.summary || asks[0].Diff != test.diff ||
				!slices.Equal(asks[0].Rules, []string{test.rule}) {
				t.Fatalf("approval = %+v, want %s, %q and %s", asks, test.summary, test.diff, test.rule)
			}
			if !result.IsError || result.Content != test.result {
				t.Fatalf("result = %+v, want %q", result, test.result)
			}
		})
	}
	if got, err := os.ReadFile(note); err != nil || string(got) != "original\n" {
		t.Fatalf("note changed after a rejected or invalid call: %q, %v", got, err)
	}
}

func TestFileApprovalPreviewHasItsOwnReadLimit(t *testing.T) {
	k, dir := mockKernel(t, "")
	path := filepath.Join(dir, "limit.txt")
	if err := os.WriteFile(path, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 8<<20); err != nil {
		t.Fatal(err)
	}
	var previews []string
	scope := Scope{Session: Session{CWD: dir}, Config: Config{PermissionMode: "ask"}, Approve: func(_ context.Context, ask Ask) Answer {
		previews = append(previews, ask.Diff)
		return Allow
	}}
	edit := wire.Block{Name: "edit", Input: wire.Object{"path": "limit.txt", "old_string": "original", "new_string": "modified"}}
	result := k.dispatch(t.Context(), scope, edit)
	if result.IsError || result.Change == nil || len(result.Change.Before) != 8<<20 {
		t.Fatalf("edit should succeed with a rewind snapshot: %s", result.Content)
	}
	write := wire.Block{Name: "write", Input: wire.Object{"path": "limit.txt", "content": "updated\n"}}
	result = k.dispatch(t.Context(), scope, write)
	if result.IsError || result.Change == nil || len(result.Change.Before) != 8<<20 || string(result.Change.Before[:9]) != "modified\n" {
		t.Fatalf("write should succeed with a rewind snapshot: %s", result.Content)
	}
	want := []string{"", "--- /dev/null\n+++ b/limit.txt\n@@ -0,0 +1 @@\n+updated\n"}
	if !slices.Equal(previews, want) {
		t.Fatal("expected an empty edit preview and a write preview from /dev/null")
	}
}

func TestFileToolsRespectFileWritePermissions(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"note.txt","content":"replaced"}},{"name":"edit","input":{"path":"note.txt","old_string":"original","new_string":"edited"}}]}
{"text":"done"}
`)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err == nil {
		_ = file.Close()
		t.Skip("the current user can write read-only files")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Update note", Mode: "yolo"})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var denied []string
	for _, event := range events {
		if event.Kind != "tool_result" {
			continue
		}
		value := wire.Parse(string(event.Payload))
		if value["is_error"] != true || value["content"] != "cannot write note.txt: AccessDenied" {
			t.Fatalf("tool did not report the write denial: %v", value)
		}
		denied = append(denied, wire.Str(value["name"]))
	}
	if !slices.Equal(denied, []string{"write", "edit"}) {
		t.Fatalf("denied tools = %v", denied)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
		t.Fatalf("read-only file = %q, %v", data, err)
	}
}

func TestToolBatchRunsIndependentWritesAndOrdersConflicts(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"one.txt","content":"before"}},{"name":"write","input":{"path":"two.txt","content":"independent"}},{"name":"read","input":{"path":"alias.txt"}},{"name":"edit","input":{"path":"./one.txt","old_string":"before","new_string":"after"}},{"name":"read","input":{"path":"one.txt"}}]}
{"text":"done"}
`)
	plugin := filepath.Join(dir, "policy.js")
	writeConfigFixture(t, plugin, `ada.on("before_tool", () => {});`)
	k.PluginPaths = []string{plugin}
	// Both spellings resolve to the same existing file when the batch starts.
	if err := os.WriteFile(filepath.Join(dir, "one.txt"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("one.txt", filepath.Join(dir, "alias.txt")); err != nil {
		t.Skipf("creating a test symlink: %v", err)
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, releaseFirst := make(chan struct{}), make(chan struct{})
	var secondCall string
	emit := func(update Update) {
		if update.Kind == "tool_call" && update.Text == "two.txt" {
			secondCall = update.ToolID
		}
		if update.Kind == "tool_result" && update.ToolID == secondCall {
			close(releaseFirst)
		}
	}
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Update the two files", Mode: "ask", Emit: emit, Approve: func(ctx context.Context, ask Ask) Answer {
		var ready <-chan struct{}
		switch {
		case ask.Tool == "edit":
			return Allow
		case ask.Summary == "one.txt":
			close(first)
			ready = releaseFirst
		case ask.Summary == "two.txt":
			ready = first
		default:
			t.Errorf("unexpected approval: %v", ask)
			return Deny
		}
		select {
		case <-ready:
			return Allow
		case <-ctx.Done():
			t.Error("independent write did not report completion while the first was pending")
			return Deny
		}
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var ordered, reads []string
	for _, event := range events {
		if event.Kind != "tool_result" {
			continue
		}
		value := wire.Parse(string(event.Payload))
		if value["is_error"] == true {
			t.Errorf("tool failed: %v", value)
		}
		name := wire.Str(value["name"])
		ordered = append(ordered, name)
		if name == "read" {
			reads = append(reads, wire.Str(value["content"]))
		}
	}
	if want := []string{"write", "write", "read", "edit", "read"}; !slices.Equal(ordered, want) {
		t.Fatalf("recorded tools = %v, want %v", ordered, want)
	}
	if len(reads) != 2 || !strings.Contains(reads[0], "before") || !strings.Contains(reads[1], "after") {
		t.Fatalf("reads should see the preceding write: %v", reads)
	}
}

func TestToolBatchOrdersNewFilesAndTheirDirectories(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"out/file.txt","content":"created"}},{"name":"read","input":{"path":"out"}}]}
{"text":"done"}`)
	s := Scope{Session: Session{CWD: dir}, Config: k.Config}
	access := func(name, path string) toolAccess {
		return s.fileAccess(wire.Block{Input: wire.Object{"path": path}}, name)
	}
	write := access("write", "out/file.txt")
	for _, path := range []string{".", "out", "out/file.txt"} {
		if read := access("read", path); !write.conflicts(read) || !read.conflicts(write) {
			t.Errorf("missing conflict with %q", path)
		}
	}
	if write.conflicts(access("read", "out/file")) || write.conflicts(access("write", "out/file.txt.bak")) {
		t.Error("independent sibling names conflict")
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if !write.conflicts(access("read", "OUT/File.txt")) {
			t.Error("case variants of a new file can race")
		}
	}
	if runtime.GOOS == "darwin" && !access("write", "café").conflicts(access("read", "cafe\u0301")) {
		t.Error("canonically equivalent names can race")
	}
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Create and list", Mode: "ask", Approve: func(context.Context, Ask) Answer {
		time.Sleep(50 * time.Millisecond)
		return Allow
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatal(result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "tool_result" {
			value := wire.Parse(string(event.Payload))
			if value["name"] == "read" {
				if listing := wire.Str(value["content"]); value["is_error"] == true || !strings.Contains(listing, "file.txt") || strings.Contains(listing, ".ada-") {
					t.Errorf("unexpected directory listing %q", listing)
				}
				return
			}
		}
	}
	t.Error("directory listing did not contain the new file")
}

func TestToolBatchReadsAfterForegroundShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell command")
	}
	k, dir := mockKernel(t, `{"tools":[{"name":"bash","input":{"command":"sleep 0.1 && echo updated > note.txt"}},{"name":"read","input":{"path":"note.txt"}},{"name":"grep","input":{"path":".","pattern":"^updated$"}}]}
{"text":"Done."}`)
	writeConfigFixture(t, filepath.Join(dir, "note.txt"), "original")
	_, requests := runProfile(t, k, dir, "coding")
	messages := wire.Arr(requests[1]["messages"])
	results := wire.Arr(wire.Obj(messages[len(messages)-1])["content"])
	if len(results) != 3 || !strings.Contains(wire.Str(wire.Obj(results[1])["content"]), "updated") ||
		!strings.Contains(wire.Str(wire.Obj(results[2])["content"]), "note.txt") {
		t.Fatalf("file tools missed the shell write: %v", results)
	}
	shell := k.accessOf(Scope{}, wire.Block{Name: "bash"})
	if shell.conflicts(shell) {
		t.Error("independent shell commands must still run in parallel")
	}
}

func TestToolBatchOrdersShellIDsFilledByHooks(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"bash_output","input":{}},{"name":"bash_output","input":{"id":"sh_1"}}]}
{"text":"done"}`)
	plugin := filepath.Join(dir, "shell-id.js")
	writeConfigFixture(t, plugin, `ada.on("before_tool", async ({name, input}) => {
  if (name === "bash_output" && !input.id) {
    await new Promise(resolve => setTimeout(resolve, 60));
    return {input: {id: "sh_1"}};
  }
});`)
	k.PluginPaths = []string{plugin}
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	job := &shellJob{owner: session.ID, status: "exited", done: make(chan struct{}), cancel: func() {}}
	job.buf.Write([]byte("first poll\n"))
	close(job.done)
	k.jobs["sh_1"] = job
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read output twice", Mode: "yolo"}); err != nil || result.Stop != "end_turn" {
		t.Fatal(result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var results []string
	for _, e := range events {
		if e.Kind == "tool_result" {
			results = append(results, wire.Str(wire.ParseExact(e.Payload)["content"]))
		}
	}
	if len(results) != 2 || !strings.Contains(results[0], "first poll") || !strings.Contains(results[1], "[no new output]") {
		t.Fatalf("unexpected poll order: %q", results)
	}
}

func TestToolBatchUsesThePathsRewrittenByHooks(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"one.txt","content":"first"}},{"name":"edit","input":{"path":"two.txt","old_string":"first","new_string":"second"}}]}
{"text":"done"}
`)
	plugin := filepath.Join(dir, "rewrite.js")
	writeConfigFixture(t, plugin, `ada.on("before_tool", async ({input}) => {
  if (input.path === "one.txt") await new Promise(resolve => setTimeout(resolve, 60));
  return {input: {...input, path: "shared.txt"}};
});`)
	k.PluginPaths = []string{plugin}
	writeConfigFixture(t, filepath.Join(dir, "shared.txt"), "original")

	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var edits []string
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Update the shared file", Mode: "ask", Approve: func(_ context.Context, ask Ask) Answer {
		if ask.Tool == "edit" {
			edits = append(edits, ask.Diff)
		}
		return Allow
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	if len(edits) != 1 || !strings.Contains(edits[0], "-first") || !strings.Contains(edits[0], "+second") {
		t.Fatalf("edit approval must show the result of the earlier write, got %q", edits)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "shared.txt")); err != nil || string(data) != "second" {
		t.Fatalf("shared file = %q, %v", data, err)
	}
}

func TestPluginFileAccessOrdersNestedCalls(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"inspect_file","input":{"path":"shared.txt"}},{"name":"write","input":{"path":"shared.txt","content":"second"}},{"name":"inspect_file","input":{"path":"shared.txt"}}]}
{"text":"done"}
`)
	plugin := filepath.Join(dir, "inspect.js")
	writeConfigFixture(t, plugin, `
ada.registerTool({name:"inspect_file", access:{files:"read"}}, async ({path}, {session_id}) => {
  await new Promise(resolve => setTimeout(resolve, 50));
  return ada.tools.call("read", {path}, {session_id});
});
`)
	k.PluginPaths = []string{plugin}
	writeConfigFixture(t, filepath.Join(dir, "shared.txt"), "first")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read and update", Mode: "yolo"}); err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var reads []string
	for _, event := range events {
		if event.Kind == "tool_result" {
			value := wire.Parse(string(event.Payload))
			if value["name"] == "inspect_file" {
				reads = append(reads, wire.Str(value["content"]))
			}
		}
	}
	if len(reads) != 2 || !strings.Contains(reads[0], "first") || !strings.Contains(reads[1], "second") {
		t.Fatalf("plugin reads = %q", reads)
	}
}

func TestPluginToolCanReleaseAWaitingWriteInTheSameBatch(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"shared.txt","content":"updated"}},{"name":"release_write","input":{}},{"name":"read","input":{"path":"shared.txt"}}]}
{"text":"done"}
`)
	plugin := filepath.Join(dir, "release.js")
	writeConfigFixture(t, plugin, `
let released = false;
let release;
ada.on("before_tool", ({name}) => {
  if (name !== "write" || released) return;
  return new Promise(done => {
    const timeout = setTimeout(() => done({deny: "the plugin tool did not run"}), 750);
    release = () => { clearTimeout(timeout); done({}); };
  });
});
ada.registerTool({name: "release_write"}, () => {
  released = true;
  release?.();
  return "released";
});
`)
	k.PluginPaths = []string{plugin}
	writeConfigFixture(t, filepath.Join(dir, "shared.txt"), "original")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Update the shared file", Mode: "yolo"})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for _, event := range events {
		if event.Kind != "tool_result" {
			continue
		}
		value := wire.Parse(string(event.Payload))
		name := wire.Str(value["name"])
		tools = append(tools, name)
		if value["is_error"] == true || name == "read" && !strings.Contains(wire.Str(value["content"]), "updated") {
			t.Errorf("unexpected tool result: %v", value)
		}
	}
	if want := []string{"write", "release_write", "read"}; !slices.Equal(tools, want) {
		t.Fatalf("recorded tool order = %v, want %v", tools, want)
	}
}

func TestCancelledToolBatchRecordsCompletedWrite(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"write","input":{"path":"note.txt","content":"first"}},{"name":"edit","input":{"path":"note.txt","old_string":"first","new_string":"second"}},{"name":"read","input":{"path":"note.txt"}}]}
`)
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Update note", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_call" && u.ToolName == "edit" {
			k.Cancel(session.ID)
		}
	}})
	if err != nil || result.Stop != "cancelled" {
		t.Fatalf("turn: %v, %v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "note.txt"))
	if err != nil || string(data) != "first" {
		t.Fatalf("file = %q, %v", data, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []bool
	for _, event := range events {
		if event.Kind == "tool_result" {
			statuses = append(statuses, wire.Parse(string(event.Payload))["is_error"] == true)
		}
	}
	if !slices.Equal(statuses, []bool{false, true, true}) {
		t.Fatalf("recorded errors = %v", statuses)
	}
	if r, err := k.Rewind(session.ID, events[0].ID, true, false); err != nil || len(r.Restored) != 1 {
		t.Fatalf("rewind did not restore the recorded write: %v, %v", r, err)
	}
}
