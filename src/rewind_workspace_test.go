package ada

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestRewindRetryHint(t *testing.T) {
	result := RewindResult{previousHead: "prev_123", Head: "next-456", Conflicts: []string{"note"}}
	if hint := result.RetryHint("ada rewind"); !strings.Contains(hint, "ada rewind prev_123 --no-files") || !strings.Contains(hint, "ada rewind next-456 --force") {
		t.Fatalf("missing recovery steps: %s", hint)
	}
	for _, id := range []string{"", "abc", "--help", "e_1;echo", "e_1\nmore", "$(pwd)"} {
		for _, head := range []*string{&result.previousHead, &result.Head} {
			old := *head
			*head = id
			if hint := result.RetryHint("ada rewind"); hint != "" {
				t.Errorf("suggested an unusable command for %q: %s", id, hint)
			}
			*head = old
		}
	}
}

func TestSessionExclusiveBeforeTurnStart(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Ready."}`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(dir, filepath.Join(dir, "session.db"), k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	k.AttachSession(s.ID)
	other.AttachSession(s.ID)
	checked := false
	_, err = k.Prompt(ctx, s.ID, Prompt{Text: "First", OnTask: func(phase string) {
		if phase != "running" || checked {
			return
		}
		checked = true
		// Neither the user event nor the running activity row has been written yet.
		other.Store.pruneActivity()
		if _, err := other.Rewind(s.ID, "", false, false); !errors.Is(err, ErrBusy) {
			t.Errorf("concurrent rewind: %v", err)
		}
		if _, err := other.Prompt(ctx, s.ID, Prompt{Text: "Concurrent"}); !errors.Is(err, ErrBusy) {
			t.Errorf("concurrent prompt: %v", err)
			return
		}
		// ACP can wait on local activity, but retrying a remote lock would spin.
		var out bytes.Buffer
		r := &rpc{k: other, out: json.NewEncoder(&out), protocol: 2}
		session := &rpcSession{ctx: ctx, base: other.Config}
		request := rpcPrompt{id: 1, version: 2, input: &Prompt{Text: "Concurrent"}}
		if !r.startPrompt(s.ID, session, &request) || wire.Int(wire.Obj(wire.Parse(out.String())["error"])["code"]) != -32602 {
			t.Errorf("ACP should reject the busy session without retrying: %s", out.String())
		}
	}})
	if err != nil || !checked {
		t.Fatal(checked, err)
	}
	if _, err := other.Prompt(ctx, s.ID, Prompt{Text: "Second"}); err != nil {
		t.Fatalf("prompt after the other client became idle: %v", err)
	}
	branch, err := k.Store.Events(s.ID, true)
	if err != nil || len(branch) != 4 || transcript(branch[0]) != "First" || transcript(branch[2]) != "Second" {
		t.Fatalf("unexpected branch after two prompts: %d events, %v", len(branch), err)
	}
}

