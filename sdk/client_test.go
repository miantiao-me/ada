package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestInheritReadOnly(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "ada"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ada", "config.json"), []byte(`{"permission_mode":"read-only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "model.jsonl")
	if err := os.WriteFile(script, []byte(`{"text":"ok"}`), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := New(t.Context(), Options{Binary: binary, CWD: dir, NoSave: true, Env: map[string]string{"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir, "XDG_CACHE_HOME": dir, "ADA_OFFLINE": "1", "ADA_MOCK_SCRIPT": script, "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys")}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	result, err := client.Run(t.Context(), "hello", nil)
	if err != nil || result.Text != "ok" {
		t.Fatalf("got %+v, %v", result, err)
	}
}

func TestUnattributedProtocolErrorReleasesCaller(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	// encoding/json passes a raw, unpaired surrogate through. ACP reports
	// a parse error without an ID, including during initialization.
	c, err := New(ctx, Options{Binary: binary, CWD: dir, NoSave: true, Env: map[string]string{
		"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir, "XDG_CACHE_HOME": dir,
		"ADA_OFFLINE": "1", "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys"),
	}, Tools: map[string]Tool{"lookup": {
		InputSchema: Object{"description": json.RawMessage(`"\ud83d"`)},
		Execute:     func(context.Context, string, Object) (any, error) { return nil, nil },
	}}})
	if c != nil {
		defer c.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "parse error") || ctx.Err() != nil {
		t.Fatalf("unexpected initialization error: %v", err)
	}
}

func TestInvalidOutputFailsInitialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell child")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "invalid-output")
	if err := os.WriteFile(binary, []byte(`#!/bin/sh
read request
echo null
echo '{"id":"q","method":"_ada/question","params":{}}'
cat >/dev/null
`), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	called := make(chan struct{}, 1)
	c, err := New(ctx, Options{Binary: binary, CWD: dir, OnQuestion: func(context.Context, Object) Object {
		called <- struct{}{}
		return nil
	}})
	if c != nil {
		defer c.Close()
	}
	if err == nil || ctx.Err() != nil || len(called) != 0 {
		t.Fatalf("invalid frame: error %v, callbacks %d", err, len(called))
	}
}

func TestUnserializableQuestionAnswer(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock.jsonl")
	if err := os.WriteFile(script, []byte(`{"tool":"ask_user","input":{"question":"Choose"}}
{"text":"worked"}
{"text":"next"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Options{Binary: binary, CWD: dir, NoSave: true, Env: map[string]string{
		"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir, "XDG_CACHE_HOME": dir,
		"ADA_OFFLINE": "1", "ADA_MOCK_SCRIPT": script, "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys"),
	}, OnQuestion: func(context.Context, Object) Object {
		return Object{"answers": make(chan string)}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.CreateSession(ctx, SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"worked", "next"} {
		if result, err := session.Prompt(ctx, "choose", nil, nil); err != nil || result.Text != text {
			t.Fatalf("want %q, got %+v, %v", text, result, err)
		}
	}
}

func TestResumeWhilePreviousTurnIsClosing(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "model.jsonl")
	if err := os.WriteFile(script, []byte(`{"text":"one","delay_ms":1000}
{"text":"two"}
{"text":"three"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, Options{Binary: binary, CWD: dir, Env: map[string]string{
		"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir, "XDG_CACHE_HOME": dir,
		"ADA_DB": filepath.Join(dir, "test.db"), "ADA_OFFLINE": "1", "ADA_MOCK_SCRIPT": script, "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	first, err := c.CreateSession(ctx, SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := first.Prompt(ctx, "first", nil, func(event Object) {
		if event["type"] == "text" {
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err != nil || r.Text != "one" {
		t.Fatal(r, err)
	}
	session, err := c.ResumeSession(ctx, first.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, text := range []string{"two", "three"} {
		r, err := session.Prompt(ctx, text, nil, nil)
		if err != nil || r.Text != text || r.StopReason != "end_turn" {
			t.Fatalf("prompt %q: got %+v, %v", text, r, err)
		}
	}
}

func TestSubscribersAndPromptOwnTheirUpdates(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "model.jsonl")
	if err := os.WriteFile(script, []byte(`{"tool":"lookup","input":{"items":[{"id":9007199254740993}]}}
{"text":"ok"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, Options{Binary: binary, CWD: dir, NoSave: true, Env: map[string]string{
		"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir, "XDG_CACHE_HOME": dir,
		"ADA_OFFLINE": "1", "ADA_MOCK_SCRIPT": script, "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys"),
	}, Tools: map[string]Tool{"lookup": {
		Description: "Look up", Execute: func(context.Context, string, Object) (any, error) { return "ok", nil },
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := c.CreateSession(ctx, SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	updates := make(chan Object, 2)
	for range 2 {
		defer c.Subscribe(func(event Object) {
			if u, _ := event["update"].(Object); u["rawInput"] != nil {
				updates <- event
			}
		})()
	}
	var tool Object
	_, err = s.Prompt(ctx, "lookup", nil, func(event Object) {
		if u, _ := event["tool"].(Object); u["rawInput"] != nil {
			tool = u
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var events [2]Object
	for i := range events {
		select {
		case events[i] = <-updates:
		case <-ctx.Done():
			t.Fatal("missing subscriber update")
		}
	}
	item := func(u Object) Object { return u["rawInput"].(Object)["items"].([]any)[0].(Object) }
	events[0]["sessionId"] = "changed"
	item(events[0]["update"].(Object))["id"] = 0
	if events[1]["sessionId"] != s.ID {
		t.Errorf("subscriber mutation leaked: %v", events[1])
	}
	for _, update := range []Object{events[1]["update"].(Object), tool} {
		if id := item(update)["id"]; id != json.Number("9007199254740993") {
			t.Errorf("unexpected item ID %v (%T)", id, id)
		}
	}
}

func TestClient(t *testing.T) {
	binary := os.Getenv("ADA_SDK_TEST_BINARY")
	if binary == "" {
		t.Skip("set ADA_SDK_TEST_BINARY to a local build")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock.jsonl")
	if err := os.WriteFile(script, []byte(`{"tool":"lookup","input":{"key":"b"}}
{"text":"{\"value\":3}"}
{"tool":"lookup","input":{"key":"c"}}
{"text":"revised"}
{"text":"invalid"}
{"tool":"lookup","input":{"key":"wait"}}
{"text":"next"}
{"tool":"ask_user","input":{"question":"Choose"}}
{"text":"answered"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	called := make(chan string, 1)
	stopped := make(chan struct{})
	approval := make(chan bool, 1)
	approval <- true
	c, err := New(ctx, Options{CWD: dir, Binary: binary, Env: map[string]string{"HOME": dir, "USERPROFILE": dir, "XDG_CONFIG_HOME": dir, "XDG_CACHE_HOME": dir, "XDG_DATA_HOME": dir, "ADA_MOCK_SCRIPT": script, "ADA_OFFLINE": "1", "ADA_DB": filepath.Join(dir, "task.db"), "ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys")},
		OnQuestion: func(_ context.Context, p Object) Object {
			if p["sessionId"] == "" {
				t.Error("missing question session")
			}
			return Object{"answers": []any{"yes"}}
		},
		OnPermission: func(ctx context.Context, _ Object) bool {
			select {
			case <-ctx.Done():
				return false
			case ok := <-approval:
				return ok
			}
		},
		Tools: map[string]Tool{"lookup": {Description: "Read data", Execute: func(toolCtx context.Context, sid string, input Object) (any, error) {
			if ExecutionID(toolCtx) == "" {
				t.Error("missing execution ID")
			}
			called <- input["key"].(string)
			if input["key"] == "wait" {
				<-toolCtx.Done()
				close(stopped)
				return nil, toolCtx.Err()
			}
			return 3, nil
		}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	states := make(chan string, 10)
	off := c.Subscribe(func(event Object) {
		if event["type"] == "task" {
			states <- event["state"].(string)
		}
	})
	task := Object{"schema": Object{"type": "object"}}
	r, err := c.Run(ctx, "read", task)
	if err != nil || r.Text != "{\"value\":3}" || len(called) != 1 || <-called != "b" {
		t.Fatal(r, err)
	}
	for _, want := range []string{"running", "waiting_permission", "running", "completed"} {
		select {
		case state := <-states:
			if state != want {
				t.Fatalf("got state %q, want %q", state, want)
			}
		case <-ctx.Done():
			t.Fatalf("missing state %q", want)
		}
	}
	off()
	rows, err := c.ListSessions(ctx, ".")
	if err != nil || len(rows) != 1 || rows[0]["sessionId"] != r.SessionID {
		t.Fatal(rows, err)
	}
	s, err := c.ResumeSession(ctx, r.SessionID, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Recover(ctx, nil, nil); err == nil || !strings.Contains(err.Error(), "no unique interrupted task") {
		t.Fatalf("recovering a completed task: %v", err)
	}
	steer := make(chan error, 1)
	off = c.Subscribe(func(event Object) {
		if event["type"] == "task" && event["state"] == "waiting_permission" && event["sessionId"] == s.ID {
			steer <- s.Steer(ctx, "revise")
			approval <- false
		}
	})
	r, err = s.Prompt(ctx, "compose", nil, nil)
	if err != nil || !strings.Contains(r.Text, "revised") {
		t.Fatal(r, err)
	}
	off()
	select {
	case err = <-steer:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("steering callback blocked")
	}
	if text, err := s.Export(ctx, "markdown"); err != nil || !strings.Contains(text, "## steer\n\nrevise") || !strings.Contains(text, "revised") {
		t.Fatal(text, err)
	}
	if _, err = s.Prompt(ctx, "bad schema", task, nil); err == nil {
		t.Fatal("accepted malformed result")
	}
	approval <- true
	done := make(chan error, 1)
	go func() {
		_, err := s.Prompt(ctx, "wait", nil, nil)
		done <- err
	}()
	select {
	case <-called:
	case <-ctx.Done():
		t.Fatal("tool did not start")
	}
	message, err := s.SendInput(ctx, "follow_up", "discard this")
	if err != nil {
		t.Fatal(err)
	}
	if state, err := s.InputStatus(ctx, message); err != nil || state != "accepted" {
		t.Fatalf("queued input = %q, %v", state, err)
	}
	if err := s.Withdraw(ctx, message); err != nil {
		t.Fatal(err)
	}
	if state, err := s.InputStatus(ctx, message); err != nil || state != "withdrawn" {
		t.Fatalf("withdrawn input = %q, %v", state, err)
	}
	if err := s.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("tool context was not cancelled")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if r, err := s.Prompt(ctx, "again", nil, nil); err != nil || r.Text != "next" {
		t.Fatal(r, err)
	}

	clone, err := s.Clone(ctx)
	if err != nil || clone.ID == s.ID {
		t.Fatalf("clone session: %v", err)
	}
	defer clone.Close()
	if state, err := clone.InputStatus(ctx, message); err != nil || state != "withdrawn" {
		t.Fatalf("cloned input = %q, %v", state, err)
	}
	branch, err := s.Fork(ctx, "", false)
	if err != nil || branch.ID == s.ID {
		t.Fatal(err)
	}
	if r, err := branch.Prompt(ctx, "choose", nil, nil); err != nil || r.Text != "answered" {
		t.Fatal(r, err)
	}
}
