package ada

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func runProfile(t *testing.T, k *Kernel, dir, profile string) (Session, []wire.Object) {
	t.Helper()
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "Check the workspace.", Mode: "yolo", Task: TaskOptions{Profile: profile}})
	if err != nil || r.Text != "Done." {
		t.Fatalf("%s prompt: %+v, %v", profile, r, err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	var requests []wire.Object
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		requests = append(requests, wire.Parse(line))
	}
	return s, requests
}

func advertised(request wire.Object) []string {
	var names []string
	for _, tool := range wire.Arr(request["tools"]) {
		names = append(names, wire.Str(wire.Obj(tool)["name"]))
	}
	return names
}

func toolDescription(request wire.Object, name string) string {
	for _, item := range wire.Arr(request["tools"]) {
		if tool := wire.Obj(item); tool["name"] == name {
			return wire.Str(tool["description"])
		}
	}
	return ""
}

func TestDiscoveryMatchesTaskScope(t *testing.T) {
	for _, tc := range []struct {
		profile    string
		network    bool
		want, omit []string
	}{
		{"coding", true, []string{"history_search", "web_search", "web_fetch", "wait_for"}, []string{"agent_message"}},
		{"research", true, []string{"history_search", "web_search", "web_fetch"}, []string{"agent_message", "wait_for"}},
		{"explore", true, []string{"web_search", "web_fetch"}, []string{"history_search", "wait_for", "agent_message"}},
		{"general", false, []string{"history_search", "wait_for"}, []string{"web_search", "web_fetch", "agent_message"}},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			k, dir := mockKernel(t, `{"tool":"tool_search","input":{"query":"历史 网页 等待 agent_message"}}
{"text":"Done."}`, func(c *Config) { c.Network, c.Titles = tc.network, false })
			_, requests := runProfile(t, k, dir, tc.profile)
			hint := toolDescription(requests[0], "tool_search")
			messages := wire.JSON(requests[1]["messages"])
			for _, name := range append(tc.want, tc.omit...) {
				want := slices.Contains(tc.want, name)
				if strings.Contains(hint, name) != want || strings.Contains(messages, "- "+name+":") != want {
					t.Errorf("expected %s visibility %t in %q and %s", name, want, hint, messages)
				}
			}
			if strings.Contains(hint, "plugin") || strings.Contains(hint, "MCP") {
				t.Errorf("unexpected external sources: %s", hint)
			}
		})
	}
}

func TestChildContactDiscovery(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"general","task":"Inspect."}}
{"agent":"general","text":"done"}
{"tool":"agent","input":{"profile":"research","task":"Cite sources."}}
{"agent":"research","text":"done"}
{"text":"Done."}`, func(c *Config) { c.Titles = false })
	_, requests := runProfile(t, k, dir, "coding")
	for i, req := range requests {
		got := wire.JSON(req["system"]) + toolDescription(req, "tool_search")
		if strings.Contains(got, "agent_message") != (i == 1) || i == 1 && strings.Contains(got, "wait_for") {
			t.Errorf("request %d: %s", i, got)
		}
	}
}

func TestCodeOnlyHidesDirectInteractions(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"codemode","input":{"code":"const found = await codemode.search('',25); for(const name of ['ask_user','wait_for','agent_message']) { if (found.some(t=>t.name===name)) return 'advertised'; try { await codemode.describe(name); return 'described' } catch {} } return found.map(t=>t.name)"}}
{"text":"Done."}`, func(c *Config) {
		c.Titles = false
		c.Plugins = map[string]PluginConfig{"builtin.codemode": {Options: wire.Object{"only": true}}}
	})
	_, requests := runProfile(t, k, dir, "coding")
	hint := toolDescription(requests[0], "codemode")
	if !strings.Contains(hint, "history_search") || strings.Contains(hint, "wait_for") || !strings.Contains(wire.JSON(requests[1]["messages"]), "history_search") {
		t.Fatalf("unexpected Codemode discovery: %s %v", hint, requests[1]["messages"])
	}
}