func TestRewindDuringTurnInAnotherKernel(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"note","content":"first"}}
{"text":"Created."}
{"text":"Second reply."}`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(ctx, s.ID, Prompt{Text: "Create note", Mode: "yolo"}); err != nil {
		t.Fatal(err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil || len(events) < 2 {
		t.Fatal(events, err)
	}
	other, err := Open(dir, filepath.Join(dir, "session.db"), k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	file := filepath.Join(dir, "note")
	var prompt string
	_, err = k.Prompt(ctx, s.ID, Prompt{Text: "Second prompt", Emit: func(u Update) {
		if u.Kind != "turn_start" {
			return
		}
		prompt = u.Text
		if _, err := other.Store.Append(ctx, s.ID, "plugin_reload", wire.Object{}, 0, 0, false); !errors.Is(err, ErrBusy) {
			t.Errorf("plugin event during a running turn: %v", err)
		}
		if err := other.Store.MoveHead(s.ID, events[0].ID); !errors.Is(err, ErrBusy) {
			t.Errorf("moving the head during a running turn: %v", err)
		}
		if _, err := other.Rewind(s.ID, events[0].ID, true, true); !errors.Is(err, ErrBusy) {
			t.Errorf("forced rewind during a running turn: %v", err)
		}
		k.waitingForPermission(s.ID, 1)
		defer k.waitingForPermission(s.ID, -1)
		if _, err := other.Rewind(s.ID, events[0].ID, false, false); !errors.Is(err, ErrBusy) {
			t.Errorf("conversation rewind during approval: %v", err)
		}
	}})
	if err != nil || prompt == "" {
		t.Fatal(prompt, err)
	}
	branch, err := other.Store.Events(s.ID, true)
	if err != nil || len(branch) != len(events)+2 || branch[len(branch)-1].Parent != prompt {
		t.Fatalf("lost the prompt for the second reply: %+v, %v", branch, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "first" {
		t.Fatalf("note changed during a running turn: %q, %v", data, err)
	}
	if r, err := other.Rewind(s.ID, events[0].ID, true, false); err != nil || !slices.Equal(r.Restored, []string{file}) {
		t.Fatalf("rewind after the turn finished: %+v, %v", r, err)
	}
}

func TestRewindDuringDirectChildTurn(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Create the note"}}
{"agent":"general","tool":"write","input":{"path":"note","content":"child"}}
{"agent":"general","text":"Created."}
{"text":"Done."}
{"text":"Follow-up."}`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(ctx, s.ID, Prompt{Mode: "yolo", Text: "Delegate"}); err != nil {
		t.Fatal(err)
	}
	children, err := k.Store.Children(s.ID)
	if err != nil || len(children) != 1 {
		t.Fatal(children, err)
	}
	parent, err := k.Store.Events(s.ID, true)
	if err != nil || len(parent) < 2 {
		t.Fatal(parent, err)
	}
	other, err := Open(dir, filepath.Join(dir, "session.db"), k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	checked := false
	_, err = k.Prompt(ctx, children[0].ID, Prompt{Text: "Continue directly", OnTask: func(phase string) {
		if phase != "running" || checked {
			return
		}
		checked = true
		for _, host := range []*Kernel{other, k} {
			if _, err := host.Rewind(s.ID, parent[0].ID, true, true); !errors.Is(err, ErrBusy) {
				t.Errorf("parent rewind during child turn: %v", err)
			}
		}
		if err := other.Store.Fork(children[0].ID, parent[0].ID); !errors.Is(err, ErrBusy) {
			t.Errorf("replacing child head during its turn: %v", err)
		}
	}})
	if err != nil || !checked {
		t.Fatal(checked, err)
	}
	file := filepath.Join(dir, "note")
	if data, err := os.ReadFile(file); err != nil || string(data) != "child" {
		t.Fatalf("child file changed while busy: %q, %v", data, err)
	}
	if r, err := other.Rewind(s.ID, parent[0].ID, true, false); err != nil || !slices.Equal(r.Restored, []string{file}) {
		t.Fatalf("after child turn: %+v, %v", r, err)
	}
}

