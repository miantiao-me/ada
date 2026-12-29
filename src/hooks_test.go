package ada

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestProjectHooksRememberTheExactCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	k, dir := mockKernel(t, "{\"text\":\"First.\"}\n{\"text\":\"Second.\"}\n", func(cfg *Config) {
		cfg.Titles = false
	})
	work := filepath.Join(dir, "work")
	const command = "echo 'literal * marker' >> hook.log"
	const changed = "echo 'literal other marker' >> hook.log"
	const multiline = "echo unapproved\necho unapproved >> hook.log"
	const grant = "hook(" + command + ")"
	user := struct {
		Titles bool                   `json:"titles"`
		Hooks  map[string][]ShellHook `json:"hooks"`
	}{Hooks: map[string][]ShellHook{
		"user_prompt": {{Command: "echo trusted >> hook.log"}},
	}}
	if err := writeJSONFile(filepath.Join(ConfigDir(), "config.json"), user); err != nil {
		t.Fatal(err)
	}
	project := struct {
		Hooks map[string][]ShellHook `json:"hooks"`
	}{Hooks: map[string][]ShellHook{
		"session_start": {{Command: command}},
		"user_prompt":   {{Command: command}, {Command: changed}, {Command: multiline}},
	}}
	if err := writeJSONFile(ProjectConfig(dir), project); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(ProjectConfig(work), map[string]any{
		"hooks": map[string][]string{"user_prompt": {"echo unexpected >> hook.log"}},
	}); err != nil {
		t.Fatal(err)
	}
	launchConfig, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	k.Config = launchConfig
	session, err := k.NewSession(work)
	if err != nil {
		t.Fatal(err)
	}
	requested := []string{}
	ctx := context.Background()
	result, err := k.Prompt(ctx, session.ID, Prompt{Mode: "ask", Text: "first", Approve: func(_ context.Context, ask Ask) Answer {
		requested = append(requested, ask.command)
		switch ask.command {
		case command:
			if ask.Tool != "hook" || !strings.HasPrefix(ask.Summary, "session_start hook (from .ada/config.json)") || !slices.Equal(ask.Rules, []string{grant}) {
				t.Errorf("unexpected approval for hook: %+v", ask)
			}
			return Always
		case multiline:
			if len(ask.Rules) != 0 {
				t.Errorf("multiline hook offered a reusable rule: %+v", ask)
			}
		}
		return Deny
	}})
	if err != nil || result.Text != "First." || !slices.Equal(requested, []string{command, changed, multiline}) {
		t.Fatalf("first prompt: %+v, %v, requests %v", result, err, requested)
	}
	// A new kernel only sees the saved rule, including in read-only mode.
	if err := writeJSONFile(ProjectConfig(work), project); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(work)
	if err != nil || !slices.Equal(cfg.Permissions.Allow, []string{grant}) {
		t.Fatalf("saved rules = %v, error = %v", cfg.Permissions.Allow, err)
	}
	reopened, err := Open(work, filepath.Join(dir, "reopened.db"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	session, err = reopened.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err = reopened.Prompt(ctx, session.ID, Prompt{Mode: "read-only", Text: "reopened", Approve: func(_ context.Context, ask Ask) Answer {
		t.Errorf("read-only prompt requested approval: %+v", ask)
		return Deny
	}})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("reopened prompt: %+v, %v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(work, "hook.log"))
	if err != nil || string(data) != "literal * marker\ntrusted\nliteral * marker\nliteral * marker\ntrusted\nliteral * marker\n" {
		t.Fatalf("hooks that ran: %q, %v", data, err)
	}
}

func TestShellHookConfigFormatsAndTimeouts(t *testing.T) {
	var cfg Config
	data := `{"hooks":{"user_prompt":["echo short",{"command":"echo fast","timeout_ms":25},{"command":"echo slow","timeout_ms":9999999}]}}`
	if err := json.Unmarshal([]byte(data), &cfg); err != nil {
		t.Fatal(err)
	}
	want := []ShellHook{{Command: "echo short", Timeout: 60_000}, {Command: "echo fast", Timeout: 1_000}, {Command: "echo slow", Timeout: 1_800_000}}
	if got := cfg.Hooks["user_prompt"]; !slices.Equal(got, want) {
		t.Fatalf("hooks = %+v, want %+v", got, want)
	}
	for _, tc := range []struct{ config, message string }{
		{`{"hooks":[]}`, "hooks must be an object keyed by event"},
		{`{"hooks":{"unknown":[]}}`, "unknown hook event"},
		{`{"hooks":{"stop":"echo end"}}`, "hooks.stop must be a list"},
		{`{"hooks":{"stop":[{}]}}`, "hooks.stop: every hook needs a command"},
	} {
		if err := json.Unmarshal([]byte(tc.config), &cfg); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("config %s returned %v, want %q", tc.config, err, tc.message)
		}
	}
}

func TestShellHookAnswersKeepExactJSONAndPlainText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	t.Setenv("ADA_SHELL", "/bin/sh")
	scope := Scope{Config: Config{Network: true, Sandbox: "off"}, Session: Session{CWD: t.TempDir()}}
	const exact = `{"input":{"tickets":[9007199254740993,-9007199254740993]}}`
	const duplicate = `{"input":{"path":"first.txt","path":"second.txt"}}`
	const plain = "\u00a0" + `{"block":"fixture text"}` + "\u00a0"
	for _, tc := range []struct {
		name, event, stdout, answer, notice string
	}{
		{"replacement input", "before_tool", exact, exact, ""},
		{"duplicate keys", "before_tool", duplicate, "null", duplicate},
		{"non-JSON whitespace stays in context", "user_prompt", plain, wire.JSON(wire.Object{"context": plain}), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook := ShellHook{Command: "printf '%s\\n' '" + tc.stdout + "'"}
			answer, notice, err := runHook(t.Context(), scope, hook, tc.event, "", wire.Object{})
			if err != nil || wire.JSON(answer) != tc.answer || notice != tc.notice {
				t.Fatalf("hook answer = %s, notice = %q, error = %v", wire.JSON(answer), notice, err)
			}
		})
	}
}

