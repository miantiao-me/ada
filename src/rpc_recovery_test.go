package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func rpcAgentCheckpoints(t *testing.T) (Checkpoint, Checkpoint) {
	t.Helper()
	source, cwd := mockKernel(t, checkpointDelegate, func(c *Config) { c.Titles = false })
	parent, err := source.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	checkpointPrompt(t, source, parent.ID, "Delegate")
	child := checkpointOnlyChild(t, source, parent.ID)
	return checkpointRoundTrip(t, source.Store, child), checkpointRoundTrip(t, source.Store, parent.ID)
}

func TestRPCRejoinedAgentRejectsQueuedPrompt(t *testing.T) {
	single, bundle := rpcAgentCheckpoints(t)
	k, dir := mockKernel(t, "")
	child, err := k.Store.ImportAt(t.Context(), single, dir)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := k.Store.Session(child)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	r := rpc{k: k, protocol: 1, out: json.NewEncoder(&output), sessions: map[string]*rpcSession{}}
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if err := r.activate(t.Context(), stored, dir, k.Config, true); err != nil {
		t.Fatal(err)
	}
	active := r.sessions[child]
	k.replaceRPCServers(child, map[string]rpcServer{"standalone": {}})
	active.waiting = true
	r.prompt(child, active, 1, wire.Object{"prompt": []any{wire.Object{"type": "text", "text": "queued"}}})
	other, err := Open(dir, filepath.Join(dir, "session.db"), k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Store.ImportAt(t.Context(), bundle, dir); err != nil {
		t.Fatal(err)
	}
	joined, err := k.Store.Session(child)
	if err != nil || joined.ParentSession != bundle.Session.Session.ID {
		t.Fatalf("agent did not rejoin: %+v, %v", joined, err)
	}
	if owner, servers := k.sessionRPCServers(joined); owner != joined.ParentSession || len(servers) != 0 {
		t.Fatalf("rejoined agent kept its standalone MCP settings: owner %s, servers %v", owner, servers)
	}
	active.waiting = false
	r.drainPrompts(child, active, false)
	r.call(t.Context(), 2, "session/set_mode", json.RawMessage(wire.JSON(wire.Object{"sessionId": child, "modeId": "yolo"})))
	if r.sessions[child] != nil || active.turn != nil || strings.Count(output.String(), `"code":-32602`) != 2 {
		t.Fatalf("queued prompt and mode change should both fail: %s", &output)
	}
}

func TestRPCRejoinedAgentKeepsPendingApproval(t *testing.T) {
	single, bundle := rpcAgentCheckpoints(t)
	child, parent := single.Session.Session.ID, bundle.Session.Session
	k, dir := mockKernel(t, fmt.Sprintf(`{"tool":"agent","input":{"to":%q,"task":"Write a file"}}
{"agent":"general","tool":"write","input":{"path":"local.txt","content":"approved"}}
{"agent":"general","text":"OK"}
{"text":"Done"}`, child), func(c *Config) { c.Titles, c.PermissionMode = false, "ask" })
	if _, err := k.Store.ImportAt(t.Context(), single, dir); err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- k.RPC(t.Context(), server, server) }()
	in, out := json.NewEncoder(client), json.NewDecoder(client)
	send := func(id int, method string, params wire.Object) {
		t.Helper()
		if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() wire.Object {
		t.Helper()
		var msg wire.Object
		if err := out.Decode(&msg); err != nil {
			k.Cancel(child)
			t.Fatal(err)
		}
		return msg
	}
	call := func(id int, method string, params wire.Object) {
		t.Helper()
		send(id, method, params)
		for {
			msg := read()
			if wire.Int(msg["id"]) == id {
				if msg["error"] != nil {
					t.Fatal(msg)
				}
				return
			}
		}
	}
	call(1, "initialize", wire.Object{"protocolVersion": 2})
	call(2, "session/resume", wire.Object{"sessionId": child})
	call(3, "_ada/checkpoint/import", wire.Object{"checkpoint": bundle, "cwd": dir})
	call(4, "session/resume", wire.Object{"sessionId": parent.ID})
	text := []wire.Object{{"type": "text", "text": "Continue"}}
	call(5, "session/prompt", wire.Object{"sessionId": parent.ID, "prompt": text})
	var approval wire.Object
	for approval["method"] != "session/request_permission" {
		approval = read()
	}
	if wire.Obj(approval["params"])["sessionId"] != child {
		t.Fatal(approval)
	}
	send(6, "session/prompt", wire.Object{"sessionId": child, "prompt": text})
	for {
		msg := read()
		if wire.Int(msg["id"]) == 6 {
			if e := wire.Obj(msg["error"]); wire.Int(e["code"]) != -32602 || !strings.Contains(wire.Str(e["message"]), "sub-agent") {
				t.Fatalf("direct prompt to rejoined agent: %v", msg)
			}
			break
		}
	}
	if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": approval["id"], "result": wire.Object{
		"outcome": wire.Object{"outcome": "selected", "optionId": "allow"},
	}}); err != nil {
		t.Fatal(err)
	}
	for {
		params := wire.Obj(read()["params"])
		if params["sessionId"] == parent.ID && wire.Obj(params["update"])["state"] == "idle" {
			break
		}
	}
	client.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "local.txt")); err != nil || string(data) != "approved" {
		t.Fatalf("approved write = %q, %v", data, err)
	}
}

