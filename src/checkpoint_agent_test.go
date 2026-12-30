package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

const checkpointDelegate = `{"tool":"agent","input":{"task":"Say hello"}}
{"agent":"general","text":"Hello"}
{"text":"Done"}
`

func checkpointPrompt(t *testing.T, k *Kernel, id, text string) string {
	t.Helper()
	if r, err := k.Prompt(t.Context(), id, Prompt{Text: text, Mode: "yolo"}); err != nil || r.IsError {
		t.Fatal(r, err)
	}
	s, err := k.Store.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	return s.Head
}

func checkpointOnlyChild(t *testing.T, k *Kernel, id string) string {
	t.Helper()
	children, err := k.Store.Children(id)
	if err != nil || len(children) != 1 {
		t.Fatalf("children of %s = %+v, %v", id, children, err)
	}
	return children[0].ID
}

func checkpointRoundTrip(t *testing.T, store *Store, id string) Checkpoint {
	t.Helper()
	cp, err := store.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(cp)), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestRewindDirectEditBeforeDelegatingOnAnotherBranch(t *testing.T) {
	k, dir := mockKernel(t, checkpointDelegate, func(c *Config) { c.Titles = false })
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := checkpointPrompt(t, k, parent.ID, "Delegate")
	child := checkpointOnlyChild(t, k, parent.ID)
	events, err := k.Store.Events(parent.ID, true)
	if err != nil || len(events) == 0 {
		t.Fatal(events, err)
	}
	start := events[0].ID
	writeConfigFixture(t, os.Getenv("ADA_MOCK_SCRIPT"), fmt.Sprintf(`{"tool":"agent","input":{"to":%[1]q,"task":"Write second"}}
{"agent":"general","tool":"write","input":{"path":"second","content":"second"}}
{"agent":"general","text":"Wrote second"}
{"text":"Done"}
{"tool":"write","input":{"path":"direct","content":"direct"}}
{"text":"Wrote direct"}
{"tool":"agent","input":{"to":%[1]q,"task":"Write third"}}
{"agent":"general","tool":"write","input":{"path":"third","content":"third"}}
{"agent":"general","text":"Wrote third"}
{"text":"Done"}`, child))
	if err := k.llm.loadMockScript(); err != nil {
		t.Fatal(err)
	}
	second := checkpointPrompt(t, k, parent.ID, "Delegate again")
	if _, err := k.Rewind(parent.ID, first, true, false); err != nil {
		t.Fatal(err)
	}
	checkpointPrompt(t, k, child, "Edit directly after undoing the follow-up")
	third := checkpointPrompt(t, k, parent.ID, "Delegate on the new branch")
	for _, head := range []string{second, third, start, first, second, first} {
		r, err := k.Rewind(parent.ID, head, true, false)
		if err != nil || len(r.Failed)+len(r.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", head, r, err)
		}
		for name, present := range map[string]bool{"direct": head != start, "second": head == second, "third": head == third} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if present && (err != nil || string(data) != name) || !present && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("at %s, %s = %q, %v, want present = %v", head, name, data, err, present)
			}
		}
	}
}

