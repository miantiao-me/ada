package ada

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestRewindRepeatedCallsToSameChild(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Create note"}}
{"agent":"general","tool":"write","input":{"path":"note","content":"one"}}
{"agent":"general","text":"Created."}
{"text":"First reply."}`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	prompt := func(text string) string {
		t.Helper()
		if r, err := k.Prompt(ctx, s.ID, Prompt{Mode: "yolo", Text: text}); err != nil || r.IsError {
			t.Fatal(r, err)
		}
		parent, err := k.Store.Session(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return parent.Head
	}
	first := prompt("Delegate the edit")
	children, err := k.Store.Children(s.ID)
	if err != nil || len(children) != 1 {
		t.Fatal(children, err)
	}
	writeConfigFixture(t, os.Getenv("ADA_MOCK_SCRIPT"), fmt.Sprintf(`{"tool":"agent","input":{"to":%[1]q,"task":"Say hello"}}
{"agent":"general","text":"Hello."}
{"text":"Second reply."}
{"tool":"agent","input":{"to":%[1]q,"task":"Edit note"}}
{"agent":"general","tool":"write","input":{"path":"note","content":"two"}}
{"agent":"general","text":"Edited."}
{"text":"Third reply."}`, children[0].ID))
	if err := k.llm.loadMockScript(); err != nil {
		t.Fatal(err)
	}
	second := prompt("Ask the agent a question")
	third := prompt("Delegate another edit")
	cp, err := k.Store.Checkpoint(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := cp.Session.Events[0].ID
	check := func(t *testing.T, k *Kernel, dir string) {
		t.Helper()
		path := filepath.Join(dir, "note")
		for _, step := range []struct {
			head, content string
			restored      int
		}{
			{second, "one", 1}, {first, "one", 0}, {start, "", 1},
			{first, "one", 1}, {second, "one", 0}, {third, "two", 1},
		} {
			r, err := k.Rewind(s.ID, step.head, true, false)
			if err != nil || len(r.Restored) != step.restored || len(r.Failed)+len(r.Conflicts) != 0 {
				t.Fatalf("rewind to %s: %+v, %v", step.head, r, err)
			}
			data, err := os.ReadFile(path)
			if step.content == "" && !os.IsNotExist(err) || step.content != "" && (err != nil || string(data) != step.content) {
				t.Fatalf("rewind to %s: note = %q, %v, want %q", step.head, data, err, step.content)
			}
		}
	}
	t.Run("saved", func(t *testing.T) { check(t, k, dir) })
	for _, scenario := range []string{"imported", "clock moved backwards"} {
		t.Run(scenario, func(t *testing.T) {
			other, workspace := mockKernel(t, "")
			var copy Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(cp)), &copy); err != nil {
				t.Fatal(err)
			}
			// Import accepts events before their parents, including after a clock change.
			for _, part := range []*CheckpointSession{&copy.Session, &copy.Children[0]} {
				if scenario == "clock moved backwards" {
					for i := range part.Events {
						part.Events[i].Time = int64(len(part.Events) - i)
					}
				}
				slices.Reverse(part.Events)
			}
			if _, err := other.Store.ImportAt(ctx, copy, workspace); err != nil {
				t.Fatal(err)
			}
			writeConfigFixture(t, filepath.Join(workspace, "note"), "two")
			check(t, other, workspace)
		})
	}
	t.Run("opaque IDs and equal timestamps", func(t *testing.T) {
		other, workspace := mockKernel(t, "")
		var copy Checkpoint
		if err := json.Unmarshal([]byte(wire.JSON(cp)), &copy); err != nil {
			t.Fatal(err)
		}
		// Keep the rewind targets, but make the other IDs sort in reverse.
		for _, part := range []*CheckpointSession{&copy.Session, &copy.Children[0]} {
			ids := map[string]string{"": ""}
			for i, e := range part.Events {
				ids[e.ID] = fmt.Sprintf("%s_%03d", part.Session.ID, len(part.Events)-i)
				if e.ID == first || e.ID == second || e.ID == third || e.ID == start {
					ids[e.ID] = e.ID
				}
			}
			part.Session.Head = ids[part.Session.Head]
			if part == &copy.Session {
				copy.Children[0].Session.SpawnEvent = ids[copy.Children[0].Session.SpawnEvent]
			}
			for i := range part.Events {
				e := &part.Events[i]
				e.ID, e.Parent, e.Time = ids[e.ID], ids[e.Parent], 1
			}
			slices.Reverse(part.Events)
		}
		if _, err := other.Store.ImportAt(ctx, copy, workspace); err != nil {
			t.Fatal(err)
		}
		writeConfigFixture(t, filepath.Join(workspace, "note"), "two")
		check(t, other, workspace)
	})
}

func TestRewindChildHooksAndDirectTurnsAcrossBranches(t *testing.T) {
	k, dir := mockKernel(t, checkpointDelegate, func(c *Config) { c.Titles = false })
	plugin := filepath.Join(dir, "lifecycle.js")
	writeConfigFixture(t, plugin, `let starts = 0
ada.on("agent_start", async ({session_id}) => {
  if (++starts === 2) await ada.tools.call("write", {path: "second", content: "second"}, {session_id})
})
ada.on("agent_end", async ({session_id}) => {
  if (starts === 1) await ada.tools.call("write", {path: "first", content: "first"}, {session_id})
})`)
	k.PluginPaths = []string{plugin}
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := checkpointPrompt(t, k, parent.ID, "Ask a child")
	child := checkpointOnlyChild(t, k, parent.ID)
	writeConfigFixture(t, os.Getenv("ADA_MOCK_SCRIPT"), fmt.Sprintf(`{"tool":"agent","input":{"to":%q,"task":"Say bye"}}
{"agent":"general","text":"Bye"}
{"text":"Done"}
{"tool":"write","input":{"path":"before","content":"before"}}
{"text":"Edited before rewind"}
{"tool":"write","input":{"path":"after","content":"after"}}
{"text":"Edited after rewind"}`, child))
	if err := k.llm.loadMockScript(); err != nil {
		t.Fatal(err)
	}
	second := checkpointPrompt(t, k, parent.ID, "Ask again")
	checkpointPrompt(t, k, child, "Make a direct edit")
	check := func(dir string, names ...string) {
		t.Helper()
		for _, name := range []string{"first", "second", "before", "after"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			present := slices.Contains(names, name)
			if present && (err != nil || string(data) != name) || !present && !os.IsNotExist(err) {
				t.Errorf("%s = %q, %v, want present = %t", name, data, err, present)
			}
		}
	}
	rewind := func(k *Kernel, head string) {
		t.Helper()
		r, err := k.Rewind(parent.ID, head, true, false)
		if err != nil || len(r.Conflicts)+len(r.Failed) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", head, r, err)
		}
	}
	check(dir, "first", "second", "before")
	rewind(k, first)
	check(dir, "first")
	checkpointPrompt(t, k, child, "Make another direct edit")
	check(dir, "first", "after")
	// The active branch at the time of each direct edit must survive a round trip.
	cp := checkpointRoundTrip(t, k.Store, parent.ID)
	other, workspace := mockKernel(t, "")
	if _, err := other.Store.ImportAt(t.Context(), cp, workspace); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "after"} {
		writeConfigFixture(t, filepath.Join(workspace, name), name)
	}
	rewind(other, cp.Session.Events[0].ID)
	check(workspace)
	rewind(other, first)
	check(workspace, "first", "after")
	rewind(other, second)
	check(workspace, "first", "second", "before", "after")
}

func TestCheckpointRewindsAdaChildChangesAtTheToolResult(t *testing.T) {
	const sid, child = "s_parent", "s_child"
	const start, result, end, childStart, write = "e_parent_start", "e_parent_result", "e_parent_end", "e_child_start", "e_child_write"
	const original, edited = "original", "edited"
	const childLink = `{"name":"agent","child":"s_child"}`
	before, after := snapshotHash([]byte(original)), snapshotHash([]byte(edited))
	for _, tc := range []struct {
		name, childHead, lastKind string
		toolPayload, lastPayload  string
	}{
		{"child moved without files", childStart, "assistant", childLink, `{"content":[{"type":"text","text":"Done."}]}`},
		{"background report", write, "agent_report", childLink, `{"agent_id":"s_child","agent":"general","report":"Edited."}`},
		{"child edits across two reports", write, "agent_report",
			`{"name":"agent","child":"s_child","child_range":{"start":"","head":"e_child_start"}}`,
			`{"agent_id":"s_child","agent":"general","report":"Edited.","child_range":{"start":"e_child_start","head":"e_child_write"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, cwd := mockKernel(t, "")
			var document checkpointWire
			document.Format, document.Version = checkpointFormat, checkpointVersion
			document.Session.Session = Session{ID: sid, CWD: "/old", Head: end}
			document.Events = []Event{
				{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the file."}`)},
				{ID: result, Parent: start, Kind: "tool_result", Payload: json.RawMessage(tc.toolPayload)},
				{ID: end, Parent: result, Kind: tc.lastKind, Payload: json.RawMessage(tc.lastPayload)},
			}
			var dependent checkpointWireSession
			dependent.Session.Session = Session{ID: child, CWD: "/old", Head: tc.childHead, ParentSession: sid}
			dependent.Events = []Event{
				{ID: childStart, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the file."}`)},
				{ID: write, Parent: childStart, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
					"files": []checkpointChange{{Path: "/old/note.txt", Rel: "note.txt", Before: &before, After: &after}},
				}))},
			}
			document.Children = []checkpointWireSession{dependent}
			document.Blobs = map[string]string{
				before: base64.StdEncoding.EncodeToString([]byte(original)),
				after:  base64.StdEncoding.EncodeToString([]byte(edited)),
			}
			var cp Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(document)), &cp); err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.ImportAt(t.Context(), cp, cwd); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(cwd, "note.txt")
			if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				head, content string
				restored      int
			}{{result, edited, 0}, {start, original, 1}, {end, edited, 1}} {
				r, err := k.Rewind(sid, step.head, true, false)
				if err != nil || r.Head != step.head || len(r.Restored) != step.restored || len(r.Conflicts)+len(r.Failed) != 0 {
					t.Fatalf("rewind to %s: %+v, %v", step.head, r, err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != step.content {
					t.Fatalf("file after rewind to %s = %q, %v, want %q", step.head, data, err, step.content)
				}
			}
		})
	}
}

