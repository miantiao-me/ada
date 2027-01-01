package ada

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

func TestPluginTurnWithOnlyAnIntervalReportsStallToTheTerminal(t *testing.T) {
	for _, test := range []struct {
		name     string
		schedule NotificationSchedule
		terminal bool
		timeout  bool
		await    string
		nested   bool
		stalled  bool
	}{
		{name: "line", schedule: NotificationsDuringTurns, terminal: true, stalled: true},
		{name: "nested plugin tool", schedule: NotificationsDuringTurns, terminal: true, nested: true, stalled: true},
		{name: "server", schedule: NotificationsContinuous},
		{name: "stall reporting disabled", schedule: NotificationsDuringTurns},
		{name: "pending one-shot in another plugin", schedule: NotificationsDuringTurns, terminal: true, timeout: true},
		{name: "pending host operation", schedule: NotificationsDuringTurns, terminal: true, await: `await ada.llm.complete({prompt: "Use the local fixture."});`},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := `{"tool":"timer_probe","input":{}}
{"agent":"plugin","text":"Host finished.","delay_ms":250}
{"text":"Turn finished."}
`
			k, dir := mockKernel(t, fixture, func(cfg *Config) { cfg.Titles = false })
			k.notificationSchedule = test.schedule
			k.reportTerminalStalls = test.terminal
			plugin := filepath.Join(dir, "fixture.js")
			script := `
const probe = async () => {
  const result = new Promise(done => {
    let ticks = 0;
    const timer = setInterval(() => {
      if (++ticks === 3) { clearInterval(timer); done("interval completed"); }
    }, 10);
  });
  ` + test.await + `
  return result;
};
`
			if test.nested {
				script += `
ada.registerTool({name: "inner_probe"}, probe);
ada.registerTool({name: "timer_probe"}, async (_, {session_id}) =>
  (await ada.tools.call("inner_probe", {}, {session_id})).content);
`
			} else {
				script += `ada.registerTool({name: "timer_probe"}, probe);`
			}
			writeConfigFixture(t, plugin, script)
			k.PluginPaths = []string{plugin}
			if test.timeout {
				guard := filepath.Join(dir, "guard.js")
				writeConfigFixture(t, guard, `setTimeout(() => {}, 2000);`)
				k.PluginPaths = append(k.PluginPaths, guard)
			}
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			observed := make(chan string, 8)
			r, err := k.Prompt(ctx, session.ID, Prompt{Text: "Run the timer fixture.", Emit: func(u Update) {
				if u.Kind == "turn_end" || u.Kind == "tool_result" && u.ToolName == "timer_probe" {
					observed <- u.Kind + " " + u.Text
				}
			}, Done: func(r Result) { observed <- "result " + r.Stop }})
			if r.Text != "Turn finished." {
				t.Fatalf("the terminal result lost the completed turn: %+v", r)
			}
			var order []string
			for len(observed) > 0 {
				order = append(order, <-observed)
			}
			tool := "tool_result <untrusted-data source=\"timer_probe\">\ninterval completed\n</untrusted-data>"
			want := []string{tool, "turn_end end_turn", "result end_turn"}
			if test.stalled {
				if err == nil || r.Error != "the turn stalled (an awaited operation can never settle)" || r.Steps != 0 || r.Usage != (Usage{}) {
					t.Fatalf("terminal result = %+v, %v", r, err)
				}
				want = []string{"result error", tool, "turn_end end_turn"}
			} else if err != nil || r.Stop != "end_turn" || r.Steps != 2 {
				t.Fatalf("turn = %+v, %v", r, err)
			}
			if !slices.Equal(order, want) {
				t.Fatalf("updates = %q, want %q", order, want)
			}
		})
	}
}

func TestDaemonPluginIntervalUsesTheDeadlineWhenNoOtherWorkIsPending(t *testing.T) {
	for _, test := range []struct {
		name    string
		await   string
		timeout bool
		nested  bool
		poll    bool
	}{
		{name: "interval only"},
		{name: "nested plugin tool", nested: true},
		{name: "timeout in another plugin", timeout: true, poll: true},
		{name: "pending host request", await: `await ada.llm.complete({prompt: "Use the local fixture."});`, poll: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, `{"tool":"timer_probe","input":{}}
{"agent":"plugin","text":"Host finished.","delay_ms":250}
{"text":"Done."}
`, func(cfg *Config) { cfg.Titles = false })
			plugin := filepath.Join(dir, "fixture.js")
			script := `
const probe = async () => {
  const start = performance.now();
  const ticks = [];
  const result = new Promise(done => {
    const timer = setInterval(() => {
      ticks.push(performance.now() - start);
      if (ticks.length === 3) { clearInterval(timer); done(JSON.stringify(ticks)); }
    }, 10);
  });
  ` + test.await + `
  return result;
};
`
			if test.nested {
				script += `
ada.registerTool({name: "inner_probe"}, probe);
ada.registerTool({name: "timer_probe"}, async (_, {session_id}) =>
  (await ada.tools.call("inner_probe", {}, {session_id})).content);
`
			} else {
				script += `ada.registerTool({name: "timer_probe"}, probe);`
			}
			writeConfigFixture(t, plugin, script)
			k.PluginPaths = []string{plugin}
			if test.timeout {
				guard := filepath.Join(dir, "guard.js")
				writeConfigFixture(t, guard, `setTimeout(() => {}, 1000);`)
				k.PluginPaths = append(k.PluginPaths, guard)
			}
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			var result string
			p := Prompt{Text: "Run the timer fixture.", Emit: func(u Update) {
				if u.Kind == "tool_result" && u.ToolName == "timer_probe" {
					result = u.Text
				}
			}}
			r, err := k.Prompt(t.Context(), session.ID, p)
			if err != nil || r.Text != "Done." {
				t.Fatalf("turn = %+v, %v", r, err)
			}
			payload := strings.TrimSuffix(strings.TrimPrefix(result, "<untrusted-data source=\"timer_probe\">\n"), "\n</untrusted-data>")
			var ticks []float64
			if err := json.Unmarshal([]byte(payload), &ticks); err != nil || len(ticks) != 3 {
				t.Fatalf("timer result = %q, want three interval times", result)
			}
			if test.poll && ticks[2] < 140 || !test.poll && ticks[2] > 125 {
				t.Errorf("timer times = %v ms, polling = %v", ticks, test.poll)
			}
		})
	}
}

