package sdk

import (
	"context"
	"os"
	"path/filepath"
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

	branch, err := s.Fork(ctx, "", false)
	if err != nil || branch.ID == s.ID {
		t.Fatal(err)
	}
	if r, err := branch.Prompt(ctx, "choose", nil, nil); err != nil || r.Text != "answered" {
		t.Fatal(r, err)
	}
}