func TestPluginHooksFollowTheTurnLifecycle(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"original.txt","content":"sample"}}
{"text":"Provisional."}
{"text":"Final."}
{"text":"Second turn."}
`, func(c *Config) { c.Model = "anthropic/claude-opus-5-5" })
	plugin := filepath.Join(dir, "hooks.js")
	err := os.WriteFile(plugin, []byte(`
let approval = false;
ada.on("session_start", ({source}) => ({context: "start-" + source}));
ada.on("user_prompt", async ({text, session_id}) => {
  if (text === "blocked") {
    await ada.tools.call("read", {path: "approved.txt"}, {session_id});
    return {block: "prompt declined"};
  }
  return {context: "prompt-" + text};
});
ada.on("before_model", ({messages, session_id}) => session_id ? {
  messages: [...messages, {role: "user", content: [
    {type:"text", text:"model-patch", cache_control:{type:"ephemeral", ttl:"1h"}},
    {type:"document", title:"Fixture", context:"Evidence from the hook", citations:{enabled:true},
      source:{type:"text", media_type:"text/plain", data:"example"}, _fixture:"private"}
  ]}]
} : undefined);
ada.on("before_model", ({messages}) => messages.at(-1).content[0].text === "model-patch" ? {
  messages: [...messages, {role:"user", content:[{type:"text", text:"model-chain"}]}]
} : undefined);
ada.on("before_tool", ({name, input, origin}) => name === "write" && origin === "loop"
  ? {input: {...input, path: "intermediate.txt"}} : undefined);
