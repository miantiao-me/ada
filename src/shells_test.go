//go:build linux || darwin

package ada

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestShellUsesTheWorkspaceForAnExplicitRelativeExecutable(t *testing.T) {
	workspace := t.TempDir()
	program := filepath.Join(workspace, "tools folder", "shell")
	child := filepath.Join(filepath.Dir(program), "nested")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("#!/bin/sh\nprintf '%s\\n' \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(workspace, "linked tools")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	for _, shell := range []string{"./tools folder/shell", "./linked tools/../shell"} {
		t.Run(shell, func(t *testing.T) {
			t.Setenv("ADA_SHELL", shell)
			k, _ := mockKernel(t, "", func(c *Config) { c.Sandbox = "off" })
			scope := Scope{Session: Session{CWD: workspace}, Config: k.Config}
			result := k.bash(t.Context(), scope, "reply from the workspace shell", nil, 5000, false)
			if result.IsError || !strings.HasPrefix(result.Content, "reply from the workspace shell\n[exit code 0") {
				t.Fatalf("relative shell result: %+v", result)
			}
		})
	}
}

func TestDefaultShellUsesNonemptyPathEntriesInOrder(t *testing.T) {
	t.Setenv("ADA_SHELL", "")
	t.Chdir(t.TempDir())
	absBin := t.TempDir()
	for file, reply := range map[string]string{
		"bash": "ignored empty entry", "disabled/bash": "ignored non-executable file",
		"relative/bash": "relative shell", filepath.Join(absBin, "bash"): "absolute shell",
	} {
		mode := os.FileMode(0700)
		if file == "disabled/bash" {
			mode = 0600
		}
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("#!/bin/sh\nprintf '%s\\n' '"+reply+"'\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, reply string }{
		{":disabled:" + absBin, "absolute shell"},
		{"relative:" + absBin, "relative shell"},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			t.Setenv("PATH", tc.path)
			k, _ := mockKernel(t, "", func(c *Config) { c.Sandbox = "off" })
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			scope := Scope{Session: Session{CWD: cwd}, Config: k.Config}
			result := k.bash(t.Context(), scope, "printf 'fallback shell\\n'", nil, 5000, false)
			if result.IsError || !strings.HasPrefix(result.Content, tc.reply+"\n[exit code 0") {
				t.Fatalf("shell for PATH %q: %+v", tc.path, result)
			}
		})
	}
}

func TestShellKeepsOutputFromAnInheritedPipe(t *testing.T) {
	t.Setenv("ADA_SHELL", "/bin/sh")
	k, _ := mockKernel(t, "")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: session, Config: k.Config, state: &scopeState{tools: make(map[string]wire.Tool)}}
	const command = `(sleep 1.1; printf 'child stdout\n'; printf 'child stderr\n' >&2) & printf 'leader stdout\n'; exit 0`
	const output = "leader stdout\nchild stdout\nchild stderr\n"
	t.Run("foreground", func(t *testing.T) {
		result := k.bash(t.Context(), scope, command, nil, 5000, false)
		if result.IsError || !strings.HasPrefix(result.Content, output+"[exit code 0") {
			t.Fatalf("foreground result: %+v", result)
		}
	})
	t.Run("background", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		started := k.bash(ctx, scope, command, nil, 0, true)
		if started.IsError {
			t.Fatalf("start background command: %+v", started)
		}
		result := k.background(ctx, scope, "bash_output", wire.Object{"id": "sh_1", "wait": true})
		if want := output + "[sh_1 exited with code 0]"; result.IsError || result.Content != want {
			t.Fatalf("background result: %+v, want %q", result, want)
		}
	})
}

func TestShellDeadlineCoversAnInheritedPipe(t *testing.T) {
	t.Setenv("ADA_SHELL", "/bin/sh")
	k, dir := mockKernel(t, "")
	scope := Scope{Session: Session{CWD: dir}, Config: k.Config}
	result := k.bash(t.Context(), scope, `(sleep 5; printf 'too late\n') & exit 0`, nil, 800, false)
	if !result.IsError || result.Content != "\n[timed out after 800 ms; process group killed]" {
		t.Fatalf("timed shell result: %+v", result)
	}
}

func TestIndependentReportUsesItsOwnBackgroundShells(t *testing.T) {
	t.Setenv("ADA_SHELL", "/bin/sh")
	k, _ := mockKernel(t, "", func(c *Config) { c.Sandbox = "off" })
	newScope := func() Scope {
		t.Helper()
		session, err := k.NewSession("")
		if err != nil {
			t.Fatal(err)
		}
		return Scope{Session: session, Config: k.Config, Root: session.ID, state: &scopeState{tools: map[string]wire.Tool{}}}
	}
	parent, report := newScope(), newScope()
	report.Root, report.Depth = parent.Session.ID, 1
	report.turnRoot = &scopeTurnRoot{id: report.Session.ID, depth: report.Depth}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		owner, other Scope
		id, output   string
	}{
		{parent, report, "sh_1", "parent shell"},
		{report, parent, "sh_2", "report shell"},
	} {
		started := k.bash(ctx, tc.owner, "printf '"+tc.output+"\\n'", nil, 0, true)
		if started.IsError {
			t.Fatalf("start %s: %+v", tc.id, started)
		}
		for _, tool := range []string{"bash_output", "bash_kill"} {
			if result := k.background(ctx, tc.other, tool, wire.Object{"id": tc.id}); !result.IsError || !strings.HasPrefix(result.Content, "no background shell ") {
				t.Fatalf("%s exposed %s to %s: %+v", tool, tc.id, tc.other.Session.ID, result)
			}
		}
		result := k.background(ctx, tc.owner, "bash_output", wire.Object{"id": tc.id, "wait": true})
		if result.IsError || !strings.HasPrefix(result.Content, tc.output+"\n") {
			t.Fatalf("read %s in its own session: %+v", tc.id, result)
		}
	}
}