func TestRewindExistingFileWithoutWritableTemporaryDirectory(t *testing.T) {
	k, cwd := mockKernel(t, "")
	parent := filepath.Join(cwd, "notes")
	file := filepath.Join(parent, "draft.txt")
	writeConfigFixture(t, file, "updated contents")
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0755); err != nil {
			t.Error(err)
		}
	})
	probe := filepath.Join(parent, "probe")
	if err := os.WriteFile(probe, nil, 0600); err == nil {
		t.Skip("process can create files in a read-only directory")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, filepath.Join(cwd, "unavailable"))
	}

	const sid, start, edit = "s_archive", "e_start", "e_edit"
	change := Change{Path: file, Existed: true, Before: []byte("old"), After: []byte("updated contents")}
	blobs := map[string]string{}
	archive := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: cwd, Head: edit},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the draft"}`)},
			{ID: edit, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": snapshotFixture(t, cwd, blobs, change)}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), archive); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		head, want string
		force      bool
	}{
		{start, "old", false},
		{edit, "updated contents", true},
	} {
		if step.force {
			if err := os.WriteFile(file, []byte("manual edit"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		result, err := k.Rewind(sid, step.head, true, step.force)
		if err != nil || !slices.Equal(result.Restored, []string{file}) || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.want {
			t.Fatalf("file after rewind to %s = %q, want %q: %v", step.head, data, step.want, err)
		}
	}
}

func TestRewindWithUnavailableWorkspaceRestoresAccessibleFiles(t *testing.T) {
	k, dir := mockKernel(t, "")
	project := filepath.Join(dir, "project")
	alias := filepath.Join(dir, "workspace-link")
	shared := filepath.Join(dir, "approved")
	localFile := filepath.Join(project, "note.txt")
	sharedFile := filepath.Join(shared, "note.txt")
	writeConfigFixture(t, localFile, "updated")
	writeConfigFixture(t, sharedFile, "updated")
	createTestSymlink(t, project, alias)
	k.Config.WriteRoots = append(k.Config.WriteRoots, shared)
	const sid, initial, edited = "s_workspace", "e_initial", "e_edited"
	changes := []Change{
		{Path: localFile, Rel: new("note.txt"), Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: sharedFile, Existed: true, Before: []byte("original"), After: []byte("updated")},
	}
	blobs := map[string]string{}
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: alias, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit both notes."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": snapshotFixture(t, alias, blobs, changes...)}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "unavailable")
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, initial, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{sharedFile}) ||
		!slices.Equal(result.Conflicts, []string{filepath.Join(alias, "note.txt")}) || len(result.Failed) != 0 {
		t.Fatalf("rewind compared against a missing file: %+v, %v", result, err)
	}
	if err := k.Store.MoveHead(sid, edited); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, sharedFile, "updated")
	result, err = k.Rewind(sid, initial, true, true)
	if err != nil || !slices.Equal(result.Restored, []string{sharedFile}) ||
		!slices.Equal(result.Failed, []string{filepath.Join(alias, "note.txt")}) || len(result.Conflicts) != 0 {
		t.Fatalf("rewind with an unavailable workspace: %+v, %v", result, err)
	}
	if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
		t.Fatalf("session head after rewind: %q, %v", session.Head, err)
	}
	for path, expected := range map[string]string{sharedFile: "original", filepath.Join(moved, "note.txt"): "updated"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != expected {
			t.Errorf("content after rewind for %s = %q, want %q: %v", path, data, expected, err)
		}
	}
	if err := os.Rename(moved, project); err != nil {
		t.Fatal(err)
	}
	result, err = k.Rewind(sid, edited, true, true)
	if err != nil || !slices.Equal(result.Restored, []string{localFile, sharedFile}) || len(result.Failed)+len(result.Conflicts) != 0 {
		t.Fatalf("redo after the workspace returned: %+v, %v", result, err)
	}
}

func TestRewindWithUnavailableWorkspaceParent(t *testing.T) {
	t.Run("regular file", func(t *testing.T) { checkRewindWithUnavailableWorkspaceParent(t, false) })
	t.Run("symlink loop", func(t *testing.T) { checkRewindWithUnavailableWorkspaceParent(t, true) })
}

func TestRewindWithDanglingDataDirectory(t *testing.T) {
	k, dir := mockKernel(t, "")
	alias := filepath.Join(dir, "data-link")
	target := filepath.Join(dir, "data-volume")
	createTestSymlink(t, filepath.Base(target), alias)
	t.Setenv("XDG_DATA_HOME", alias)
	note := filepath.Join(dir, "note.txt")
	privateFile := filepath.Join(target, "ada", "state.json")
	writeConfigFixture(t, note, "updated")

	const sid, initial, edited = "s_data_link", "e_initial", "e_edited"
	changes := []Change{
		{Path: note, Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: privateFile, Existed: true, Deleted: true, Before: []byte("stored state")},
	}
	blobs := map[string]string{}
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: dir, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": snapshotFixture(t, dir, blobs, changes...)}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, initial, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{note}) ||
		len(result.Failed) != 1 || filepath.Clean(result.Failed[0]) != privateFile || len(result.Conflicts) != 0 {
		t.Fatalf("rewind with a dangling data link: %+v, %v", result, err)
	}
	if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
		t.Fatalf("session head after rewind: %q, %v", session.Head, err)
	}
	if data, err := os.ReadFile(note); err != nil || string(data) != "original" {
		t.Errorf("restored file = %q, %v", data, err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("rewind should leave the protected data target absent, stat error = %v", err)
	}

	t.Run("branch without snapshots", func(t *testing.T) {
		loop := filepath.Join(dir, "data-loop")
		createTestSymlink(t, filepath.Base(loop), loop)
		t.Setenv("XDG_DATA_HOME", loop)
		if _, err := k.Store.Append(t.Context(), sid, "user", wire.Object{"text": "Another prompt"}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if result, err := k.Rewind(sid, initial, true, false); err != nil || len(result.Restored)+len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind with no file snapshots: %+v, %v", result, err)
		}
		if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
			t.Fatalf("session head after rewind: %q, %v", session.Head, err)
		}
	})
}