ada.on("before_tool", ({input}) => input.path === "intermediate.txt" ? {input: {...input, path: "approved.txt"}} : undefined);
ada.on("notification", ({kind, message}) => {
  if (kind === "approval") approval = message.includes("approved.txt");
  if (kind === "turn_end") throw Error("observed turn-end notification");
});
ada.on("after_tool", ({name}) => name === "write" && approval ? {content: "observed approval notification"} : undefined);
ada.on("after_tool", ({content}) => content === "observed approval notification" ? {append: "tool-chain"} : undefined);
ada.on("stop", ({last_message, stop_hook_active}) => !stop_hook_active && last_message === "Provisional."
  ? {continue: "stop-feedback"} : undefined);
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var requests int
	var writeCallID string
	turnEnd := make(chan struct{}, 1)
	ctx := context.Background()
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "one", Mode: "ask", Approve: func(_ context.Context, ask Ask) Answer {
		requests++
		if ask.Tool != "write" || !strings.Contains(ask.Summary, "approved.txt") || writeCallID != "" {
			t.Errorf("approval did not see the final path: %+v", ask)
		}
		writeCallID = ask.ToolID
		return Allow
	}, Emit: func(update Update) {
		if update.Kind == "tool_call" && update.ToolName == "write" {
			var input struct{ Path string }
			if err := json.Unmarshal([]byte(update.Raw), &input); err != nil ||
				input.Path != "approved.txt" || update.Text != input.Path || writeCallID == "" || update.ToolID != writeCallID {
				t.Errorf("write preview did not use the approved call: %+v", update)
			}
			if _, err := os.Stat(filepath.Join(dir, "approved.txt")); !os.IsNotExist(err) {
				t.Errorf("write preview was sent after the file changed: %v", err)
			}
		}
		if update.Kind == "tool_result" && update.ToolName == "write" &&
			update.Text != "observed approval notification\n[after_tool hook]\ntool-chain" {
			t.Errorf("unexpected write result: %q", update.Text)
		}
		if strings.Contains(update.Text, "observed turn-end notification") {
			select {
			case turnEnd <- struct{}{}:
			default:
			}
		}
	}})
	if err != nil || result.Text != "Final." || requests != 1 {
		t.Fatalf("result=%+v error=%v approvals=%d", result, err, requests)
	}
	select {
	case <-turnEnd:
	case <-time.After(3 * time.Second):
		t.Fatal("turn-end notification did not run")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "approved.txt")); err != nil || string(data) != "sample" {
		t.Fatalf("rewritten write: %q, %v", data, err)
	}
	prior, err := k.Store.Session(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "blocked"}); err == nil || result.Stop != "blocked" || result.Steps != 1 {
		t.Fatalf("blocked prompt: %+v, %v", result, err)
	}
	current, err := k.Store.Session(session.ID)
	if err != nil || current.Head != prior.Head || current.Events <= prior.Events {
		t.Fatalf("blocked prompt and its hook events should leave the active branch: %+v, %v", current, err)
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "two"}); err != nil || result.Text != "Second turn." {
		t.Fatalf("second turn: %+v, %v", result, err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 || strings.Contains(string(data), "prompt-blocked") {
		t.Fatalf("expected only four model calls, got %d", len(lines))
	}
	for _, want := range []string{"start-resume", "prompt-one", "model-chain", "observed approval notification", "tool-chain", "stop-feedback", "prompt-two",
		`"cache_control":{"ttl":"1h","type":"ephemeral"}`, `"citations":{"enabled":true}`, `"context":"Evidence from the hook"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("model did not receive %q", want)
		}
	}
	if strings.Contains(string(data), `"_fixture"`) {
		t.Fatal("a private content block field reached the model")
	}
	if got := strings.Count(lines[3], "start-resume"); got != 1 {
		t.Fatalf("startup context appeared %d times in the resumed history, want once", got)
	}
}

func TestSessionStartDoesNotRepeatWhenContinuingChild(t *testing.T) {
	for _, mode := range []string{"fresh", "fork"} {
		t.Run(mode, func(t *testing.T) {
			fixture := `{"tool":"agent","input":{"profile":"general","task":"Read the fixture.","context":"` + mode + `"}}
{"agent":"general","text":"Child reply."}
{"text":"Parent reply."}
{"text":"Direct child reply."}
`
			k, dir := mockKernel(t, fixture, func(c *Config) { c.Titles = false })
			plugin := filepath.Join(dir, "hooks.js")
			writeConfigFixture(t, plugin, `ada.on("session_start", () => ({context: "Session-start fixture"}));`)
			k.PluginPaths = []string{plugin}
			parent, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Delegate the fixture."}); err != nil || result.Text != "Parent reply." {
				t.Fatalf("parent prompt: %+v, %v", result, err)
			}
			children, err := k.Store.Children(parent.ID)
			if err != nil || len(children) != 1 || k.LastReport(children[0].ID) != "Child reply." {
				t.Fatalf("parent did not run one child: %v, %v", children, err)
			}
			child := children[0].ID
			if result, err := k.Prompt(ctx, child, Prompt{Text: "Continue directly."}); err != nil || result.Text != "Direct child reply." {
				t.Fatalf("direct child prompt: %+v, %v", result, err)
			}
			countHooks := func(id string) int {
				t.Helper()
				events, err := k.Store.Events(id, false)
				if err != nil {
					t.Fatal(err)
				}
				count := 0
				for _, e := range events {
					if e.Kind == "context" && wire.ParseExact(e.Payload)["source"] == "session_start" {
						count++
					}
				}
				return count
			}
			if parentHooks, childHooks := countHooks(parent.ID), countHooks(child); parentHooks != 1 || childHooks != 0 {
				t.Fatalf("session-start hook events: parent = %d, child = %d", parentHooks, childHooks)
			}
		})
	}
}

func TestBlockedPromptRetainsStartupContextOnItsBranch(t *testing.T) {
	k, dir := mockKernel(t, "{\"text\":\"Allowed reply.\"}\n", func(c *Config) { c.Titles = false })
	plugin := filepath.Join(dir, "hooks.js")
	writeConfigFixture(t, plugin, `
ada.on("session_start", ({source}) => ({context: "startup-" + source}));
ada.on("user_prompt", ({text}) => text === "blocked"
  ? {deny: "tool declined", block: "prompt declined"} : {context: "allowed context"});
`)
	k.PluginPaths = []string{plugin}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := k.Store.Append(ctx, session.ID, "user", wire.Object{"text": "Seed prompt."}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	prior, err := k.Store.Append(ctx, session.ID, "assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Seed reply."}}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "blocked"}); err == nil ||
		!strings.Contains(err.Error(), "prompt declined") || result.Stop != "blocked" {
		t.Fatalf("blocked prompt: %+v, %v", result, err)
	}
	current, err := k.Store.Session(session.ID)
	if err != nil || current.Head != prior.ID {
		t.Fatalf("expected the head to return to %s, got %s (%v)", prior.ID, current.Head, err)
	}
	events, err := k.Store.Events(session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	parent := prior.ID
	for _, kind := range []string{"user", "plugin_load", "context"} {
		index := slices.IndexFunc(events, func(event Event) bool { return event.Parent == parent && event.Kind == kind })
		if index < 0 {
			t.Fatalf("blocked branch has no %s under %s", kind, parent)
		}
		event := events[index]
		parent = event.ID
		if kind == "context" {
			payload := wire.Parse(string(event.Payload))
			if payload["source"] != "session_start" || !strings.Contains(wire.Str(payload["text"]), "startup-resume") {
				t.Fatalf("wrong startup context: %s", event.Payload)
			}
		}
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "allowed"}); err != nil || result.Text != "Allowed reply." {
		t.Fatalf("allowed prompt: %+v, %v", result, err)
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	request := strings.TrimSpace(string(record))
	if strings.ContainsAny(request, "\r\n") || strings.Contains(request, "startup-resume") ||
		strings.Contains(request, `"blocked"`) || !strings.Contains(request, "allowed context") {
		t.Fatalf("expected one request containing only the allowed prompt and context on the current branch: %s", request)
	}
}

func TestNotificationHooksDoNotHoldApprovalOrResult(t *testing.T) {
	t.Run("shell", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture uses a POSIX shell")
		}
		verifyNotificationHooks(t, "notification hook: ", func(k *Kernel, dir string) func() {
			k.Config.Hooks = map[string][]ShellHook{"notification": {{
				Command: `kind=approval
if [ "$ADA_MESSAGE" = end_turn ]; then kind=turn_end; fi
while [ ! -f release-notifications ]; do sleep 0.02; done
printf '%s' "$kind"`,
				Timeout: 7000,
			}}}
			return func() {
				if err := os.WriteFile(filepath.Join(dir, "release-notifications"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
	t.Run("plugin", func(t *testing.T) {
		verifyNotificationHooks(t, "notification plugin hook failed: Error: ", func(k *Kernel, dir string) func() {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-gate:
					w.WriteHeader(http.StatusNoContent)
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(release)
			k.Config.Plugins = map[string]PluginConfig{"notify": {Net: []string{"127.0.0.1"}}}
			path := filepath.Join(dir, "notify.js")
			src := fmt.Sprintf(`ada.on("notification", async ({kind}) => {
  const response = await ada.fetch(%q);
  if (response.status === 204) throw Error(kind);
});`, server.URL)
			if err := os.WriteFile(path, []byte(src), 0600); err != nil {
				t.Fatal(err)
			}
			k.PluginPaths = []string{path}
			return release
		})
	})
}

func verifyNotificationHooks(t *testing.T, prefix string, setup func(*Kernel, string) func()) {
	t.Helper()
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"approved.txt","content":"fixture"}}
{"text":"Done."}
`)
	release := setup(k, dir)
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	approval := make(chan Ask, 1)
	notices := make(chan string, 2)
	results, err := k.Start(ctx, session.ID, Prompt{
		Text: "Write the fixture", Mode: "ask",
		Approve: func(_ context.Context, ask Ask) Answer {
			approval <- ask
			return Allow
		},
		Emit: func(update Update) {
			if strings.HasPrefix(update.Text, "notification ") {
				if update.Kind != "notice" || update.IsError {
					t.Errorf("notification should be informational: %+v", update)
				}
				notices <- update.Text
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ask := <-approval:
		if ask.Tool != "write" {
			t.Fatalf("unexpected approval: %+v", ask)
		}
	case <-ctx.Done():
		t.Fatal("notification delayed the approval")
	}
	select {
	case result := <-results:
		if result.Text != "Done." || result.IsError {
			t.Fatalf("unexpected result: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("notification delayed the result")
	}
	release()
	seen := map[string]bool{}
	for range 2 {
		select {
		case notice := <-notices:
			message, ok := strings.CutPrefix(notice, prefix)
			if !ok {
				t.Fatalf("unexpected notification: %s", notice)
			}
			seen[message] = true
		case <-ctx.Done():
			t.Fatalf("notification did not finish after the turn: %v", seen)
		}
	}
	if !seen["approval"] || !seen["turn_end"] {
		t.Fatalf("unexpected notifications: %v", seen)
	}
}

func TestTurnEndHooksRunAfterCancellation(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Interrupted.","delay_ms":30000,"tool":"read","input":{"path":"pending.txt"}}`+"\n",
		func(c *Config) { c.Titles = false })
	plugin := filepath.Join(dir, "notify.js")
	writeConfigFixture(t, plugin, `ada.on("notification", ({kind, message}) => {
  throw Error(kind + ":" + message);
});`)
	k.PluginPaths = []string{plugin}
	want := []string{"notification plugin hook failed: Error: turn_end:cancelled"}
	if runtime.GOOS != "windows" {
		k.Config.Hooks = ShellHooks{"notification": {{Command: `printf '%s:%s' "$ADA_HOOK_EVENT" "$ADA_MESSAGE"`}}}
		want = append(want, "notification hook: notification:cancelled")
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	notices := make(chan Update, len(want))
	result, err := k.Prompt(ctx, session.ID, Prompt{
		Text: "Cancel this turn.",
		Emit: func(update Update) {
			if update.Kind == "text" && !k.Cancel(session.ID) {
				t.Error("the streaming turn could not be cancelled")
			}
			if update.Kind == "notice" && strings.HasPrefix(update.Text, "notification ") {
				notices <- update
			}
		},
	})
	if err != nil || result.Stop != "cancelled" {
		t.Fatalf("cancelled turn = %+v, %v", result, err)
	}
	for _, message := range want {
		select {
		case update := <-notices:
			if update.SessionID != session.ID || update.Text != message {
				t.Errorf("notification = %+v, want %q for %s", update, message, session.ID)
			}
		case <-ctx.Done():
			t.Fatalf("cancelled turn did not deliver %q", message)
		}
	}
}

func TestStopHooksRunOnlyWhenTheTurnCanContinue(t *testing.T) {
	const final = `{"text":"Done."}` + "\n"
	tests := []struct {
		name, responses, reason string
		maxSteps, steps         int
		nudged                  bool
	}{
		{"final step", final, "end_turn", 1, 1, false},
		{"provider stop sequence", `{"text":"Done.","stop_reason":"stop_sequence"}` + "\n", "stop_sequence", 2, 1, false},
		{"empty response at the limit", "{}\n", "end_turn", 1, 1, false},
		{"reasoning without an answer", `{"content":[{"type":"thinking","thinking":"internal"}]}` + "\n" + final, "end_turn", 2, 2, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, test.responses, func(cfg *Config) {
				cfg.MaxSteps = test.maxSteps
				cfg.Hooks = map[string][]ShellHook{"stop": {{Command: "echo ran > stop-hook-ran"}}}
			})
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			s, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			result, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "Fixture turn", Mode: "yolo"})
			if err != nil || result.Stop != test.reason || result.Steps != test.steps {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "stop-hook-ran")); !os.IsNotExist(err) {
				t.Fatalf("stop hook should have been skipped: %v", err)
			}
			record, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			if nudged := strings.Contains(string(record), `<harness-note>\nYour last response was empty.`); nudged != test.nudged {
				t.Fatalf("empty-response nudge=%t, want %t", nudged, test.nudged)
			}
		})
	}
}

func TestStopHookFeedbackMergesWithThePreviousUserMessage(t *testing.T) {
	k, dir := mockKernel(t, "{}\n{}\n{\"text\":\"Done.\"}\n", func(c *Config) {
		c.Model = "anthropic/claude-opus-5-5"
		c.Titles = false
	})
	plugin := filepath.Join(dir, "hooks.js")
	writeConfigFixture(t, plugin, `ada.on("stop", ({stop_hook_active}) => !stop_hook_active
  ? {continue: "Review the result."} : undefined);`)
	k.PluginPaths = []string{plugin}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Fixture prompt."})
	if err != nil || result.Text != "Done." {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(record)), "\n")
	if len(requests) != 3 {
		t.Fatalf("expected three model requests, got %d", len(requests))
	}
	messages := wire.Arr(wire.Parse(requests[2])["messages"])
	if len(messages) != 1 || wire.Obj(messages[0])["role"] != "user" {
		t.Fatalf("expected one user message, got %s", wire.JSON(messages))
	}
	content := wire.Arr(wire.Obj(messages[0])["content"])
	want := []string{"Fixture prompt.", "Your last response was empty.", "Review the result."}
	if len(content) != len(want) {
		t.Fatalf("expected the prompt, nudge and feedback, got %s", wire.JSON(content))
	}
	for i, text := range want {
		if !strings.Contains(wire.Str(wire.Obj(content[i])["text"]), text) {
			t.Fatalf("content block %d should contain %q, got %s", i, text, wire.JSON(content[i]))
		}
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "context" && wire.Str(wire.Parse(string(event.Payload))["source"]) == "stop" {
			const prefix = `{"text":"<stop-hook-feedback>\nReview the result.`
			if !strings.HasPrefix(string(event.Payload), prefix) || !strings.HasPrefix(EventSummary(event), prefix) {
				t.Fatalf("stop hook payload = %s, preview = %s", event.Payload, EventSummary(event))
			}
			return
		}
	}
	t.Fatal("turn did not record the stop hook feedback")
}