func TestTinyRejectsUnadvertisedTools(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"blocked","content":"bad"}}
{"text":"Done."}
`, func(c *Config) { c.Titles = false })
	_, requests := runProfile(t, k, dir, "tiny")
	if len(requests) != 2 || len(advertised(requests[0])) != 0 || !strings.Contains(wire.JSON(requests[1]), "not available") {
		t.Fatal(requests)
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestResearchChildRestrictsCodemode(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"research","task":"Inspect the workspace."}}
{"agent":"research","tool":"codemode","input":{"code":"return await tools.write({path:'blocked',content:'bad'})"}}
{"agent":"research","text":"Read only."}
{"text":"Done."}
`, func(c *Config) {
		c.Titles = false
		c.Plugins = map[string]PluginConfig{"builtin.shell": {Enabled: new(false)}}
	})
	s, requests := runProfile(t, k, dir, "coding")
	children, err := k.Store.Children(s.ID)
	if err != nil || len(children) != 1 || children[0].Agent != "research" || len(requests) != 4 {
		t.Fatalf("children: %v, %v; requests: %v", children, err, requests)
	}
	parent, child := advertised(requests[0]), advertised(requests[1])
	if !slices.Contains(parent, "write") || slices.Contains(parent, "bash") || !slices.Contains(child, "codemode") || slices.Contains(child, "write") || !strings.Contains(wire.JSON(requests[2]), "is_error") {
		t.Fatalf("tools: %v, %v, result: %v", parent, child, requests[2]["messages"])
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestTinyEnablesOfficialAndUserPluginsWithJev(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"route","input":{}}
{"agent":"plugin","answers":{"category":{"type":"choice","choice":"research"},"urgency":{"type":"choice","choice":"low"}}}
{"tool":"route","input":{}}
{"agent":"plugin","answers":{"category":{"type":"choice","choice":"other"},"urgency":{"type":"choice","choice":"low"}}}
{"text":"Done."}
`, func(c *Config) {
		c.Titles = false
		c.Routes.Decision = "typesafeai/jev"
		c.Plugins = map[string]PluginConfig{"builtin.search": {Enabled: new(true)}}
	})
	path := filepath.Join(dir, "route.js")
	writeConfigFixture(t, path, `ada.registerTool({name:"route"},async (_, {session_id})=>{
   const {answers}=await ada.llm.decide({session_id,state:{topic:"documentation"},questions:{
    urgency:{type:"choice",criteria:{low:"No deadline",high:"Urgent"}},
    category:{type:"choice",criteria:{coding:"Needs an edit",research:"Only needs a lookup"}}
   }});
   return "selected " + answers.category + " " + answers.urgency;
 });`)
	k.PluginPaths = []string{path}
	_, requests := runProfile(t, k, dir, "tiny")
	if len(requests) != 5 || !slices.Equal(advertised(requests[0]), []string{"grep", "glob", "route"}) {
		t.Fatal(requests)
	}
	if requests[1]["model"] != "jev-latest" || wire.Obj(requests[1]["state"])["topic"] != "documentation" || !strings.Contains(wire.JSON(requests[2]), "selected research low") || !strings.Contains(wire.JSON(requests[4]), "invalid answer for") {
		t.Fatal(requests)
	}
}

func TestUserPluginCannotBypassProfileByOmittingSession(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tool":"probe","input":{}}
{"text":"Done."}
`, func(c *Config) {
		c.Titles = false
		c.Plugins = map[string]PluginConfig{"fixture": {Enabled: new(true)}}
	})
	writeConfigFixture(t, filepath.Join(dir, ".ada", "plugins", "fixture.js"), `
ada.registerTool({name:"probe",access:{files:"read",policy:"read"}},async () => { await Promise.resolve(); return ada.tools.call("read",{path:"model.jsonl"}); });
`)
	_, requests := runProfile(t, k, dir, "tiny")
	if len(requests) != 2 || !slices.Equal(advertised(requests[0]), []string{"probe"}) || !strings.Contains(wire.JSON(requests[1]["messages"]), "not available") {
		t.Fatalf("plugin bypassed the tool list: %v", requests)
	}
}