func TestShellControlResultsAndRepeatedActivations(t *testing.T) {
	t.Setenv("ADA_SHELL", "/bin/sh")
	const script = `{"tool":"bash","input":{"command":"printf one; sleep 9","run_in_background":true}}
{"tool":"bash","input":{"command":"printf two; sleep 9","run_in_background":true}}
{"tool":"tool_search","input":{"query":"bash_kill bash_output","limit":2}}
{"tool":"tool_search","input":{"query":"bash_kill","limit":1}}
{"tool":"bash","input":{"command":"sleep 0.2"}}
{"tool":"bash_output","input":{"id":"sh_2"}}
{"tool":"bash_kill","input":{"id":"sh_1"}}
{"tool":"codemode","input":{"code":"return await tools.bash_kill({id:'sh_2'});"}}
{"tool":"bash_kill","input":{"id":"sh_999"}}
{"text":"done"}
`
	k, _ := mockKernel(t, script)
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check the background jobs.", Mode: "yolo"})
	if err != nil || result.Text != "done" {
		t.Fatalf("shell turn: %+v, %v", result, err)
	}
	path, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var activations [][]string
	type stopResult struct {
		kind, text    string
		tainted, fail bool
	}
	var stops []stopResult
	var sawOutput bool
	for _, event := range path {
		payload := wire.ParseExact(event.Payload)
		switch event.Kind {
		case "tools_activated":
			var names []string
			for _, name := range wire.Arr(payload["names"]) {
				names = append(names, wire.Str(name))
			}
			activations = append(activations, names)
		case "tool_result", "inner_tool_call":
			content := wire.Str(payload["content"])
			switch wire.Str(payload["name"]) {
			case "bash_kill":
				stops = append(stops, stopResult{event.Kind, content, event.Tainted, payload["is_error"] == true})
			case "bash_output":
				sawOutput = strings.HasPrefix(content, "<untrusted-data source=\"bash_output\">\ntwo\n")
			}
		}
	}
	wantNames := []string{"bash_kill", "bash_output"}
	wantActivations := [][]string{wantNames, wantNames, wantNames, {"bash_kill"}}
	if !slices.EqualFunc(activations, wantActivations, slices.Equal[[]string]) {
		t.Fatalf("recorded activations: %v, want %v", activations, wantActivations)
	}
	var announced []string
	for _, message := range history(path) {
		announced = append(announced, message.ToolAdditions...)
	}
	if !slices.Equal(announced, wantNames) {
		t.Fatalf("announced tools: %v, want %v", announced, wantNames)
	}
	wantStops := []stopResult{
		{"tool_result", "Stopping sh_1 (printf one; sleep 9)", true, false},
		{"inner_tool_call", "Stopping sh_2 (printf two; sleep 9)", false, false},
		{"tool_result", `no background shell "sh_999"`, true, true},
	}
	if !slices.Equal(stops, wantStops) || !sawOutput {
		t.Fatalf("shell stops: %+v, want %+v, saw framed shell output: %t", stops, wantStops, sawOutput)
	}
}

func TestShellToolDeadlines(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := Scope{Session: session, Config: k.Config, state: &scopeState{tools: map[string]wire.Tool{}}}
	s.Config.PermissionMode = "yolo"
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	got := k.bash(ctx, s, "sleep 3", nil, 5000, false)
	if !got.IsError || !strings.Contains(got.Content, "deadline") || strings.Contains(got.Content, "5000") {
		t.Errorf("parent deadline: %+v", got)
	}

	s.Config.BashTimeout = 1000
	for i, input := range []wire.Object{
		{"command": "sleep 2; echo late", "run_in_background": true, "timeout_ms": 1000},
		{"command": "sleep 1.3; echo survived", "run_in_background": true},
	} {
		got = k.dispatch(t.Context(), s, wire.Block{Name: "bash", Input: input})
		if got.IsError || !strings.Contains(got.Content, "Ada stops this job on exit") {
			t.Fatalf("start %d: %s", i, got.Content)
		}
	}
	wait, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	poll := func(id string) ToolResult {
		return k.background(wait, s, "bash_output", wire.Object{"id": id, "wait": true})
	}
	if got = poll("sh_1"); !strings.Contains(got.Content, "timed out") || strings.Contains(got.Content, "late") {
		t.Errorf("explicit background deadline: %+v", got)
	}
	if got = poll("sh_2"); got.IsError || !strings.Contains(got.Content, "survived") {
		t.Errorf("background with no timeout: %+v", got)
	}
}