func TestRewindWithBlockedDataDirectory(t *testing.T) {
	for _, test := range []struct {
		name  string
		block func(t *testing.T, path string)
	}{
		{"regular file", func(t *testing.T, path string) { writeConfigFixture(t, path, "keep this file") }},
		{"symlink loop", func(t *testing.T, path string) { createTestSymlink(t, filepath.Base(path), path) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, "")
			blocked := filepath.Join(dir, "blocked-data")
			test.block(t, blocked)
			t.Setenv("XDG_DATA_HOME", blocked)
			note := filepath.Join(dir, "note.txt")
			private := filepath.Join(blocked, "ada", "state.json")
			writeConfigFixture(t, note, "updated")
			const sid, initial, edited = "s_blocked_data", "e_initial", "e_edited"
			changes := []Change{
				{Path: note, Existed: true, Before: []byte("original"), After: []byte("updated")},
				{Path: private, Existed: true, Deleted: true, Before: []byte("private state")},
			}
			blobs := map[string]string{}
			cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
				Session: Session{ID: sid, CWD: dir, Head: edited},
				Events: []Event{
					{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note."}`)},
					{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": snapshotFixture(t, dir, blobs, changes...)}))},
				},
			}}
			if _, err := k.Store.Import(t.Context(), cp); err != nil {
				t.Fatal(err)
			}
			result, err := k.Rewind(sid, initial, true, true)
			if err != nil || !slices.Equal(result.Restored, []string{note}) ||
				len(result.Failed) != 1 || filepath.Clean(result.Failed[0]) != private || len(result.Conflicts) != 0 {
				t.Fatalf("rewind with blocked data: %+v, %v", result, err)
			}
			if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
				t.Fatalf("session head after rewind: %q, %v", session.Head, err)
			}
			if data, err := os.ReadFile(note); err != nil || string(data) != "original" {
				t.Errorf("restored file = %q, %v", data, err)
			}
		})
	}
}

func checkRewindWithUnavailableWorkspaceParent(t *testing.T, symlinkLoop bool) {
	t.Helper()
	k, dir := mockKernel(t, "")
	blocked := filepath.Join(dir, "mount")
	workspace := filepath.Join(blocked, "checkout")
	original := filepath.Join(dir, "original", "note.txt")
	shared := filepath.Join(dir, "approved", "note.txt")
	if symlinkLoop {
		createTestSymlink(t, blocked, blocked)
	} else {
		writeConfigFixture(t, blocked, "replacement file")
	}
	writeConfigFixture(t, original, "edited in original workspace")
	writeConfigFixture(t, shared, "updated")
	k.Config.WriteRoots = append(k.Config.WriteRoots, filepath.Dir(shared))
	const sid, initial, edited = "s_blocked_workspace", "e_initial", "e_edited"
	changes := []Change{
		{Path: original, Rel: new("note.txt"), Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: shared, Existed: true, Before: []byte("original"), After: []byte("updated")},
	}
	blobs := map[string]string{}
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: workspace, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit both notes."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": snapshotFixture(t, workspace, blobs, changes...)}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		writeConfigFixture(t, shared, "updated")
		if err := k.Store.MoveHead(sid, edited); err != nil {
			t.Fatal(err)
		}
		result, err := k.Rewind(sid, initial, true, force)
		failed, conflicts := []string{filepath.Join(workspace, "note.txt")}, []string(nil)
		if runtime.GOOS == "windows" && !symlinkLoop && !force {
			// Ada treats a descendant of a regular file as missing on Windows.
			failed, conflicts = nil, failed
		}
		if err != nil || !slices.Equal(result.Restored, []string{shared}) ||
			!slices.Equal(result.Failed, failed) || !slices.Equal(result.Conflicts, conflicts) {
			t.Fatalf("rewind with force=%t: %+v, %v", force, result, err)
		}
		if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
			t.Fatalf("session head after rewind: %q, %v", session.Head, err)
		}
		expectedContents := map[string]string{original: "edited in original workspace", shared: "original"}
		if symlinkLoop {
			if target, err := os.Readlink(blocked); err != nil || target != blocked {
				t.Errorf("workspace link = %q, want %q: %v", target, blocked, err)
			}
		} else {
			expectedContents[blocked] = "replacement file"
		}
		for path, want := range expectedContents {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Errorf("content of %s = %q, want %q: %v", path, data, want, err)
			}
		}
	}
}