func TestCheckpointRewindsNinthLevelOfSubagents(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const before, after = "original", "edited"
	sourceCWD := filepath.Join(cwd, "recorded")
	fileName := func(depth int) string { return fmt.Sprintf("level-%d.txt", depth) }
	sessionID := func(depth int) string { return fmt.Sprintf("s_level_%02d", depth) }
	checkpoint := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: map[string]string{}}
	const deepest = 10
	for depth := 0; depth <= deepest; depth++ {
		sid := sessionID(depth)
		start, head := "e_start_"+sid, "e_tools_"+sid
		part := CheckpointSession{Session: Session{ID: sid, CWD: sourceCWD, Head: head}, Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Delegate the edit."}`)},
		}}
		if depth > 0 {
			part.Session.ParentSession = sessionID(depth - 1)
			part.Session.Agent = "general"
		}
		payload := wire.Object{}
		if depth < deepest {
			payload["name"] = "agent"
			payload["child"] = sessionID(depth + 1)
		}
		if depth >= 8 {
			payload["files"] = snapshotFixture(t, sourceCWD, checkpoint.Blobs, Change{
				Path: filepath.Join(sourceCWD, fileName(depth)), Before: []byte(before), After: []byte(after), Existed: true,
			})
			writeConfigFixture(t, filepath.Join(cwd, fileName(depth)), after)
		}
		part.Events = append(part.Events, Event{ID: head, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(payload))})
		if depth == 0 {
			checkpoint.Session = part
		} else {
			checkpoint.Children = append(checkpoint.Children, part)
		}
	}
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	var portable Checkpoint
	if err := json.Unmarshal(encoded, &portable); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), portable, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, content string }{{checkpoint.Session.Events[0].ID, before}, {checkpoint.Session.Session.Head, after}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || len(result.Restored) != 2 || len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind to %s: %+v (%v)", step.head, result, err)
		}
		for depth := 8; depth <= deepest; depth++ {
			want := step.content
			if depth == deepest {
				want = after
			}
			file := filepath.Join(cwd, fileName(depth))
			got, err := os.ReadFile(file)
			if err != nil || string(got) != want {
				t.Fatalf("after rewind to %s, %s contains %q, want %q (%v)", step.head, fileName(depth), got, want, err)
			}
		}
	}
}