func TestHookInheritedPipes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	t.Setenv("ADA_SHELL", "/bin/sh")
	for _, tc := range []string{"timeout", "cancel", "completed", "detached"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			s := Scope{Config: Config{Network: true, Sandbox: "off"}, Session: Session{CWD: dir}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hook := ShellHook{Command: `(sleep 0.45; touch late) & exit 0`, Timeout: 150}
			var input wire.Object
			switch tc {
			case "cancel":
				// Only the input pipe stays open. Fill it to block the writer.
				hook.Command = `exec 3<&0; (sleep 0.45; touch late) <&3 >/dev/null 2>&1 & exit 0`
				input = wire.Object{"text": strings.Repeat("x", 1<<20)}
				hook.Timeout = 5000
				timer := time.AfterFunc(150*time.Millisecond, cancel)
				defer timer.Stop()
			case "completed":
				// Honor the hook deadline even when a child takes over a second
				// to deliver its decision after the shell exits.
				hook.Command = `(sleep 1.1; echo 'blocked by child' >&2) & exit 2`
				hook.Timeout = 5000
			case "detached":
				hook.Command = `(sleep 0.45; touch late) </dev/null >/dev/null 2>&1 & exit 0`
			}
			answer, _, err := runHook(ctx, s, hook, "before_tool", "write", input)
			switch tc {
			case "timeout":
				if err != nil || answer["deny"] != "before_tool hook timed out" {
					t.Fatalf("deadline: %v, %v", answer, err)
				}
			case "cancel":
				if err != context.Canceled {
					t.Fatalf("cancellation: %v, %v", answer, err)
				}
			case "completed":
				if err != nil || answer["deny"] != "blocked by child" {
					t.Fatalf("inherited stderr: %v, %v", answer, err)
				}
				return
			case "detached":
				if err != nil || answer != nil {
					t.Fatalf("detached command: %v, %v", answer, err)
				}
			}
			time.Sleep(550 * time.Millisecond)
			_, err = os.Stat(filepath.Join(dir, "late"))
			if tc == "detached" && err != nil || tc != "detached" && !os.IsNotExist(err) {
				t.Fatalf("unexpected child side effect after %s: %v", tc, err)
			}
		})
	}
}

func TestBeforeToolDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"blocked","content":"unexpected"}}
{"text":"Done."}`, func(c *Config) {
		c.Hooks = ShellHooks{"before_tool": {{Command: "sleep 3; exit 2", Timeout: 150}}}
	})
	_, requests := runProfile(t, k, dir, "coding")
	if _, err := os.Stat(filepath.Join(dir, "blocked")); !os.IsNotExist(err) {
		t.Fatal("tool ran after its policy hook timed out", err)
	}
	if !strings.Contains(wire.JSON(requests[len(requests)-1]["messages"]), "timed out") {
		t.Fatal("model did not receive the timeout reason")
	}
}