func TestCheckpointReunitesOnlyUnchangedIdleSubtrees(t *testing.T) {
	config := func(c *Config) { c.Titles = false }
	k, dir := mockKernel(t, checkpointDelegate+checkpointDelegate, config)
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkpointPrompt(t, k, parent.ID, "Delegate")
	child := checkpointOnlyChild(t, k, parent.ID)
	checkpointPrompt(t, k, child, "Delegate again")
	grandchild := checkpointOnlyChild(t, k, child)
	bundle := checkpointRoundTrip(t, k.Store, parent.ID)
	for _, scenario := range []string{
		"matching", "continued", "different content", "different spawn", "extra descendant",
		"missing descendant", "different parent", "busy", "pending activity",
	} {
		t.Run(scenario, func(t *testing.T) {
			target, workspace := mockKernel(t, `{"tool":"write","input":{"path":"local.txt","content":"local"}}
{"text":"Created local file"}`, config)
			standalone := checkpointRoundTrip(t, k.Store, child)
			incoming := bundle
			switch scenario {
			case "different spawn":
				incoming = checkpointRoundTrip(t, k.Store, parent.ID)
				for i, e := range incoming.Session.Events {
					if e.ID == standalone.Session.Session.SpawnEvent {
						incoming.Session.Events[i].Payload = json.RawMessage(`{"child":"s_other"}`)
					}
				}
			case "different content":
				standalone.Children[0].Events[0].Payload = json.RawMessage(`{"text":"Different task"}`)
			case "extra descendant":
				standalone.Children = append(standalone.Children, CheckpointSession{Session: Session{ID: "s_extra", ParentSession: grandchild}})
			case "missing descendant":
				standalone.Children = nil
			case "different parent":
				// Keep the child count the same while changing which session belongs to it.
				standalone.Children[0].Session.ParentSession = ""
				standalone.Children = append(standalone.Children, CheckpointSession{Session: Session{ID: "s_other", ParentSession: child}})
			}
			if _, err := target.Store.ImportAt(t.Context(), standalone, workspace); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "continued":
				checkpointPrompt(t, target, grandchild, "Create a local file")
			case "pending activity":
				if _, err := target.Store.db.Exec(`INSERT INTO ada_activity(owner,pid,session,parent,state,anchor)
					VALUES('other',1,?,?,'waiting','')`, grandchild, child); err != nil {
					t.Fatal(err)
				}
			case "busy":
				unlock, err := target.Store.lockSession(grandchild)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			if _, err := target.Store.ImportAt(t.Context(), incoming, workspace); err != nil {
				t.Fatal(err)
			}
			children, err := target.Store.Children(parent.ID)
			if err != nil || (len(children) == 1) != (scenario == "matching") {
				t.Errorf("children after import = %+v, %v", children, err)
			}
			if scenario == "continued" {
				if _, err := target.Rewind(parent.ID, bundle.Session.Events[0].ID, true, false); err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(filepath.Join(workspace, "local.txt")); err != nil || string(data) != "local" {
					t.Fatalf("local file after parent rewind = %q, %v", data, err)
				}
			}
		})
	}
}

func TestCheckpointMergedSessionCycles(t *testing.T) {
	part := func(id, parent string) CheckpointSession {
		return CheckpointSession{Session: Session{ID: id, ParentSession: parent}}
	}
	bundle := func(root CheckpointSession, children ...CheckpointSession) Checkpoint {
		return Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: root, Children: children}
	}
	t.Run("reconnecting a standalone child", func(t *testing.T) {
		k, dir := mockKernel(t, "")
		child, descendant := part("s_child", "s_parent"), part("s_descendant", "s_child")
		child.Session.SpawnEvent = "e_spawn"
		if _, err := k.Store.ImportAt(t.Context(), bundle(child, descendant), dir); err != nil {
			t.Fatal(err)
		}
		// The stored descendant still belongs to the child. Attaching the child
		// to the newly imported parent would make it its own ancestor.
		descendant.Session.ParentSession = "s_root"
		parent := part("s_parent", "s_descendant")
		parent.Session.Head = "e_spawn"
		parent.Events = []Event{{ID: "e_spawn", Kind: "agent_spawn", Payload: json.RawMessage(`{"child":"s_child"}`)}}
		if _, err := k.Store.ImportAt(t.Context(), bundle(part("s_root", ""), descendant, parent, child), dir); err != nil {
			t.Fatal(err)
		}
		if s, err := k.Store.Session("s_child"); err != nil || s.ParentSession != "" {
			t.Fatalf("standalone session after merge = %+v, %v", s, err)
		}
	})
	t.Run("inserting a missing parent", func(t *testing.T) {
		k, dir := mockKernel(t, "")
		if _, err := k.Store.ImportAt(t.Context(), bundle(part("s_one", ""), part("s_child", "s_parent")), dir); err != nil {
			t.Fatal(err)
		}
		if _, err := k.Store.ImportAt(t.Context(), bundle(part("s_two", ""), part("s_parent", "s_child")), dir); err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("merged cycle error = %v", err)
		}
		if _, err := k.Store.Session("s_two"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed import left its root behind: %v", err)
		}
	})
	t.Run("exporting a stored cycle", func(t *testing.T) {
		k, dir := mockKernel(t, "")
		if _, err := k.Store.ImportAt(t.Context(), bundle(part("s_parent", ""), part("s_child", "s_parent")), dir); err != nil {
			t.Fatal(err)
		}
		if _, err := k.Store.db.Exec(`UPDATE sessions SET parent_session='s_child' WHERE id='s_parent'`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		cp, err := k.Store.checkpoint(ctx, "s_parent")
		if err == nil || !strings.Contains(err.Error(), "cycle") || len(cp.Children) > 1 {
			t.Fatalf("export returned %d children, %v", len(cp.Children), err)
		}
	})
}