func TestRewindImportedAdaCheckpointPrefersOriginalPathWithDoubleDots(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const name = "rough..draft.txt"
	const start, changed = "e_fixture_start", "e_fixture_changed"
	before, after := []byte("old draft"), []byte("edited draft")
	beforeHash, afterHash := snapshotHash(before), snapshotHash(after)
	source := filepath.Join(t.TempDir(), name)
	fixture := wire.Object{
		"format": "ada-checkpoint", "version": 2,
		"session": wire.Object{"id": "s_fixture_paths", "cwd": filepath.Dir(source), "head": changed},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit the draft."}},
			{"id": changed, "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []checkpointChange{{Path: source, Rel: name, Before: &beforeHash, After: &afterHash}},
			}},
		},
		"blobs": map[string]string{
			beforeHash: base64.StdEncoding.EncodeToString(before),
			afterHash:  base64.StdEncoding.EncodeToString(after),
		},
	}
	var cp Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &cp); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), cp, cwd)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(cwd, name)
	writeConfigFixture(t, target, string(after))
	result, err := k.Rewind(sid, start, true, false)
	if err != nil || result.Head != start || !slices.Equal(result.Failed, []string{source}) || len(result.Restored) != 0 {
		t.Fatalf("rewind = %+v, %v, want failed restore of the original path %s", result, err, source)
	}
	if data, err := os.ReadFile(target); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("receiving workspace file = %q, %v", data, err)
	}
}