func TestRPCAutoResumeWaitsForSessionLock(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Awake"}`, func(c *Config) { c.Titles = false })
	owner, err := Open(dir, filepath.Join(dir, "session.db"), k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := rpc{k: k, protocol: 2, out: json.NewEncoder(io.Discard), autoResume: true, sessions: map[string]*rpcSession{}}
	wait := func(s Session) {
		t.Helper()
		policy := (Scope{Session: s, Config: k.Config}).taskPolicy()
		if _, err := owner.Store.Append(ctx, s.ID, "waiting", wire.Object{
			"reason": "timer", "until": time.Now().Add(-time.Second).Format(time.RFC3339), "policy": policy,
		}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	activate := func() (Session, func()) {
		t.Helper()
		s, err := k.NewSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := owner.Store.lockSession(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		wait(s)
		r.dispatchMu.Lock()
		err = r.activate(ctx, s, dir, k.Config, true)
		r.dispatchMu.Unlock()
		if err != nil {
			unlock()
			t.Fatal(err)
		}
		return s, unlock
	}
	closed, releaseClosed := activate()
	changed, releaseChanged := activate()
	s, unlock := activate()
	ended := make(chan string, 3)
	defer k.Subscribe(func(u Update) {
		if u.Kind == "turn_end" {
			ended <- u.SessionID
		}
	})()
	// Each timer is due while the other host holds the session lock.
	time.Sleep(250 * time.Millisecond)
	r.dispatchMu.Lock()
	r.closeSession(ctx, closed.ID)
	r.dispatchMu.Unlock()
	wait(changed)
	releaseClosed()
	releaseChanged()
	unlock()
	select {
	case id := <-ended:
		if id != s.ID {
			t.Fatalf("unexpected recovery of %s", id)
		}
	case <-ctx.Done():
		t.Fatal("lost automatic recovery after the other host released the lock")
	}
	for _, id := range []string{closed.ID, changed.ID} {
		k.waitIdle(ctx, id)
		if saved, err := k.Store.Session(id); err != nil {
			t.Fatal(err)
		} else if event, err := k.Store.waitEvent(saved.Head); err != nil || event.Kind != "waiting" {
			t.Errorf("old timer consumed another wait: %+v, %v", event, err)
		}
	}
	k.waitIdle(ctx, s.ID)
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	users := 0
	for _, e := range events {
		if e.Kind == "user" {
			users++
		}
	}
	if users != 1 || k.LastReport(s.ID) != "Awake" {
		t.Fatalf("recovery saved %d user events, reply %q", users, k.LastReport(s.ID))
	}
}