func TestPluginLifecycleOnRemoval(t *testing.T) {
	k, dir := mockKernel(t, "")
	plugin := filepath.Join(dir, "lifecycle.js")
	writeConfigFixture(t, plugin, `
ada.on("plugin_load", () => ada.log("loaded"));
ada.on("plugin_unload", () => ada.log("unloaded"));
`)
	var mu sync.Mutex
	var got []string
	unsubscribe := k.SubscribeNotices(func(u Update) {
		if strings.HasPrefix(u.Text, "lifecycle: ") {
			mu.Lock()
			got = append(got, u.Text)
			mu.Unlock()
		}
	})
	defer unsubscribe()
	k.PluginPaths = []string{plugin}
	k.StartPlugins(t.Context())
	k.PluginPaths = nil
	if err := k.ReloadPlugins(t.Context(), "", io.Discard); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"lifecycle: loaded", "lifecycle: unloaded"}) {
		t.Fatalf("plugin lifecycle notices %q", got)
	}
}

func TestReloadRunsTimersOnlyForActivePlugins(t *testing.T) {
	k, dir := mockKernel(t, "")
	plugin := filepath.Join(dir, "fixture.js")
	last := filepath.Join(dir, "last.js")
	writeConfigFixture(t, plugin, `
ada.registerTool({name: "arm_timer"}, () => {
  setTimeout(() => ada.log("old timer"), 1);
});
`)
	writeConfigFixture(t, last, "// Last plugin in the load order.")
	k.PluginPaths = []string{plugin, last}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	k.StartPlugins(ctx)
	old := k.pluginSet.Load().snapshot()[0]

	loading, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	oldTimer, newTimer := make(chan struct{}, 1), make(chan struct{}, 1)
	unsubscribe := k.Subscribe(func(u Update) {
		switch u.Text {
		case "last: replacement loading":
			close(loading)
			<-resume
		case "fixture: old timer":
			oldTimer <- struct{}{}
		case "fixture: new timer":
			newTimer <- struct{}{}
		}
	})
	defer unsubscribe()
	writeConfigFixture(t, plugin, `setTimeout(() => ada.log("new timer"), 1);`)
	writeConfigFixture(t, last, `ada.log("replacement loading");`)
	done := make(chan error, 1)
	go func() { done <- k.ReloadPlugins(ctx, "", io.Discard) }()
	select {
	case <-loading:
	case <-ctx.Done():
		t.Fatal("replacement plugin did not start loading")
	}

	if _, err := old.Invoke(ctx, nil, "arm_timer", nil, nil); err != nil {
		t.Fatal(err)
	}
	// The guest timer uses its own monotonic clock. Drain it while the
	// replacement is still blocked, even if the runtime's wakeup is late.
	time.Sleep(10 * time.Millisecond)
	old.RunPendingTimers(ctx)
	select {
	case <-oldTimer:
		t.Error("the retiring plugin ran a timer during reload")
	default:
	}
	var ranDuringLoad bool
	select {
	case <-newTimer:
		ranDuringLoad = true
		t.Error("the replacement ran a timer before all plugins loaded")
	default:
	}

	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("plugin reload did not finish")
	}
	if !ranDuringLoad {
		select {
		case <-newTimer:
		case <-ctx.Done():
			t.Fatal("the replacement plugin did not run its timer")
		}
	}
}