func TestCheckpointRewindsPathsFromTheExportingPlatform(t *testing.T) {
	for _, tc := range []struct {
		name, cwd, path, rel string
		unixFilename         bool
	}{
		{"Windows drive", `Z:\work`, `Z:\work\nested\file.txt`, `nested\file.txt`, false},
		{"Windows share", `\\host\share`, `\\host\share\nested\file.txt`, `nested\file.txt`, false},
		{"Windows path re-exported from Unix", "/old/work", `Z:\work\nested\file.txt`, `nested\file.txt`, false},
		{"Windows relative-only snapshot", `Z:\work`, "", `nested\file.txt`, false},
		{"Unix filename containing a backslash", "/old/work", `/old/work/nested\file.txt`, `nested\file.txt`, true},
		{"Unix relative-only filename containing a backslash", "/old/work", "", `nested\file.txt`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, cwd := mockKernel(t, "")
			before, after := []byte("old contents"), []byte("new contents")
			beforeHash, afterHash := snapshotHash(before), snapshotHash(after)
			fixture := checkpointWire{Format: checkpointFormat, Version: checkpointVersion, Blobs: map[string]string{
				beforeHash: base64.StdEncoding.EncodeToString(before),
				afterHash:  base64.StdEncoding.EncodeToString(after),
			}}
			fixture.Session.ID, fixture.Session.CWD, fixture.Session.Head = "s_path_fixture", tc.cwd, "e_edit"
			fixture.Events = []Event{
				{ID: "e_start", Kind: "user", Payload: json.RawMessage(`{"text":"Edit the fixture"}`)},
				{ID: "e_edit", Parent: "e_start", Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
					"files": []checkpointChange{{Path: tc.path, Rel: tc.rel, Before: &beforeHash, After: &afterHash}},
				}))},
			}
			var checkpoint Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(fixture)), &checkpoint); err != nil {
				t.Fatal(err)
			}
			id, err := k.Store.ImportAt(t.Context(), checkpoint, cwd)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(cwd, "nested", "file.txt")
			splitFilename := tc.unixFilename && runtime.GOOS == "windows"
			if tc.unixFilename && !splitFilename {
				file = filepath.Join(cwd, tc.rel)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, after, 0600); err != nil {
				t.Fatal(err)
			}
			result, err := k.Rewind(id, "e_start", true, false)
			if splitFilename {
				if err != nil || len(result.Restored) != 0 || len(result.Failed) != 1 {
					t.Fatalf("rewind of a filename Windows cannot represent = %#v, error = %v", result, err)
				}
				if summary := result.Summary(cwd); !strings.Contains(summary, tc.rel) {
					t.Fatalf("rewind summary did not preserve the reported filename: %q", summary)
				}
				if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, after) {
					t.Fatalf("rewind wrote to the similarly named file: %q, error = %v", data, err)
				}
				exported, err := k.Store.Checkpoint(id)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := exported.MarshalJSON()
				if err != nil {
					t.Fatal(err)
				}
				var archive checkpointWire
				if err := json.Unmarshal(raw, &archive); err != nil {
					t.Fatal(err)
				}
				var saved struct {
					Files []checkpointChange
				}
				if err := json.Unmarshal(archive.Events[1].Payload, &saved); err != nil ||
					len(saved.Files) != 1 || saved.Files[0].Rel != tc.rel {
					t.Fatalf("export lost the original filename: %v, error = %v", saved, err)
				}
				var roundTrip Checkpoint
				if err := json.Unmarshal(raw, &roundTrip); err != nil {
					t.Fatal(err)
				}
				event := roundTrip.Session.Events[1]
				changes := fileChanges(configObject(event.Payload)["files"])
				if len(changes) != 1 || changes[0].portableRelativePath(cwd) != tc.rel {
					t.Fatalf("reimport lost the original filename: %v", changes)
				}
				return
			}
			if err != nil || len(result.Restored) != 1 {
				t.Fatalf("rewind = %#v, error = %v", result, err)
			}
			if runtime.GOOS == "windows" && windowsCheckpointPath(tc.path) {
				if got, want := result.Summary(cwd), "restored 1 file: "+tc.rel; got != want {
					t.Errorf("rewind summary = %q, want %q", got, want)
				}
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != string(before) {
				t.Fatalf("restored file = %q, error = %v", data, err)
			}
		})
	}
}

