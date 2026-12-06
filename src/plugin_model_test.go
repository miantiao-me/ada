package ada

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestPluginJSONKeepsExactIntegersInModelRequests(t *testing.T) {
	const model = "anthropic/claude-opus-5-5"
	k, dir := mockKernel(t, `{"tool":"inspect_archive","input":{}}
{"agent":"plugin","text":"Archive entry inspected."}
{"text":"Done."}
`, func(cfg *Config) {
		cfg.Model, cfg.Titles = model, false
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	plugin := filepath.Join(dir, "archive.js")
	if err := os.WriteFile(plugin, []byte(`
const id = JSON.rawJSON("9007199254740993");
const prior = [
  {role:"assistant", content:[{type:"tool_use", id:"toolu_archive", name:"read_archive", input:{item_id:id}}]},
  {role:"user", content:[{type:"tool_result", tool_use_id:"toolu_archive", content:"Found the entry."}]},
];
ada.registerTool({name:"read_archive", input_schema:{
  type:"object", properties:{item_id:{type:"integer", minimum:id}},
}}, () => "Found the entry.");
ada.on("before_model", ({messages}) => {
  for (const message of messages) {
    for (const object of [message, ...message.content]) {
      const keys = Object.keys(object);
      if (keys.join(",") !== keys.slice().sort().join(",")) {
        throw new Error("message fields are out of order: " + keys.join(","));
      }
    }
  }
  return {messages:[...messages,...prior]};
});
ada.registerTool({name:"inspect_archive"}, async (_, {session_id}) => {
  const res = await ada.llm.complete({session_id, max_tokens:77, messages:[
    {role:"user", content:"Inspect the archived entry."}, ...prior,
  ]});
  if (Object.keys(res).join(",") !== "text,stop_reason,model,usage" ||
      Object.keys(res.usage).join(",") !== "tokens_in,tokens_out,cache_read,cost_usd") {
    throw new Error("model reply fields are out of order");
  }
  return res.text;
});
`), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check the archive."}); err != nil || result.Steps != 2 {
		t.Fatalf("archived entry lookup: %+v, %v", result, err)
	}
	recorded, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d model requests, want 3", len(lines))
	}
	if !strings.Contains(lines[2], "Archive entry inspected.") {
		t.Fatal("model call result did not reach the next request")
	}
	main := wire.ParseExact([]byte(lines[0]))
	const expected = json.Number("9007199254740993")
	var minimum any
	for _, raw := range wire.Arr(main["tools"]) {
		if tool := wire.Obj(raw); tool["name"] == "read_archive" {
			properties := wire.Obj(wire.Obj(tool["input_schema"])["properties"])
			minimum = wire.Obj(properties["item_id"])["minimum"]
		}
	}
	if minimum != expected {
		t.Errorf("registered schema minimum = %v, want %v", minimum, expected)
	}
	side := wire.ParseExact([]byte(lines[1]))
	if wire.Int(side["max_tokens"]) != 77 {
		t.Errorf("plugin model max_tokens = %v, want 77", side["max_tokens"])
	}
	for i, request := range []wire.Object{main, side, wire.ParseExact([]byte(lines[2]))} {
		var item any
		for _, msg := range wire.Arr(request["messages"]) {
			for _, raw := range wire.Arr(wire.Obj(msg)["content"]) {
				block := wire.Obj(raw)
				if block["type"] == "tool_use" && block["name"] == "read_archive" {
					item = wire.Obj(block["input"])["item_id"]
				}
			}
		}
		if item != expected {
			t.Errorf("model request %d archive ID = %v, want %v", i+1, item, expected)
		}
	}
}

func TestPluginModelUsageCountsTowardSessionBudget(t *testing.T) {
	requests := make(chan wire.Object, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wire.Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case requests <- request:
		default:
			t.Error("unexpected extra model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := `{"model":"side-actual","choices":[{"message":{"content":"Checked."}}],"usage":{"prompt_tokens":101,"completion_tokens":12,"prompt_tokens_details":{"cached_tokens":20},"cost":0.2}}`
		if request["model"] == "root" {
			reply = `{"model":"root","choices":[{"message":{"tool_calls":[{"id":"sample","function":{"name":"review_sample","arguments":"{}"}}]}}],"usage":{"prompt_tokens":30,"completion_tokens":4,"cost":0.01}}`
		}
		_, _ = w.Write([]byte(reply))
	}))
	defer server.Close()
	k, dir := mockKernel(t, "", func(cfg *Config) {
		cfg.Model = "fixture/root"
		cfg.Titles = false
		cfg.PermissionMode = "yolo"
		cfg.BudgetUSD = 0.1
		side := ModelSpec{Efforts: []string{"low", "high"}}
		side.Fast.Tier = "priority"
		cfg.Providers = map[string]Provider{
			"fixture": {API: "openai-completions", BaseURL: server.URL + "/v1", Models: map[string]ModelSpec{
				"root": {}, "side": side,
			}},
		}
	})
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(dir, "keychain.json"))
	plugin := filepath.Join(dir, "review.js")
	if err := os.WriteFile(plugin, []byte(`
ada.registerTool({name: "review_sample"}, async (_, ctx) => {
  try {
    await ada.llm.complete({messages: [{role: "system", content: "invalid"}]});
    throw Error("invalid role was accepted");
  } catch (err) {
    if (!err.message.includes("each message needs role")) throw err;
  }
  return ada.llm.complete({
    model: "fixture/side", max_tokens: 7, effort: "high", session_id: ctx.session_id,
    messages: [{role:"user",content:"first"}, {role:"assistant",content:[{type:"text",text:"second"}]}],
  });
});
`), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	k.SetReportModel("fixture/root", k.Config.Effort, true)
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Check the fixture."})
	if err == nil || !result.IsError || result.Stop != "budget" || result.Steps != 2 {
		t.Fatalf("turn did not stop at its budget: %+v, %v", result, err)
	}
	if result.Usage != (Usage{Input: 131, Output: 16, CacheRead: 20}) || math.Abs(result.Cost-0.21) > 1e-9 {
		t.Fatalf("turn usage did not include the plugin: %+v", result)
	}
	if len(requests) != 2 {
		t.Fatalf("sent %d requests, want two", len(requests))
	}
	<-requests // The root model asked for the plugin tool.
	side := <-requests
	if side["model"] != "side" || wire.Int(side["max_tokens"]) != 7 || side["reasoning_effort"] != "high" || side["stream"] != true || side["service_tier"] != "priority" {
		t.Fatalf("plugin request parameters: %+v", side)
	}
	messages := wire.Arr(side["messages"])
	if len(messages) != 3 || wire.Obj(messages[1])["content"] != "first" || wire.Obj(messages[2])["content"] != "second" {
		t.Fatalf("plugin request messages: %+v", messages)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	reply := wire.Parse(StripTaint(wire.Str(wire.Parse(string(events[len(events)-1].Payload))["content"])))
	usage := wire.Obj(reply["usage"])
	if reply["model"] != "side-actual" || reply["text"] != "Checked." || wire.Int(usage["cache_read"]) != 20 || usage["cost_usd"] != 0.2 {
		t.Fatalf("plugin response did not include provider usage and model: %+v", reply)
	}
}

func TestSessionCancelStopsPluginModelRequest(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wire.Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request["model"] == "root" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"wait","function":{"name":"review_sample","arguments":"{}"}}]}}]}`))
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(4 * time.Second):
			t.Error("plugin HTTP request did not cancel")
		}
	}))
	defer server.Close()
	k, dir := mockKernel(t, "", func(cfg *Config) {
		cfg.Model, cfg.Titles, cfg.PermissionMode = "fixture/root", false, "yolo"
		cfg.Providers = map[string]Provider{"fixture": {API: "openai-completions", BaseURL: server.URL + "/v1"}}
	})
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(dir, "keychain.json"))
	plugin := filepath.Join(dir, "review.js")
	if err := os.WriteFile(plugin, []byte(`
ada.registerTool({name: "review_sample"}, (_, ctx) =>
  ada.llm.complete({model: "fixture/side", prompt: "Wait for cancellation.", session_id: ctx.session_id}));
`), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := k.Start(ctx, session.ID, Prompt{Text: "Begin."})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("plugin request did not start")
	}
	if !k.Cancel(session.ID) {
		t.Fatal("session was not running")
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("the plugin request continued after session cancellation")
	}
	select {
	case r := <-result:
		if r.Stop != "cancelled" {
			t.Fatalf("turn finished with %q", r.Stop)
		}
	case <-ctx.Done():
		t.Fatal("the cancelled turn did not finish")
	}
}