func TestRewindDoesNotRedirectSnapshotsAfterWorkspaceAliasChanges(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"notes.txt","content":"updated"}}
{"text":"Saved."}
`, func(c *Config) { c.Titles = false })
	project := filepath.Join(dir, "project")
	replacement := filepath.Join(dir, "replacement")
	alias := filepath.Join(dir, "workspace-link")
	file := filepath.Join(project, "notes.txt")
	otherFile := filepath.Join(replacement, "notes.txt")
	writeConfigFixture(t, file, "original")
	writeConfigFixture(t, otherFile, "updated")
	createTestSymlink(t, project, alias)
	session, err := k.Store.NewSession(alias)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Update the notes.", Mode: "yolo"})
	if err != nil || result.Text != "Saved." {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	user := slices.IndexFunc(events, func(e Event) bool { return e.Kind == "user" })
	if user < 0 {
		t.Fatal("the prompt was not saved")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, replacement, alias)
	rewound, err := k.Rewind(session.ID, events[user].ID, true, true)
	if err != nil || !slices.Equal(rewound.Failed, []string{file}) || len(rewound.Restored) != 0 {
		t.Fatalf("rewind after repointing the alias = %+v, %v", rewound, err)
	}
	for _, path := range []string{file, otherFile} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "updated" {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
	}
}

func TestRewindReportsTheRecordedDirectoryAlias(t *testing.T) {
	k, cwd := mockKernel(t, "")
	project, alias := filepath.Join(cwd, "project"), filepath.Join(cwd, "link")
	file := filepath.Join(project, "note.txt")
	label := filepath.Join(alias, "note.txt")
	writeConfigFixture(t, file, "edited")
	createTestSymlink(t, project, alias)

	blobs := map[string]string{}
	snapshot := func(text string) *string {
		hash := snapshotHash([]byte(text))
		blobs[hash] = base64.StdEncoding.EncodeToString([]byte(text))
		return &hash
	}
	const start, edited, alternate = "e_alias_start", "e_alias_edited", "e_alias_alternate"
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: "s_directory_alias", CWD: cwd, Head: edited},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the linked note."}`)},
			{ID: edited, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": []checkpointChange{{Path: label, Rel: filepath.Join("link", "note.txt"), Before: snapshot("original"), After: snapshot("edited")}},
			}))},
			{ID: alternate, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": []checkpointChange{{Path: file, Rel: filepath.Join("project", "note.txt"), Before: snapshot("original"), After: snapshot("alternate")}},
			}))},
		},
	}}
	sid, err := k.Store.ImportAt(t.Context(), cp, cwd)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, start, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{label}) {
		t.Errorf("restored files = %v, want %s (%v)", result.Restored, label, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("resolved file = %q, want original (%v)", data, err)
	}
	if result, err := k.Rewind(sid, alternate, true, false); err != nil || !slices.Equal(result.Restored, []string{file}) {
		t.Fatalf("restored other branch = %+v, %v", result, err)
	}
	if result, err := k.Rewind(sid, edited, true, false); err != nil || !slices.Equal(result.Restored, []string{file, label}) {
		t.Errorf("switched between branches using distinct paths = %+v, %v", result, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "edited" {
		t.Fatalf("resolved file after switching branches = %q, want edited (%v)", data, err)
	}
	if result, err := k.Rewind(sid, start, true, false); err != nil || !slices.Equal(result.Restored, []string{label}) {
		t.Fatalf("restored branch origin = %+v, %v", result, err)
	}
	writeConfigFixture(t, file, "manual change")
	result, err = k.Rewind(sid, edited, true, false)
	if err != nil || !slices.Equal(result.Conflicts, []string{label}) {
		t.Errorf("conflicting files = %v, want %s (%v)", result.Conflicts, label, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "manual change" {
		t.Fatalf("resolved file = %q, want manual change (%v)", data, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	result, err = k.Rewind(sid, start, true, true)
	if err != nil || !slices.Equal(result.Failed, []string{label}) {
		t.Errorf("failed files = %v, want %s (%v)", result.Failed, label, err)
	}
}

func TestRewindImportedCheckpointThroughWorkspaceAlias(t *testing.T) {
	k, dir := mockKernel(t, "")
	ctx := t.Context()
	project := filepath.Join(dir, "project")
	alias := filepath.Join(dir, "workspace-link")
	if err := os.Mkdir(project, 0755); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, project, alias)
	file := filepath.Join(project, "notes.txt")
	if err := os.WriteFile(file, []byte("child edit"), 0644); err != nil {
		t.Fatal(err)
	}
	const sid, child = "s_alias_root", "s_alias_child"
	const start, modified, alternate, childEdit = "e_alias_base", "e_alias_main", "e_alias_alt", "e_alias_child"
	event := func(id, parent, kind string, payload wire.Object) Event {
		return Event{ID: id, Parent: parent, Kind: kind, Payload: json.RawMessage(wire.JSON(payload))}
	}
	blobs := map[string]string{}
	change := func(path, after string) []checkpointChange {
		return snapshotFixture(t, alias, blobs, Change{Path: path, Existed: true, Before: []byte("original"), After: []byte(after)})
	}
	cp := Checkpoint{Blobs: blobs,
		Session: CheckpointSession{
			Session: Session{ID: sid, CWD: alias, Head: modified},
			Events: []Event{
				event(start, "", "user", wire.Object{"text": "Before the edit"}),
				event(modified, start, "tool_result", wire.Object{"child": child}),
				event(alternate, start, "tool_result", wire.Object{"files": change(file, "other branch")}),
			},
		},
		Children: []CheckpointSession{{
			Session: Session{ID: child, ParentSession: sid, CWD: alias, Head: childEdit},
			Events:  []Event{event(childEdit, "", "tool_result", wire.Object{"files": change(filepath.Join(alias, "notes.txt"), "child edit")})},
		}},
	}
	doc, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	var portable Checkpoint
	if err := json.Unmarshal(doc, &portable); err != nil {
		t.Fatal(err)
	}
	if id, err := k.Store.Import(ctx, portable); err != nil || id != sid {
		t.Fatalf("imported %q: %v", id, err)
	}
	for _, step := range []struct{ target, want string }{
		{start, "original"}, {alternate, "other branch"}, {modified, "child edit"}, {alternate, "other branch"},
	} {
		result, err := k.Rewind(sid, step.target, true, false)
		if err != nil || len(result.Restored) != 1 || result.Restored[0] != file || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s: %+v: %v", step.target, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.want {
			t.Fatalf("rewind to %s: got %q, want %q: %v", step.target, data, step.want, err)
		}
	}
	saved := filepath.Join(project, "saved.txt")
	if err := os.Rename(file, saved); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, saved, file)
	result, err := k.Rewind(sid, start, true, true)
	if err != nil || len(result.Restored) != 0 || len(result.Failed) != 1 {
		t.Fatalf("rewind with a linked file: %+v: %v", result, err)
	}
	if info, err := os.Lstat(file); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the file link was changed: %v", err)
	}
	if data, err := os.ReadFile(saved); err != nil || string(data) != "other branch" {
		t.Fatalf("the linked file was changed: %q: %v", data, err)
	}
}