func TestCheckpointRewindsEditsAcrossCaseOnlyRename(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const oldName, name = "Note.txt", "note.txt"
	file := filepath.Join(cwd, name)
	writeConfigFixture(t, file, "second edit")
	if _, err := os.Stat(filepath.Join(cwd, oldName)); errors.Is(err, os.ErrNotExist) {
		t.Skip("requires a case-insensitive workspace")
	} else if err != nil {
		t.Fatal(err)
	}

	const start, edit1, edit2 = "e_start", "e_edit1", "e_edit2"
	archive := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Blobs: map[string]string{}}
	snapshot := func(text string) *string {
		hash := snapshotHash([]byte(text))
		archive.Blobs[hash] = base64.StdEncoding.EncodeToString([]byte(text))
		return &hash
	}
	before, first, second := snapshot("original"), snapshot("first edit"), snapshot("second edit")
	change := func(id, parent, rel string, before, after *string) Event {
		return Event{ID: id, Parent: parent, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
			"files": []checkpointChange{{Path: filepath.Join(cwd, rel), Rel: rel, Before: before, After: after}},
		}))}
	}
	archive.Session = CheckpointSession{
		Session: Session{ID: "s_case", CWD: cwd, Head: edit2},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note"}`)},
			change(edit1, start, oldName, before, first),
			change(edit2, edit1, name, first, second),
		},
	}
	sid, err := k.Store.ImportAt(t.Context(), archive, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, text string }{{start, "original"}, {edit2, "second edit"}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || len(result.Restored) != 1 || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.text {
			t.Fatalf("rewind to %s restored %q, want %q (%v)", step.head, data, step.text, err)
		}
	}
}