func TestPluginToolsAndHooksCanAwaitLongModelCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, dir := mockKernel(t, `{"agent":"plugin","text":"long hook context","delay_ms":124000}
{"tool":"wait_for_result","input":{}}
{"agent":"plugin","text":"long tool result","delay_ms":124000}
{"text":"Done."}
`, func(cfg *Config) {
			cfg.Model, cfg.Titles = "anthropic/claude-opus-5-5", false
		})
		plugin := filepath.Join(dir, "wait.js")
		writeConfigFixture(t, plugin, `
ada.on("user_prompt", async ({session_id}) => {
  const result = await ada.llm.complete({prompt: "Provide context.", session_id});
  return {context: result.text};
});
ada.registerTool({name: "wait_for_result"}, async (_, {session_id}) => {
  const result = await ada.llm.complete({prompt: "Check the result.", session_id});
  return result.text;
});
`)
		k.PluginPaths = []string{plugin}
		k.llm.record = filepath.Join(dir, "requests.jsonl")
		session, err := k.NewSession("")
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check the fixture."})
		if err != nil || result.Text != "Done." {
			t.Fatalf("turn result = %+v, %v", result, err)
		}
		if elapsed := time.Since(started); elapsed < 248*time.Second {
			t.Errorf("turn finished after %v, before both model calls settled", elapsed)
		}
		record, err := os.ReadFile(k.llm.record)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"long hook context", "long tool result"} {
			if !strings.Contains(string(record), want) {
				t.Errorf("model requests did not include %q", want)
			}
		}
	})
}