func TestDisabledProtocolRejectsCustomProvider(t *testing.T) {
	k, _ := mockKernel(t, `{"text":"unexpected"}`, func(c *Config) {
		c.Providers = map[string]Provider{"fixture": {API: "openai-completions", BaseURL: "http://localhost"}}
		c.Plugins = map[string]PluginConfig{"provider.completions": {Enabled: new(false)}}
	})
	if _, err := k.llm.Complete(t.Context(), k.Config, "fixture/model", "", wire.Request{}, nil); err == nil || !strings.Contains(err.Error(), "plugin completions is disabled") {
		t.Fatalf("disabled plugin error = %v", err)
	}
}

func TestCodeOnlyDiscoveryRespectsScopeAndKeepsToolsDeferred(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"shortcut","content":"bad"}}
{"tool":"codemode","input":{"code":"const [hit] = await codemode.search('lookup_fixture');const detail = await codemode.describe(hit.name); return await tools.call(hit.name, {[detail.input_schema.required[0]]:'ok'})"}}
{"text":"Done."}
`, func(c *Config) {
		c.Titles = false
		c.Plugins = map[string]PluginConfig{"builtin.codemode": {Options: wire.Object{"only": true}}}
	})
	writeConfigFixture(t, filepath.Join(dir, ".ada", "plugins", "fixture.js"), `
ada.registerTool({name:"lookup_fixture",deferred:true,input_schema:{type:"object",properties:{key:{type:"string"}},required:["key"]}},
 ({key})=>"found-"+key);
`)
	s, requests := runProfile(t, k, dir, "coding")
	if len(requests) != 3 || !strings.Contains(wire.JSON(requests[2]["messages"]), "found-ok") {
		t.Fatalf("unexpected results: %v", requests)
	}
	if _, err := os.Stat(filepath.Join(dir, "shortcut")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct call escaped codemode: %v", err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "tools_activated" {
			t.Fatal("discovery changed the model tool list")
		}
	}
}

func TestCodeModeDiscoveryConsumesBudget(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"codemode","input":{"code":"await codemode.describe('write'); return await tools.write({path:'excess',content:'bad'})"}}
{"text":"Done."}
`, func(c *Config) { c.Titles = false; c.Task.MaxTools = 2 })
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	result, _ := k.Prompt(t.Context(), session.ID, Prompt{Text: "Inspect and write", Mode: "yolo"})
	if _, err := os.Stat(filepath.Join(dir, "excess")); !errors.Is(err, os.ErrNotExist) || result.Stop != "budget" {
		t.Fatalf("budget bypassed: %+v, %v", result, err)
	}
}

func TestOfficialToolPresentation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input         wire.Object
		preview, kind string
	}{
		{"agent", wire.Object{"profile": "research", "task": "Plan\nDetail"}, "research · Plan", "think"},
		{"agent", wire.Object{"to": "worker", "stop": true}, "→ worker (stop)", "think"},
		{"grep", wire.Object{"pattern": "Ada", "path": "src"}, "Ada in src", "other"},
		{"edit", wire.Object{"path": "test.go"}, "test.go", "edit"},
		{"bash", wire.Object{"command": "echo ok\nexit"}, "echo ok", "execute"},
	} {
		if got := ToolPreview(wire.Block{Name: tc.name, Input: tc.input}); got != tc.preview || rpcToolKind(tc.name) != tc.kind {
			t.Errorf("%s preview %q, kind %s", tc.name, got, rpcToolKind(tc.name))
		}
	}
}

func TestDisabledToolHints(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"tool_search","input":{"query":"网页"}}
{"text":"Done."}`, func(c *Config) {
		c.Titles = false
		c.Permissions.Deny = []string{"edit", "web_search", "web_fetch(domain:example.org)"}
	})
	_, requests := runProfile(t, k, dir, "coding")
	hint := toolDescription(requests[0], "tool_search")
	result := wire.JSON(requests[1]["messages"])
	if strings.Contains(hint, "web_search") || strings.Contains(result, "- web_search:") || !strings.Contains(result, "- web_fetch:") || strings.Contains(wire.JSON(requests[0]["system"]), "edit/write") {
		t.Fatalf("unexpected discovery: %s, %s", hint, result)
	}
}