func TestCheckpointRewindsRelativeSessionWorkspace(t *testing.T) {
	k, host := mockKernel(t, "")
	source := filepath.Join(t.TempDir(), "project", "memo.txt")
	path := filepath.Join(host, "project", "memo.txt")
	for _, file := range []string{source, path} {
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("edited"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const sid, start, edited = "s_relative", "e_relative_start", "e_relative_edit"
	rel := "memo.txt"
	blobs := map[string]string{}
	document := Checkpoint{Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: "project", Head: edited},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the memo"}`)},
			{ID: edited, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": snapshotFixture(t, "project", blobs, Change{Path: source, Rel: &rel, Before: []byte("original"), After: []byte("edited"), Existed: true}),
			}))},
		},
	}}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint Checkpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Import(t.Context(), checkpoint); err != nil {
		t.Fatal(err)
	}
	exported, err := k.Store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := json.Marshal(exported)
	if err != nil || !bytes.Contains(roundTrip, []byte(wire.JSON(source))) {
		t.Fatalf("checkpoint lost the original file path: %s, %v", roundTrip, err)
	}
	for _, step := range []struct{ head, want string }{{start, "original"}, {edited, "edited"}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || !slices.Equal(result.Restored, []string{path}) {
			t.Fatalf("rewind to %s: %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != step.want {
			t.Fatalf("rewind to %s: got %q, want %q, %v", step.head, data, step.want, err)
		}
	}
	if data, err := os.ReadFile(source); err != nil || string(data) != "edited" {
		t.Fatalf("rewind changed the exporting workspace: %q, %v", data, err)
	}
}