func TestPluginLoadReportsSyntaxErrorLocation(t *testing.T) {
	k, dir := mockKernel(t, "")
	plugin := filepath.Join(dir, "invalid.js")
	if err := os.WriteFile(plugin, []byte("// First line.\n\u0085"), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	notices := k.StartPlugins(t.Context())
	want := "plugin invalid failed to load: invalid:2:1: SyntaxError:"
	if !slices.ContainsFunc(notices, func(u Update) bool {
		return u.Kind == "error" && u.IsError && strings.HasPrefix(u.Text, want)
	}) {
		t.Fatalf("plugin notices = %+v, want %q", notices, want)
	}
}

func TestPluginSourceReadLimitsAndDirectoryErrors(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Done."}`+"\n", func(cfg *Config) { cfg.Titles = false })
	const limit = 16 << 20
	const script = `ada.registerTool({name:"fixture",description:"From the loaded plugin"}, () => "ok");` + "\n//"
	contents := []byte(script + strings.Repeat(" ", limit-len(script)+1))
	for _, size := range []int{limit - 1, limit, limit + 1} {
		path := filepath.Join(dir, fmt.Sprintf("plugin-%d.js", size))
		if err := os.WriteFile(path, contents[:size], 0600); err != nil {
			t.Fatal(err)
		}
		k.PluginPaths = append(k.PluginPaths, path)
	}
	folder := filepath.Join(dir, "folder.js")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = append(k.PluginPaths, folder)
	var failures []string
	for _, update := range k.StartPlugins(t.Context()) {
		if update.Kind == "error" {
			failures = append(failures, update.Text)
		}
	}
	want := []string{
		"cannot read plugin " + k.PluginPaths[1] + ": StreamTooLong",
		"cannot read plugin " + k.PluginPaths[2] + ": StreamTooLong",
		"cannot read plugin " + folder + ": IsDir",
	}
	if !slices.Equal(failures, want) {
		t.Fatalf("plugin load errors = %q, want %q", failures, want)
	}
	var list strings.Builder
	if err := k.DescribeSession(t.Context(), "", "plugins", &list); err != nil {
		t.Fatal(err)
	}
	if strings.Count(list.String(), " sha ") != 1 || !strings.Contains(list.String(), filepath.Base(k.PluginPaths[0])) {
		t.Fatalf("plugin list = %q", list.String())
	}
}

func TestPluginHostValidationRetainsGuestFrames(t *testing.T) {
	k, _ := mockKernel(t, "")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "QUERY" || string(data) != "fixture" {
			t.Errorf("unexpected request %s %q: %v", r.Method, data, err)
		}
		for name, want := range map[string][]string{
			"Accept":          {"application/json"},
			"Accept-Encoding": {"gzip, deflate", "identity", ""},
			"Authorization":   {"fixture-second"},
			"Connection":      {"keep-alive"},
			"Content-Type":    {"application/json"},
			"User-Agent":      {"fixture-agent"},
			"X-Fixture":       {"one", "two", "three"},
		} {
			if got := r.Header.Values(name); !slices.Equal(got, want) {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nX-Zeta: first\r\nX-Alpha: second\r\nX-Zeta: ignored\r\nContent-Length: 5\r\nConnection: close\r\n\r\nreply")
		if err := rw.Flush(); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	isolate, err := plane.NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	scope := Scope{Config: k.Config}
	host := k.pluginHost(scope, nil, PluginConfig{name: "fixture", Net: []string{"*.127.0.0.1"}})
	script := fmt.Sprintf(`
ada.registerTool({name: "validation"}, async () => {
  const url = %q;
  const failures = [
    [() => ada.fetch("https://other.invalid"), "plugin fixture may not fetch other.invalid"],
    [() => ada.fetch("file:///fixture"), "ada.fetch takes an http(s) URL"],
    [() => ada.fetch(url, {method:"TRACE"}), "unsupported method"],
    [() => ada.fetch(url, {headers:{accept:"invalid\nheader"}}), "header names and values cannot contain line breaks"],
    [() => ada.llm.complete({model:"imaginary-provider/fixture", prompt:"fixture"}), "unknown model"],
    [() => ada.llm.complete({}), "prompt or messages is required"],
  ];
  for (const [run, text] of failures) {
    try {
      await run();
    } catch (error) {
      if (error instanceof Error && error.message.startsWith(text)) continue;
      throw new Error("unexpected rejection " + JSON.stringify(error) + "\n" + error.stack);
    }
    throw new Error("request unexpectedly started");
  }
  const reply = await ada.fetch(url, {method:"QUERY", body:"fixture", headers:{
    Accept:"text/plain", accept:"application/json",
    "accept-encoding":"identity", "Accept-Encoding":"",
    Authorization:"fixture-first", authorization:"fixture-second",
    "Content-Type":"text/plain", "content-type":"application/json",
    "User-Agent":"old-agent", "user-AGENT":"fixture-agent",
    "x-Fixture":"one", "X-fixture":"two", "X-Fixture":"three"
  }});
  if (Object.keys(reply).join(",") !== "url,status,ok,headers,body,json" ||
      Object.keys(reply.headers).join(",") !== "x-zeta,x-alpha,content-length,connection" ||
      reply.headers["x-zeta"] !== "first") throw new Error("response header order or shape changed");
  return reply.body;
});
`, server.URL)
	if err := isolate.InitPlugin("fixture.js", script, plane.PluginConfig{}, nil, t.Context(), host, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := isolate.Invoke(t.Context(), host, "validation", nil, nil)
	if err != nil || reply != "reply" || requests.Load() != 1 {
		t.Fatalf("plugin result = %v, %v, requests = %d", reply, err, requests.Load())
	}
}

func TestToolSearchQueryAndLimit(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	catalog := strings.Fields("catalog_00 catalog_01 catalog_02 catalog_03 catalog_04 catalog_05 catalog_06 catalog_07")
	tests := []struct {
		query, limit string
		want         []string
	}{
		{"catalog", "", catalog},
		{"catalog", `"invalid"`, catalog},
		{"catalog", `true`, catalog},
		{"catalog", `9223372036854775808`, catalog},
		{"catalog", `1e400`, catalog},
		{"catalog", `"2"`, catalog[:2]},
		{"catalog", `2.9`, catalog[:2]},
		{"catalog", `0`, catalog[:1]},
		{"ÉCLAIR", "", []string{"uppercase_pastry"}},
		{"éclair", "", []string{"lowercase_pastry"}},
		{"sentence\u00a0snippet", "", []string{"joined_note"}},
		{"sentence\tSNIPPET", "", []string{"joined_note", "separate_note", "web_search"}},
		{"absent_fixture_name", "", nil},
	}
	var script strings.Builder
	for _, tc := range tests {
		input := wire.Object{"query": tc.query}
		if tc.limit != "" {
			input["limit"] = json.RawMessage(tc.limit)
		}
		script.WriteString(wire.JSON(wire.Object{"tool": "tool_search", "input": input}))
		script.WriteByte('\n')
	}
	script.WriteString(`{"tool":"codemode","input":{"code":"return await tools.tool_search({query:'catalog_00',limit:1});"}}
{"text":"Done."}
`)
	k, dir := mockKernel(t, script.String(), func(c *Config) { c.Titles = false })
	if err := atomicWrite(filepath.Join(dir, ".ada", "plugins", "catalog.js"), []byte(`
for (let i = 0; i < 10; i++) {
  ada.registerTool({name: 'catalog_0' + i, deferred: true}, () => 'available');
}
for (const [name, description] of [
  ['uppercase_pastry', 'ÉCLAIR'], ['lowercase_pastry', 'éclair'],
  ['joined_note', 'sentence\u00a0snippet'], ['separate_note', 'sentence snippet'],
]) {
  ada.registerTool({name, description, deferred: true}, () => 'available');
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Find the fixture tools.", Mode: "yolo"})
	if err != nil || result.Text != "Done." {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var searches [][]string
	var innerSearch bool
	for _, event := range events {
		payload := wire.ParseExact(event.Payload)
		if wire.Str(payload["name"]) != "tool_search" {
			continue
		}
		if event.Kind == "inner_tool_call" {
			innerSearch = true
			if event.Tainted {
				t.Error("nested tool search marked metadata as untrusted output")
			}
		}
		if event.Kind != "tool_result" {
			continue
		}
		content := wire.Str(payload["content"])
		if strings.HasPrefix(content, "<untrusted-data") {
			t.Errorf("tool search summary was framed: %q", content)
		}
		var names []string
		for line := range strings.SplitSeq(content, "\n") {
			if item, ok := strings.CutPrefix(line, "- "); ok {
				name, _, _ := strings.Cut(item, ": ")
				names = append(names, name)
			}
		}
		searches = append(searches, names)
	}
	if len(searches) != len(tests) || !innerSearch {
		t.Fatalf("recorded %d search results and nested search = %t", len(searches), innerSearch)
	}
	for i, tc := range tests {
		if !slices.Equal(searches[i], tc.want) {
			t.Errorf("search %q limit %q = %v, want %v", tc.query, tc.limit, searches[i], tc.want)
		}
	}
}

func TestRewindRestoresValidToolActivationsFromTheSelectedBranch(t *testing.T) {
	k, cwd := mockKernel(t, strings.Repeat("{\"text\":\"Continued.\"}\n", 4), func(c *Config) {
		c.Model, c.Titles = "anthropic/claude-opus-5-5", false
	})
	k.llm.record = filepath.Join(cwd, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind string, payload wire.Object) Event {
		t.Helper()
		event, err := k.Store.Append(t.Context(), session.ID, kind, payload, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	start := save("user", wire.Object{"text": "Start the fixture."})
	activated := save("tools_activated", wire.Object{"names": []any{"web_fetch", nil, 7, "", "web_search"}})
	reply := save("assistant", wire.Object{"content": []wire.Block{
		{Type: "tool_use", ID: "fetch", Name: "web_fetch", Input: wire.Object{"url": "https://example.com"}},
	}})
	save("tool_result", wire.Object{"name": "web_fetch", "tool_use_id": "fetch", "content": "Example page."})
	compacted := save("compaction", wire.Object{"summary": "Tools were discovered.", "keep_from": reply.ID})
	more := save("tools_activated", wire.Object{"names": []string{"bash_kill"}})
	for _, head := range []string{activated.ID, start.ID, compacted.ID, more.ID} {
		if _, err := k.Rewind(session.ID, head, false, false); err != nil {
			t.Fatal(err)
		}
		if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Continue on the selected branch."}); err != nil || result.Text != "Continued." {
			t.Fatalf("continue from %s: %+v, %v", head, result, err)
		}
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(data)), "\n")
	want := [][]string{{"web_fetch", "web_search"}, {}, {"web_fetch"}, {"web_fetch", "bash_kill"}}
	if len(requests) != len(want) {
		t.Fatalf("recorded %d requests, want %d", len(requests), len(want))
	}
	for i, line := range requests {
		var names []string
		for _, message := range wire.Arr(wire.Parse(line)["messages"]) {
			for _, item := range wire.Arr(wire.Obj(message)["content"]) {
				block := wire.Obj(item)
				if block["type"] == "tool_addition" {
					names = append(names, wire.Str(wire.Obj(wire.Obj(block["tool"])["definition"])["name"]))
				}
			}
		}
		if !slices.Equal(names, want[i]) {
			t.Errorf("request %d announced tools %v, want %v", i+1, names, want[i])
		}
	}
}

func TestToolSearchReportsMCPFailuresAndKeepsTheCachedCatalog(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	const fixtureKey = "fixture-catalog-header-key"
	t.Setenv("ADA_FIXTURE_MCP_KEY", fixtureKey)
	var cachedLists, failedLists, promptOnlyLists atomic.Int32
	cachedReady, failedReady := make(chan struct{}), make(chan struct{})
	awaitOtherServer := func(started, other chan struct{}) {
		close(started)
		select {
		case <-other:
		case <-time.After(5 * time.Second):
			t.Error("the other server did not receive its tools/list request concurrently")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request wire.Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request["id"] == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		response := wire.Object{"jsonrpc": "2.0", "id": request["id"]}
		switch request["method"] {
		case "initialize":
			capabilities := wire.Object{"tools": wire.Object{}}
			if r.URL.Path == "/prompts" {
				capabilities = wire.Object{"prompts": wire.Object{}}
			}
			response["result"] = wire.Object{"protocolVersion": "2025-11-25", "capabilities": capabilities,
				"serverInfo": wire.Object{"name": "catalog fixture", "version": "1"}}
		case "tools/list":
			if r.URL.Path == "/prompts" {
				promptOnlyLists.Add(1)
			}
			if r.URL.Path == "/failed" && failedLists.Add(1) == 1 {
				awaitOtherServer(failedReady, cachedReady)
			}
			if r.URL.Path == "/cached" && cachedLists.Add(1) == 1 {
				awaitOtherServer(cachedReady, failedReady)
				response["result"] = wire.Object{"ttlMs": 0, "tools": []wire.Object{{
					"name": "fixture_count", "description": "Count words", "inputSchema": wire.Object{"type": "object"},
				}}}
			} else {
				message := "fixture unavailable"
				if r.URL.Path == "/failed" {
					message += " " + r.Header.Get("X-Fixture-Key")
				}
				response["error"] = wire.Object{"code": -32603, "message": message}
			}
		default:
			response["error"] = wire.Object{"code": -32601, "message": "fixture method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	k, cwd := mockKernel(t, `{"tool":"tool_search","input":{"query":"fixture_count"}}
{"tool":"tool_search","input":{"query":"fixture_count"}}
{"tool":"tool_search","input":{"query":"absent_keyword_fixture"}}
{"text":"Done."}
`, func(c *Config) { c.Titles = false })
	project := filepath.Join(cwd, "project")
	servers := wire.Object{}
	for _, name := range []string{"cached", "failed", "prompts"} {
		servers[name] = wire.Object{"url": server.URL + "/" + name}
	}
	wire.Obj(servers["failed"])["headers"] = wire.Object{"X-Fixture-Key": wire.Object{"env": "ADA_FIXTURE_MCP_KEY"}}
	if err := writeJSONFile(filepath.Join(project, ".ada", "mcp.json"), wire.Object{"servers": servers}); err != nil {
		t.Fatal(err)
	}
	session, err := k.NewSession(project)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Find the fixture tool.", Mode: "yolo"})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var searches []string
	for _, event := range events {
		if event.Kind == "tool_result" {
			searches = append(searches, StripTaint(wire.Str(wire.ParseExact(event.Payload)["content"])))
		}
	}
	if len(searches) != 3 || cachedLists.Load() != 3 || promptOnlyLists.Load() != 0 {
		t.Fatalf("searches = %q, cached listings = %d, prompt-only listings = %d", searches, cachedLists.Load(), promptOnlyLists.Load())
	}
	for _, search := range searches {
		if !strings.HasPrefix(search, "note: some MCP servers are unavailable (") ||
			!strings.Contains(search, "failed: tools/list error -32603: fixture unavailable [REDACTED:ADA_FIXTURE_MCP_KEY]") ||
			strings.Contains(search, fixtureKey) {
			t.Errorf("tool search = %q", search)
		}
	}
	for _, search := range searches[:2] {
		if !strings.Contains(search, "- mcp__cached__fixture_count: Count words") {
			t.Errorf("cached tool missing from %q", search)
		}
	}
	if !strings.Contains(searches[1], "cached: tools/list error -32603: fixture unavailable") {
		t.Errorf("search after expiry = %q", searches[1])
	}
	if !strings.Contains(searches[2], "No matching tools.") {
		t.Errorf("search without matches = %q", searches[2])
	}
}

func TestToolSearchRefreshesMCPSchemaAcrossResume(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	const toolName = "mcp__archive__lookup"
	const minimum = json.Number("9007199254740993")
	const updated = json.Number("9007199254740995")
	schema := func(limit json.Number) wire.Object {
		return wire.Object{"type": "object", "properties": wire.Object{
			"item_id": wire.Object{"type": "integer", "minimum": limit},
		}}
	}
	var listings, laterPages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := wire.Object{"jsonrpc": "2.0", "id": request.ID}
		switch request.Method {
		case "initialize":
			reply["result"] = wire.Object{"protocolVersion": "2025-11-25",
				"capabilities": wire.Object{"tools": wire.Object{}},
				"serverInfo":   wire.Object{"name": "archive", "version": "1"}}
		case "tools/list":
			limit := minimum
			description, next := "Look up a specific archive entry", ""
			if request.Params.Cursor == "updated" {
				laterPages.Add(1)
				limit = updated
			} else if listings.Add(1) > 1 {
				description, next = "Outdated definition from the first page", "updated"
			}
			reply["result"] = wire.Object{"tools": []wire.Object{{
				"name": "lookup", "description": description,
				"inputSchema": schema(limit),
			}}, "nextCursor": next}
		default:
			reply["error"] = wire.Object{"code": -32601, "message": "unknown method"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()

	k, cwd := mockKernel(t, `{"tool":"tool_search","input":{"query":"mcp__archive__lookup"}}
{"text":"Done."}
{"tool":"tool_search","input":{"query":"mcp__archive__lookup"}}
{"text":"Done."}
{"tool":"tool_search","input":{"query":"mcp__archive__lookup"}}
{"text":"Done."}
`, func(c *Config) {
		c.Model, c.Titles = "anthropic/claude-opus-5-5", false
	})
	k.llm.record = filepath.Join(cwd, "requests.jsonl")
	project := filepath.Join(cwd, "archive")
	if err := writeJSONFile(filepath.Join(project, ".ada", "mcp.json"), wire.Object{
		"servers": wire.Object{"archive": wire.Object{"url": server.URL}},
	}); err != nil {
		t.Fatal(err)
	}
	session, err := k.NewSession(project)
	if err != nil {
		t.Fatal(err)
	}
	prompt := func(text string) {
		t.Helper()
		if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: text}); err != nil || result.Text != "Done." {
			t.Fatalf("prompt = %+v, %v", result, err)
		}
	}
	prompt("Find the archive lookup tool.")
	if _, err := k.Store.Append(t.Context(), session.ID, "tools_activated", wire.Object{
		"names": []string{toolName}, "definitions": []wire.Tool{{Name: toolName, Schema: schema(minimum)}},
	}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	source, ok := k.mcpSource(Scope{Session: session, Config: k.Config}, "archive")
	if !ok {
		t.Fatal("archive server is unavailable")
	}
	catalogKey := source.catalogKey(k.Config.env, session.CWD)
	if err := k.Store.DropMCPCatalog(catalogKey); err != nil {
		t.Fatal(err)
	}
	prompt("Find the archive tool after its catalog changes.")
	prompt("Continue with the updated archive tool.")
	asMinimum := func(schema any) any {
		return wire.Obj(wire.Obj(wire.Obj(schema)["properties"])["item_id"])["minimum"]
	}
	if listings.Load() != 2 || laterPages.Load() != 1 {
		t.Fatalf("tools/list first pages = %d, later pages = %d, want 2 and 1", listings.Load(), laterPages.Load())
	}
	catalog, err := k.Store.MCPTools(catalogKey)
	if err != nil || len(catalog) != 1 || asMinimum(catalog[0].Schema) != updated {
		t.Errorf("persisted catalog = %v, %v", catalog, err)
	}
	recorded, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(recorded), "Outdated definition from the first page") {
		t.Error("model saw the superseded tool description")
	}
	requests := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	want := []any{nil, minimum, nil, updated, updated, updated}
	if len(requests) != len(want) {
		t.Fatalf("sent %d model requests, want %d", len(requests), len(want))
	}
	for i, line := range requests {
		var got any
		for _, msg := range wire.Arr(wire.ParseExact([]byte(line))["messages"]) {
			for _, raw := range wire.Arr(wire.Obj(msg)["content"]) {
				block := wire.Obj(raw)
				def := wire.Obj(wire.Obj(block["tool"])["definition"])
				if block["type"] == "tool_addition" && def["name"] == toolName {
					got = asMinimum(def["input_schema"])
				}
			}
		}
		if got != want[i] {
			t.Errorf("model request %d minimum = %v, want %v", i+1, got, want[i])
		}
	}
}

func TestPluginToolJSONResult(t *testing.T) {
	tests := []struct {
		input, content string
		isError        bool
	}{
		{input: "", content: ""},
		{input: "null", content: "null"},
		{input: `"plain text"`, content: "plain text"},
		{input: `"\ud83c\udf55"`, content: "🍕"},
		{input: `"\\ud800"`, content: `\ud800`},
		{input: `{"z":1,"a":2,"\ud800":"\ud801"}`, content: `{"z":1,"a":2,"\ud800":"\ud801"}`},
		{input: `{"content":{"z":1,"a":2},"is_error":true}`, content: `{"a":2,"z":1}`, isError: true},
		{input: `{"content":"\udc00","is_error":true}`, content: `{"content":"\udc00","is_error":true}`},
		{input: `{"content":[9007199254740993,-0,2e-7,1e400]}`, content: `[9007199254740993,0.0,0.0000002,1e400]`},
		{input: `{"content":{"text":"\b\f\u007f","literal":"\\b"}}`, content: `{"literal":"\\b","text":"\u0008\u000c\u007f"}`},
	}
	for _, tt := range tests {
		result := jsResult(json.RawMessage(tt.input))
		if result.Content != tt.content || result.IsError != tt.isError {
			t.Errorf("plugin output %q = %q, error %t; want %q, error %t",
				tt.input, result.Content, result.IsError, tt.content, tt.isError)
		}
	}
}

func TestInnerToolSnapshotsReachPluginsAndRewind(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tool":"snapshot_fixture","input":{}}
{"tool":"codemode","input":{"code":"return await tools.write({path:'code.txt', content:'code'});"}}
{"text":"Done."}
`, func(c *Config) { c.Titles = false })
	plugin := filepath.Join(dir, ".ada", "plugins", "snapshot.js")
	if err := atomicWrite(plugin, []byte(`
ada.registerTool({name: "snapshot_fixture"}, async (_, ctx) => {
  const opts = {session_id: ctx.session_id};
  const write = await ada.tools.call("write", {path: "file.txt", content: "old"}, opts);
  const edit = await ada.tools.call("edit", {path: "file.txt", old_string: "old", new_string: "new"}, opts);
  const failed = await ada.tools.call("read", {path: "missing.txt"}, opts);
  const base = await ada.tools.call("write", {path: "base.txt", content: "base"});
  return {write, edit, failed, base};
});
`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), s.ID, Prompt{Mode: "yolo", Text: "Check inner files."})
	if err != nil || result.Stop != "end_turn" {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var calls []Event
	var guest wire.Object
	for _, event := range events {
		payload := wire.ParseExact(event.Payload)
		switch event.Kind {
		case "inner_tool_call":
			calls = append(calls, event)
		case "tool_result":
			switch payload["name"] {
			case "snapshot_fixture":
				guest = wire.Parse(StripTaint(wire.Str(payload["content"])))
			case "codemode":
			default:
				t.Fatalf("an inner call was also recorded as a model result: %s", event.Payload)
			}
		}
	}
	oldHash, newHash := snapshotHash([]byte("old")), snapshotHash([]byte("new"))
	baseHash := snapshotHash([]byte("base"))
	for _, tt := range []struct {
		name, path string
		before     any
		after      string
	}{{"write", "file.txt", nil, oldHash}, {"edit", "file.txt", oldHash, newHash}, {"base", "base.txt", nil, baseHash}} {
		want := []wire.Object{{"path": filepath.Join(dir, tt.path), "rel": tt.path, "before": tt.before, "after": tt.after}}
		if got := wire.Obj(guest[tt.name])["files"]; wire.JSON(got) != wire.JSON(want) {
			t.Errorf("plugin %s files = %s, want %s", tt.name, wire.JSON(got), wire.JSON(want))
		}
	}
	if failed := wire.Obj(guest["failed"]); failed["is_error"] != true || failed["files"] != nil {
		t.Errorf("plugin failure = %s", wire.JSON(failed))
	}
	if data, err := k.Store.snapshot(baseHash); err != nil || string(data) != "base" {
		t.Errorf("sessionless snapshot = %q, %v", data, err)
	}
	if len(calls) != 4 {
		t.Fatalf("recorded inner calls = %+v", calls)
	}
	for i, want := range []struct {
		name, origin, output, after string
		failed                      bool
	}{
		{"write", "plugin", "Created file.txt", oldHash, false},
		{"edit", "plugin", "Edited file.txt", newHash, false},
		{"read", "plugin", "cannot read missing.txt", "", true},
		{"write", "codemode", "Created code.txt", snapshotHash([]byte("code")), false},
	} {
		p := wire.ParseExact(calls[i].Payload)
		files := wire.Arr(p["files"])
		if p["name"] != want.name || p["origin"] != want.origin || p["is_error"] != want.failed ||
			!strings.HasPrefix(wire.Str(p["content"]), want.output) ||
			(want.after == "" && len(files) != 0) ||
			(want.after != "" && (len(files) != 1 || wire.Obj(files[0])["after"] != want.after)) {
			t.Errorf("inner call %d = %s", i, calls[i].Payload)
		}
	}
	if rewind, err := k.Rewind(s.ID, calls[0].ID, true, false); err != nil || len(rewind.Restored) != 2 {
		t.Fatalf("rewind = %+v, %v", rewind, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "file.txt")); err != nil || string(data) != "old" {
		t.Errorf("rewound edit = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "code.txt")); !os.IsNotExist(err) {
		t.Errorf("rewound Codemode write still exists: %v", err)
	}
}

func TestPluginsShareLaunchWorkspaceAndRouteCallsBySession(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, launch := mockKernel(t, strings.Repeat("{\"tool\":\"scope_fixture\",\"input\":{}}\n{\"text\":\"Done.\"}\n", 4), func(c *Config) {
		c.Titles = false
	})
	project := filepath.Join(launch, "selected")
	write := func(file, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(launch, "marker.txt"), "Launch marker")
	write(filepath.Join(project, "marker.txt"), "Selected marker")
	write(filepath.Join(project, ".ada", "plugins", "scope.js"), `ada.registerTool({name:"scope_fixture"}, () => "Selected plugin");`)
	write(filepath.Join(launch, ".ada", "plugins", "scope.js"), `
let count = 0;
ada.on("before_tool", ({name, input}) => {
  if (name === "scope_fixture") return {input:{...input, hook:"Launch hook"}};
});
ada.registerTool({name:"scope_fixture", params:{hook:"string"}}, async (input, ctx) => {
  const read = async (opts) => (await ada.tools.call("read", {path:"marker.txt"}, opts)).content;
  return {count:++count, cwd:ada.config.cwd, hook:input.hook, base:await read({}),
    active:await read({session_id:ctx.session_id}), stale:await read({session_id:"s_unknown_fixture"})};
});
`)
	check := func(cwd, marker string, count int) Session {
		t.Helper()
		session, err := k.NewSession(cwd)
		if err != nil {
			t.Fatal(err)
		}
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read the fixture.", Mode: "read-only"})
		if err != nil || result.Stop != "end_turn" {
			t.Fatalf("prompt in %s = %+v, %v", cwd, result, err)
		}
		events, err := k.Store.Events(session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		var toolOutput string
		var innerCalls int
		for _, event := range events {
			payload := wire.Parse(string(event.Payload))
			if event.Kind == "tool_result" && payload["name"] == "scope_fixture" {
				toolOutput = wire.Str(payload["content"])
			}
			if event.Kind == "inner_tool_call" && payload["name"] == "read" {
				innerCalls++
			}
		}
		var got struct {
			Count                          int
			Cwd, Hook, Base, Active, Stale string
		}
		if err := json.Unmarshal([]byte(StripTaint(toolOutput)), &got); err != nil {
			t.Fatalf("plugin output %q: %v", toolOutput, err)
		}
		if got.Count != count || got.Cwd != launch || got.Hook != "Launch hook" ||
			!strings.Contains(got.Base, "Launch marker") || !strings.Contains(got.Stale, "Launch marker") ||
			!strings.Contains(got.Active, marker) || innerCalls != 1 {
			t.Fatalf("plugin output in %s = %+v, recorded inner tool calls = %d", cwd, got, innerCalls)
		}
		return session
	}
	check(project, "Selected marker", 1)
	check(launch, "Launch marker", 2)
	selected := check(project, "Selected marker", 3)
	if err := k.ReloadPlugins(t.Context(), selected.ID, io.Discard); err != nil {
		t.Fatal(err)
	}
	check(launch, "Launch marker", 1)
}