func TestCheckpointAndRewindSkipNonSnapshotValues(t *testing.T) {
	k, dir := mockKernel(t, "")
	file := filepath.Join(dir, "nested", "note.txt")
	writeConfigFixture(t, file, "updated")
	ctx := t.Context()
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	start, err := k.Store.Append(ctx, session.ID, "user", wire.Object{"text": "Edit the note."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := k.Store.recordToolResult(ctx, Session{CWD: dir}, "tool_result", nil,
		&Change{Path: file, Existed: true, Before: []byte("original"), After: []byte("updated")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Rel != filepath.Join("nested", "note.txt") {
		t.Fatalf("recorded path = %+v", refs)
	}
	for _, files := range []any{[]any{false, refs[0], "annotation"}, false} {
		if _, err := k.Store.Append(ctx, session.ID, "tool_result", wire.Object{"files": files}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	damaged, err := k.Store.Append(ctx, session.ID, "tool_result", wire.Object{}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	invalidChange := refs[0]
	invalidChange.After = invalidChange.Before
	payload := fmt.Sprintf(`{"files":[],"files":[%s]}`, wire.JSON(invalidChange))
	if _, err := k.Store.db.ExecContext(ctx, "UPDATE events SET payload=? WHERE id=?", []byte(payload), damaged.ID); err != nil {
		t.Fatal(err)
	}
	cp, err := k.Store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cp.MarshalJSON()
	if err != nil || len(cp.Blobs) != 2 || !bytes.Contains(doc, []byte(`"files":false`)) ||
		!bytes.Contains(doc, []byte(`"rel":"nested/note.txt"`)) {
		t.Fatalf("checkpoint did not keep portable snapshots and the original non-array value: %v", err)
	}
	result, err := k.Rewind(session.ID, start.ID, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{file}) || len(result.Failed)+len(result.Conflicts) != 0 {
		t.Fatalf("rewind with optional file metadata: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("restored content = %q: %v", data, err)
	}
}

func TestCheckpointKeepsSnapshotMetadataAndRewindsValidEntries(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const before, after = "original", "updated"
	const annotation, extension = "annotated file", "extension snapshot"
	beforeHash, afterHash := snapshotHash([]byte(before)), snapshotHash([]byte(after))
	annotationHash, extensionHash := snapshotHash([]byte(annotation)), snapshotHash([]byte(extension))
	fixture := wire.Object{
		"format": checkpointFormat, "version": 2,
		"session": wire.Object{"id": "s_archive", "cwd": "/old", "head": "e_extension"},
		"events": []wire.Object{
			{"id": "e_start", "kind": "user", "payload": wire.Object{"text": "Edit the workspace."}},
			{"id": "e_edited", "parent_id": "e_start", "kind": "tool_result", "payload": wire.Object{
				"child_range": "legacy annotation",
				"files": []any{
					wire.Object{"path": "/old/note.txt", "rel": "note.txt", "before": beforeHash, "after": afterHash,
						"existed": true, "mode": 0644, "metadata": wire.Object{"revision": int64(9007199254740993)}},
					wire.Object{"path": "/old/corrupt.txt", "rel": "corrupt.txt", "before": 42, "after": afterHash},
					wire.Object{"path": "/old/empty.txt", "rel": "empty.txt", "before": "", "after": afterHash},
					"file note",
					wire.Object{"after": annotationHash, "label": "Other file metadata"},
					wire.Object{"path": []string{"obsolete"}, "rel": "relative.txt", "before": beforeHash, "after": afterHash},
					wire.Object{"path": filepath.Join(cwd, "absolute.txt"), "rel": 42, "before": beforeHash, "after": afterHash},
					wire.Object{"path": "/old/created.txt", "rel": "created.txt", "Before": annotationHash, "after": afterHash},
				},
			}},
			{"id": "e_extension", "parent_id": "e_edited", "kind": "context", "payload": wire.Object{
				"source": "plugin-fixture", "files": []wire.Object{{"rel": "extension.txt", "after": extensionHash}},
			}},
		},
		"blobs": wire.Object{
			beforeHash:     base64.StdEncoding.EncodeToString([]byte(before)),
			afterHash:      base64.StdEncoding.EncodeToString([]byte(after)),
			annotationHash: base64.StdEncoding.EncodeToString([]byte(annotation)),
			extensionHash:  base64.StdEncoding.EncodeToString([]byte(extension)),
		},
	}
	var archive Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &archive); err != nil {
		t.Fatal(err)
	}
	id, err := k.Store.ImportAt(t.Context(), archive, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"note.txt", "corrupt.txt", "empty.txt", "relative.txt", "absolute.txt", "created.txt"} {
		writeConfigFixture(t, filepath.Join(cwd, name), after)
	}
	created := filepath.Join(cwd, "created.txt")
	wantRestored := []string{filepath.Join(cwd, "note.txt"), filepath.Join(cwd, "relative.txt"), filepath.Join(cwd, "absolute.txt"), created}
	for _, step := range []struct{ head, note string }{{"e_start", before}, {"e_edited", after}} {
		result, err := k.Rewind(id, step.head, true, false)
		if err != nil || !slices.Equal(result.Restored, wantRestored) ||
			len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		for name, want := range map[string]string{
			"note.txt": step.note, "relative.txt": step.note, "absolute.txt": step.note,
			"corrupt.txt": after, "empty.txt": after,
		} {
			data, err := os.ReadFile(filepath.Join(cwd, name))
			if err != nil || string(data) != want {
				t.Fatalf("after rewind to %s, %s contains %q, want %q (%v)", step.head, name, data, want, err)
			}
		}
		data, err := os.ReadFile(created)
		if step.head == "e_start" {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rewinding to before creation left %q (%v)", data, err)
			}
		} else if err != nil || string(data) != after {
			t.Fatalf("rewinding to after creation restored %q (%v)", data, err)
		}
	}
	reader, err := k.Store.openReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	saved, err := reader.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := saved.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var exported checkpointWire
	if err := json.Unmarshal(encoded, &exported); err != nil {
		t.Fatal(err)
	}
	items := configArray(configObject(exported.Events[1].Payload)["files"])
	if len(items) != 8 ||
		string(configObject(items[0])["metadata"]) != `{"revision":9007199254740993}` ||
		string(configObject(items[0])["existed"]) != "true" ||
		string(configObject(items[0])["mode"]) != "420" ||
		string(configObject(items[1])["before"]) != "42" ||
		string(configObject(items[2])["before"]) != `""` ||
		configString(items[3]) != "file note" ||
		configString(configObject(items[4])["after"]) != annotationHash ||
		string(configObject(items[5])["path"]) != `["obsolete"]` ||
		string(configObject(items[6])["rel"]) != "42" ||
		configString(configObject(items[7])["Before"]) != annotationHash {
		t.Errorf("re-export changed snapshot metadata: %s", items)
	}
	for _, hash := range []string{beforeHash, afterHash, annotationHash, extensionHash} {
		if exported.Blobs[hash] != archive.Blobs[hash] {
			t.Errorf("re-export omitted referenced snapshot %s", hash)
		}
	}
}

func TestCheckpointPreservesRecordedRelativePaths(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const start, edit = "e_anchor", "e_edit"
	const before, after = "original", "updated"
	beforeHash, afterHash := snapshotHash([]byte(before)), snapshotHash([]byte(after))
	const source = "/original/workspace"
	const rel = "./nested//note.txt"
	const ignoredRel = "../note.txt"
	fixture := wire.Object{
		"format": checkpointFormat, "version": 2,
		"session": wire.Object{"id": "s_relative_paths", "cwd": source, "head": edit},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit the note."}},
			{"id": edit, "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []wire.Object{
					{"rel": rel, "before": beforeHash, "after": afterHash},
					{"rel": ignoredRel, "before": beforeHash, "after": afterHash},
				},
			}},
			{"id": "e_sibling", "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []wire.Object{{"path": source + "/note.txt", "rel": ignoredRel, "before": beforeHash, "after": afterHash}},
			}},
		},
		"blobs": map[string]string{
			beforeHash: base64.StdEncoding.EncodeToString([]byte(before)),
			afterHash:  base64.StdEncoding.EncodeToString([]byte(after)),
		},
	}
	var checkpoint Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &checkpoint); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), checkpoint, cwd)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cwd, filepath.FromSlash(rel))
	writeConfigFixture(t, file, after)
	result, err := k.Rewind(sid, start, true, false)
	reported := cwd + string(filepath.Separator) + rel
	if err != nil || !slices.Equal(result.Restored, []string{reported}) || len(result.Conflicts)+len(result.Failed) != 0 {
		t.Fatalf("rewind = %+v, %v", result, err)
	}
	if summary := result.Summary(cwd); summary != "restored 1 file: "+rel {
		t.Fatalf("rewind summary changed the recorded path: %q", summary)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != before {
		t.Fatalf("restored file = %q, %v", data, err)
	}
	writeConfigFixture(t, file, "manual edit")
	result, err = k.Rewind(sid, edit, true, false)
	if err != nil || !slices.Equal(result.Conflicts, []string{reported}) || len(result.Restored)+len(result.Failed) != 0 {
		t.Fatalf("rewind with a local edit = %+v, %v", result, err)
	}
	if summary := result.Summary(cwd); !strings.HasSuffix(summary, ": "+rel) {
		t.Fatalf("conflict summary changed the recorded path: %q", summary)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "manual edit" {
		t.Fatalf("conflicting file = %q, %v", data, err)
	}
	exported, err := k.Store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := exported.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var saved checkpointWire
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	relative := configArray(configObject(saved.Events[1].Payload)["files"])
	if len(relative) != 2 || len(configObject(relative[0])["path"]) != 0 ||
		configString(configObject(relative[0])["rel"]) != rel ||
		configString(configObject(relative[1])["rel"]) != ignoredRel {
		t.Fatalf("relative-only snapshot was rewritten: %s", relative)
	}
	sibling := configArray(configObject(saved.Events[2].Payload)["files"])
	if len(sibling) != 1 || configString(configObject(sibling[0])["rel"]) != ignoredRel ||
		configString(configObject(sibling[0])["path"]) != source+"/note.txt" {
		t.Fatalf("snapshot lost its recorded path fields: %s", sibling)
	}
}

func TestCheckpointBlobRequiresNativeBase64(t *testing.T) {
	const want = "after"
	hash := snapshotHash([]byte(want))
	for _, tc := range []struct {
		encoding string
		valid    bool
	}{
		{"YWZ0ZXI=", true},
		{"YWZ\r\n0ZXI=", false},
		{"YWZ0ZXJ=", false},
		{"YWZ0ZXI", false},
	} {
		if data, valid := checkpointBlob(hash, tc.encoding); valid != tc.valid || valid && string(data) != want {
			t.Errorf("snapshot %q decoded to %q, valid = %t, want valid = %t", tc.encoding, data, valid, tc.valid)
		}
	}
}
