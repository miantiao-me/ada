package plane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestIsolateInterruptsUnsettledPromiseAndLoop(t *testing.T) {
	for _, script := range []string{"await new Promise(() => {})", "for (;;) {}"} {
		t.Run(script, func(t *testing.T) {
			i, err := NewIsolate(8)
			if err != nil {
				t.Fatal(err)
			}
			defer i.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if _, err = i.Code(ctx, script, time.Second, nil); err == nil {
				t.Fatal("script did not interrupt")
			}
			if ctx.Err() == nil {
				t.Fatal("script did not wait for its timeout", err)
			}
		})
	}
}

func TestPluginAndCodemodeRuntimeGlobals(t *testing.T) {
	const checkGlobals = `
for (const name of ["setImmediate", "clearImmediate", "__host_sync", "__host_call", "__host_register", "fetch", "process"]) {
  if (name in globalThis) throw new Error("unexpected global " + name);
}
const start = performance.now();
if (start < 0 || performance.now() < start) throw new Error("performance clock");
`
	plugin, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer plugin.Close()
	if err := plugin.InitPlugin("globals.js", checkGlobals+`
if (typeof setTimeout !== "function" || typeof setInterval !== "function" || clearInterval !== clearTimeout) {
  throw new Error("plugin timers");
}
const pluginAPI = "version,config,log,registerTool,on,registerPrompt,registerAgent,registerCommand,state,tools,secret,fetch,llm,agents";
if (Object.keys(ada).join(",") !== pluginAPI || Object.keys(ada.config).join(",") !== "cwd,model,mode,plugin,options") {
  throw new Error("plugin API property order");
}
if (ada.registerTool.name !== "registerTool" || ada.registerTool.length !== 2) {
  throw new Error("registerTool function metadata");
}
Array.prototype.fixtureOnly = 1;
if ([].fixtureOnly !== 1) throw new Error("plugin intrinsic is immutable");
`, PluginConfig{}, nil, t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	code, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	if _, err := code.Code(t.Context(), checkGlobals+`
for (const name of ["setTimeout", "setInterval", "clearTimeout", "clearInterval"]) {
  if (name in globalThis) throw new Error("unexpected codemode timer " + name);
}
if ("fixtureOnly" in Array.prototype) throw new Error("intrinsic leaked between isolates");
if (print !== console.log || typeof tools.call !== "function" || "ada" in globalThis) {
  throw new Error("Codemode API");
}
`, time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPluginHostArgumentErrorsAndPromiseBoundaries(t *testing.T) {
	plugin, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer plugin.Close()
	const script = `
ada.registerTool({name: "probe"}, async () => {
  function expectError(action, type, message) {
    try { action(); } catch (error) {
      if (error instanceof type && (!message || error.message === message)) return;
      throw error;
    }
    throw new Error("expected an exception: " + message);
  }
  expectError(() => ada.secret("absent"), Error,
    'plugin fixture has no secret "absent" (set plugins.fixture.secrets.absent in your config.json)');
  expectError(() => ada.secret({toString() { throw new Error("conversion failed"); }}), Error, "conversion failed");
  if (ada.secret({toString() { return "demo"; }}) !== "{{secret:demo}}") throw new Error("secret name was not converted");
  expectError(() => ada.registerAgent({toJSON: () => ({name: "hidden"})}), TypeError, "registerAgent: spec.name is required");
  expectError(() => ada.registerCommand({name: "example"}), TypeError, "registerCommand: spec.name and spec.prompt are required");
  expectError(() => ada.registerAgent({name: "example", toJSON: () => undefined}), Error, "registerAgent: spec must be JSON");
  expectError(() => ada.registerTool({name: "example", toJSON: () => undefined}, () => {}), Error, "register: spec must be JSON");
  expectError(() => ada.registerTool({name: "example", toJSON: () => null}, () => {}), Error, "tool name is required");
  const loneSurrogate = "😀".slice(1);
  expectError(() => ada.registerPrompt("note", loneSurrogate), Error, "prompt: payload must be JSON");
  expectError(() => ada.registerAgent({name: "review", description: loneSurrogate}), Error, "registerAgent: spec must be JSON");
  expectError(() => ada.registerCommand({name: "review", prompt: loneSurrogate}), Error, "registerCommand: spec must be JSON");
  expectError(() => ada.registerTool({name: "note", description: loneSurrogate}, () => {}), Error, "register: spec must be JSON");
  ada.on(new String("before_model"), () => {});
  ada.on({toJSON() { return "after_tool"; }}, () => {});
  const cyclic = {};
  cyclic.self = cyclic;
  expectError(() => ada.on(cyclic, () => {}), TypeError);
  expectError(() => ada.on(cyclic), TypeError);
  expectError(() => ada.tools.call("", cyclic), TypeError);
  for (const call of [ada.llm.complete, ada.agents.spawn]) {
    const promise = call(cyclic);
    if (!(promise instanceof Promise)) throw new Error("expected a promise");
    try { await promise; } catch (error) {
      if (error instanceof TypeError) continue;
      throw error;
    }
    throw new Error("expected the promise to reject");
  }
  try { await ada.llm.complete({toJSON() {}}); } catch (error) {
    if (error.message === "host call: payload must be JSON") return "ok";
    throw error;
  }
  throw new Error("expected the missing payload to reject");
});
`
	var hooks []string
	config := PluginConfig{RegisterHook: func(name string, _ Hook) { hooks = append(hooks, name) }}
	if err := plugin.InitPlugin("fixture.js", script, config, map[string]bool{"demo": true}, t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if result, err := plugin.Invoke(t.Context(), nil, "probe", wire.Object{}, wire.Object{}); err != nil || result != "ok" {
		t.Fatalf("host API contract = %v, %v", result, err)
	}
	if got := strings.Join(hooks, ","); got != "before_model,after_tool" {
		t.Fatalf("registered hooks = %q", got)
	}
}

func TestPluginPreludeSerializesHostOperations(t *testing.T) {
	plugin, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer plugin.Close()
	var prompt string
	config := PluginConfig{RegisterPrompt: func(id, text string) { prompt = id + "=" + text }}
	host := deferredHost(func(_ context.Context, name string, input wire.Object) (any, error) {
		if name != "tools.call" || input["name"] != "agent" || input["session_id"] != "fixture" ||
			wire.Obj(input["input"])["task"] != "rewritten" {
			return nil, fmt.Errorf("unexpected call %s: %v", name, input)
		}
		return wire.Object{
			"content": "fixture report", "is_error": false, "child": "child",
			"usage": wire.Object{"tokens_in": 1},
		}, nil
	})
	const script = `
ada.registerTool({name: "fixture"}, async () => {
  let fired = false;
  const cancelled = setTimeout(() => { fired = true; }, 1);
  clearTimeout(String(cancelled));
  const stringify = JSON.stringify;
  const seen = [];
  JSON.stringify = function (payload, ...args) {
    if (payload.id === "prompt") payload.text = "rewritten";
    if (payload.name === "agent") payload.input.task = "rewritten";
    seen.push(Object.keys(payload).join(","));
    return stringify(payload, ...args);
  };
  let child;
  try {
    ada.registerPrompt("prompt", "original");
    const set = Map.prototype.set;
    Map.prototype.set = () => { throw new Error("timer accessed the guest Map prototype"); };
    const timer = new Promise(resolve => setTimeout(resolve, 1));
    Map.prototype.set = set;
    await timer;
    child = await ada.agents.spawn({task:"original"}, {session_id:"fixture"});
  } finally {
    JSON.stringify = stringify;
  }
  await new Promise(resolve => setTimeout(resolve, 15));
  if (fired || seen.join(";") !== "id,text;name,input,session_id" ||
      stringify(child) !== '{"report":"fixture report","is_error":false,"child":"child","usage":{"tokens_in":1}}') {
    throw new Error("prelude used different host operations");
  }
  return "ok";
});
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := plugin.InitPlugin("fixture.js", script, config, nil, ctx, host, nil); err != nil {
		t.Fatal(err)
	}
	result, err := plugin.Invoke(ctx, host, "fixture", nil, wire.Object{"session_id": "fixture"})
	if err != nil || result != "ok" {
		t.Fatalf("host operations = %v, %v", result, err)
	}
	if prompt != "prompt=rewritten" {
		t.Fatalf("registered prompt = %q", prompt)
	}
}

func TestPluginAgentRegistrationPreservesStepBudgets(t *testing.T) {
	plugin, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer plugin.Close()
	want := map[string]int{
		"integer": 3, "fraction": 1, "zero": 50, "negative": 50,
		"huge_integer": 50, "huge_exponent": 10_000, "string": 50,
	}
	config := PluginConfig{RegisterAgent: func(profile AgentProfile) {
		if steps := want[profile.Name]; profile.MaxSteps != steps {
			t.Errorf("agent %q has %d steps, want %d", profile.Name, profile.MaxSteps, steps)
		}
		delete(want, profile.Name)
	}}
	const script = `
for (const [name, max_steps] of Object.entries({
  integer: 3, fraction: 1.9, zero: 0.9, negative: -1.9,
  huge_integer: 1e20, huge_exponent: 1e100, string: "2"
})) {
  ada.registerAgent({name, description: "Fixture", max_steps});
}
`
	if err := plugin.InitPlugin("budget.js", script, config, nil, t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Fatalf("missing agent registrations: %v", want)
	}
}

func TestCodemodeResultRespectsHeapLimit(t *testing.T) {
	isolate, err := NewIsolate(2)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	// The array shares one string, but its JSON representation needs 4 MiB.
	result, err := isolate.Code(t.Context(), `return Array(4096).fill("x".repeat(1024));`, time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "out of memory") || result.value != "" {
		t.Fatalf("serialized %d bytes, error = %v", len(result.value), err)
	}
}

func TestCodemodeKeepsCompleteLogEntriesUntilTheByteLimit(t *testing.T) {
	for _, test := range []struct{ name, code, logs string }{
		{"many small entries", `for (let i = 0; i < 620; i++) print("row");`, strings.Repeat("row\n", 620)},
		{"multibyte boundary", `print("é".repeat(14999)); print("last entry"); print("ignored");`, strings.Repeat("é", 14999) + "\nlast entry\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, err := NewIsolate(8)
			if err != nil {
				t.Fatal(err)
			}
			defer code.Close()
			result, err := code.Code(t.Context(), test.code+` return "done";`, time.Second, nil)
			if err != nil || result.logs != test.logs || result.value != `"done"` {
				t.Fatalf("got %d log bytes and result %q, want %d log bytes and done: %v", len(result.logs), result.value, len(test.logs), err)
			}
		})
	}
}

func TestPluginRejectionAndDroppedPromisePreservePendingTimers(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const script = `
ada.registerTool({name:"failed"}, async () => {
  await Promise.resolve().then(() => { throw new Error("fixture"); });
});
ada.registerTool({name:"late"}, async () => {
  await new Promise(resolve => setTimeout(resolve, 10));
  throw new Error("fixture");
});
ada.registerTool({name:"dropped"}, () => new Promise(() => {}));
ada.registerTool({name:"sibling"}, () => {
  return new Promise(resolve => setTimeout(() => resolve("sibling"), 20));
});
`
	if err := isolate.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"failed", "late"} {
		if _, err := isolate.Invoke(ctx, nil, name, wire.Object{}, wire.Object{}); err == nil ||
			!strings.Contains(err.Error(), "Error: fixture") {
			t.Fatalf("incomplete plugin call %q = %v", name, err)
		}
	}
	if _, err := isolate.Invoke(ctx, nil, "dropped", nil, nil); !errors.Is(err, errPluginCallUnfinished) {
		t.Fatalf("dropped promise = %v", err)
	}
	if result, err := isolate.Invoke(ctx, nil, "sibling", wire.Object{}, wire.Object{}); err != nil || result != "sibling" {
		t.Fatalf("sibling plugin call = %v, %v", result, err)
	}
}

func TestPluginRetainsReachablePromiseAndSerializesThenable(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started := make(chan struct{})
	config := PluginConfig{Log: func(message string) {
		if message == "awaiting release" {
			close(started)
		}
	}}
	const script = `
(() => {
  let pending;
  ada.registerTool({name:"retain"}, () => {
    let finish;
    pending = new Promise(resolve => { finish = resolve; });
    pending.finish = finish;
    pending.then = () => { throw new Error("overridden then was called"); };
    queueMicrotask(() => ada.log("awaiting release"));
    return pending;
  });
  ada.registerTool({name:"release"}, () => {
    pending.finish("retained");
    pending = undefined;
    return {data:"ok", then(){throw new Error("ordinary object was awaited");}};
  });
})();
`
	if err := isolate.InitPlugin("fixture.js", script, config, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	retained := make(chan error, 1)
	go func() {
		result, err := isolate.Invoke(ctx, nil, "retain", wire.Object{}, wire.Object{})
		if err == nil && result != "retained" {
			err = fmt.Errorf("retained tool result = %v", result)
		}
		retained <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if result, err := isolate.InvokeJSON(ctx, nil, "release", wire.Object{}, wire.Object{}); err != nil || string(result) != `{"data":"ok"}` {
		t.Fatalf("release tool result = %s, %v", result, err)
	}
	if err := <-retained; err != nil {
		t.Fatal(err)
	}
}

func TestPluginObservesImmutablePromisesInSettlementOrder(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started := make(chan string, 2)
	config := PluginConfig{Log: func(message string) { started <- message }}
	const script = `
const resolvers = {};
ada.registerTool({name:"wait"}, ({name}) => {
  const promise = new Promise(resolve => { resolvers[name] = resolve; });
  console.log(name);
  return Object.freeze(promise);
});
ada.registerTool({name:"complete"}, ({order}) => {
  const seen = [];
  for (const name of order) {
    const value = {toJSON(){seen.push(name); return seen.join("");}};
    if (name === "a") resolvers[name](value);
    else resolvers[name](...[value]);
  }
});
`
	if err := isolate.InitPlugin("fixture.js", script, config, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"ba", "ab"} {
		t.Run(order, func(t *testing.T) {
			results := make(chan error, 2)
			for _, name := range []string{"a", "b"} {
				want := order
				if order[0] == name[0] {
					want = name
				}
				go func() {
					value, err := isolate.Invoke(ctx, nil, "wait", wire.Object{"name": name}, wire.Object{})
					if err == nil && value != want {
						err = fmt.Errorf("result for %s = %v, want %s", name, value, want)
					}
					results <- err
				}()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if _, err := isolate.Invoke(ctx, nil, "complete", wire.Object{"order": order}, wire.Object{}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-results; err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestPluginToolResultUsesNativeJSONDespiteOverrides(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const script = `
ada.registerTool({name:"fixture"}, async () => {
  JSON.stringify = () => "guest override";
  return {z:"9007199254740993", a:[1, null], text:"你好"};
});
`
	if err := i.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	result, err := i.InvokeJSON(ctx, nil, "fixture", wire.Object{}, wire.Object{})
	want := `{"z":"9007199254740993","a":[1,null],"text":"你好"}`
	if err != nil || string(result) != want {
		t.Fatalf("plugin tool result = %s, %v", result, err)
	}
}

func TestPluginSerializationErrorsAreReturnedAsJSON(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	var hook Hook
	config := PluginConfig{RegisterHook: func(_ string, callback Hook) { hook = callback }}
	script := `
ada.registerTool({name:"big"}, () => 42n);
ada.registerTool({name:"cyclic"}, async () => {
  await Promise.resolve();
  const value = {};
  value.self = value;
  return value;
});
ada.registerTool({name:"throws"}, async () => { throw new Error("callback fixture"); });
ada.on("before_model", () => ({toJSON() { throw new Error("serializer fixture"); }}));
`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("fixture.js", script, config, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"big", "cyclic"} {
		result, err := i.InvokeJSON(ctx, nil, name, wire.Object{}, wire.Object{})
		if err != nil || !strings.HasPrefix(wire.Str(wire.Parse(string(result))["error"]), "TypeError:") {
			t.Errorf("plugin tool %s returned %s, %v", name, result, err)
		}
	}
	if _, err := i.InvokeJSON(ctx, nil, "throws", wire.Object{}, wire.Object{}); err == nil || !strings.Contains(err.Error(), "callback fixture") {
		t.Errorf("plugin callback error = %v", err)
	}
	if hook == nil {
		t.Fatal("missing before_model hook")
	}
	if patch, _, err := hook(ctx, nil, wire.Object{}, HookCallbacks{}); err != nil || !strings.HasPrefix(wire.Str(patch["error"]), "Error: serializer fixture") {
		t.Errorf("plugin hook returned %v, %v", patch, err)
	}
}

func TestPluginReportsGuestThrowsWithTheirStack(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	const script = `
function helper() {
  const err = new Error("sync fixture");
  queueMicrotask(() => err.message = "mutated");
  throw err;
}
ada.registerTool({name:"sync"}, function run() { helper(); });
ada.registerTool({name:"implicit"}, () => null.missing);
let inspected = false;
const thrown = { toString() { inspected = true; }, get stack() { inspected = true; } };
ada.registerTool({name:"object"}, () => { throw thrown; });
ada.registerTool({name:"async_object"}, async () => { throw thrown; });
ada.registerTool({name:"primitive"}, () => { throw "primitive fixture"; });
ada.registerTool({name:"healthy"}, () => inspected ? "called guest code" : "still running");
`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"sync", []string{"Error: sync fixture", "at helper (fixture:", "at run (fixture:"}},
		{"implicit", []string{"TypeError:", "missing", "fixture:8:"}},
		{"object", []string{"[object Object]"}},
		{"async_object", []string{"[object Object]"}},
		{"primitive", []string{"primitive fixture"}},
	} {
		_, err := i.InvokeJSON(ctx, nil, tc.name, nil, nil)
		for _, part := range tc.parts {
			if err == nil || !strings.Contains(err.Error(), part) {
				t.Errorf("%s error = %v, want %q", tc.name, err, part)
			}
		}
	}
	if result, err := i.Invoke(ctx, nil, "healthy", wire.Object{}, wire.Object{}); err != nil || result != "still running" {
		t.Fatalf("plugin did not recover after the errors: %v, %v", result, err)
	}
}

func TestPluginRunsExpiredTimersInRegistrationOrderBeforePromiseJobs(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("timers.js", `
ada.registerTool({name: "timer_order"}, async () => {
  const seen = [];
  let finish;
  const done = new Promise(resolve => { finish = resolve; });
  const record = (name) => {
    seen.push(name);
    Promise.resolve().then(() => seen.push("job:" + name));
  };
  setTimeout(() => {
    clearTimeout(cancelled);
    setTimeout(() => {
      record("nested");
      finish();
    }, 1);
    record("first");
  }, 40);
  const cancelled = setTimeout(() => record("cancelled"), 10);
  setTimeout(() => record("second"), 5);
  const busyUntil = performance.now() + 80;
  while (performance.now() < busyUntil) {}
  await done;
  return seen.join(",");
});
`, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err := i.Invoke(ctx, nil, "timer_order", wire.Object{}, wire.Object{})
	const want = "first,second,job:first,job:second,nested,job:nested"
	if err != nil || got != want {
		t.Fatalf("timer order = %v, %v, want %q", got, err, want)
	}
}

func TestPluginPollingBatchesTimersAndWakesOnHostCompletion(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	config := PluginConfig{TimerPollInterval: func(bool) time.Duration { return 50 * time.Millisecond }}
	host := func(name string, _ wire.Object) (HostOperation, error) {
		if name != "fetch" {
			return nil, fmt.Errorf("unexpected host call %q", name)
		}
		return func(ctx context.Context) (any, error) {
			timer := time.NewTimer(15 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return wire.Object{"body": "host"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, nil
	}
	const script = `
ada.registerTool({name: "batch"}, async () => {
  const seen = [];
  const repeat = setInterval(() => seen.push("interval"), 10);
  await new Promise(done => {
    setTimeout(() => {
      seen.push("first");
      setTimeout(() => { seen.push("nested"); clearInterval(repeat); done(); }, 1);
    }, 27);
    setTimeout(() => seen.push("second"), 4);
  });
  return seen.join(",");
});
ada.registerTool({name: "wake"}, async () => {
  const seen = [];
  setTimeout(() => seen.push("timer"), 1);
  const result = await ada.fetch("https://fixture.invalid");
  seen.push(result.body);
  return seen.join(",");
});
`
	if err := i.InitPlugin("polling.js", script, config, nil, ctx, host, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, want string }{
		{"batch", "interval,first,second,interval,nested"},
		{"wake", "timer,host"},
	} {
		got, err := i.Invoke(ctx, host, tc.tool, wire.Object{}, wire.Object{})
		if err != nil || got != tc.want {
			t.Errorf("%s = %v, %v, want %q", tc.tool, got, err, tc.want)
		}
	}
}

func TestPluginHostResultChecksAllTimersBeforeDrainingPromiseJobs(t *testing.T) {
	first, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var mu sync.Mutex
	var trace []string
	armed := make(chan struct{})
	config := PluginConfig{
		TimerPollInterval: func(bool) time.Duration { return time.Second },
		Scheduler: NewPluginScheduler(func() []*Isolate {
			return []*Isolate{first, second}
		}, nil),
		Log: func(text string) {
			if text == "armed" {
				close(armed)
				return
			}
			mu.Lock()
			trace = append(trace, text)
			mu.Unlock()
		},
	}
	if err := first.InitPlugin("first.js", `
ada.registerTool({name: "sample"}, () => new Promise(done => {
  setTimeout(() => {
    ada.log("first timer");
    Promise.resolve().then(() => { ada.log("first microtask"); done(); });
  }, 1);
  ada.log("armed");
}));
`, config, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	host := func(_ string, _ wire.Object) (HostOperation, error) {
		return func(ctx context.Context) (any, error) {
			timer := time.NewTimer(15 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return wire.Object{"content": "ready"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, nil
	}
	if err := second.InitPlugin("second.js", `
ada.registerTool({name: "probe"}, async () => {
  setTimeout(() => {
    ada.log("second timer");
    Promise.resolve().then(() => ada.log("second microtask"));
  }, 1);
  const result = await ada.tools.call("host_fixture", {});
  ada.log("host result");
  return result.content;
});
ada.registerTool({name: "relay"}, () => ada.tools.call("host_fixture", {}));
`, config, nil, ctx, host, nil); err != nil {
		t.Fatal(err)
	}
	sampled := make(chan error, 1)
	go func() {
		_, err := first.Invoke(ctx, nil, "sample", nil, nil)
		sampled <- err
	}()
	select {
	case <-armed:
	case <-ctx.Done():
		t.Fatal("first plugin did not arm its timer")
	}
	if result, err := second.Invoke(ctx, host, "probe", nil, nil); err != nil || result != "ready" {
		t.Fatalf("host result = %v, %v", result, err)
	}
	if err := <-sampled; err != nil {
		t.Fatal(err)
	}
	if result, err := second.Invoke(ctx, host, "relay", nil, nil); err != nil || wire.Str(wire.Obj(result)["content"]) != "ready" {
		t.Fatalf("direct host promise = %v, %v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"first timer", "second timer", "first microtask", "host result", "second microtask"}
	if !slices.Equal(trace, want) {
		t.Fatalf("callback order = %q, want %q", trace, want)
	}
}

func TestPluginTimerTickUsesLoadOrderAcrossIsolates(t *testing.T) {
	first, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	plugins := []*Isolate{first, second}
	trace := make(chan string, 8)
	config := PluginConfig{
		TimerPollInterval: func(bool) time.Duration { return 150 * time.Millisecond },
		Scheduler:         NewPluginScheduler(func() []*Isolate { return plugins }, nil),
		Log:               func(text string) { trace <- text },
	}
	const script = `
ada.registerTool({name: "arm"}, ({label}) => {
  setTimeout(() => {
    ada.log(label + " timer");
    Promise.resolve().then(() => ada.log(label + " microtask"));
    if (label === "first") setTimeout(() => ada.log("next tick"), 1);
  }, 10);
});
`
	for index, plugin := range plugins {
		if err := plugin.InitPlugin(fmt.Sprintf("timer%d.js", index), script, config, nil, ctx, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := second.Invoke(ctx, nil, "arm", wire.Object{"label": "second"}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := first.Invoke(ctx, nil, "arm", wire.Object{"label": "first"}, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"first timer", "second timer", "first microtask", "second microtask", "next tick"}
	var observed []string
	for range want {
		select {
		case event := <-trace:
			observed = append(observed, event)
		case <-ctx.Done():
			t.Fatalf("timer callbacks stopped after %q", observed)
		}
	}
	if !slices.Equal(observed, want) {
		t.Fatalf("callback order = %q, want %q", observed, want)
	}
}

func TestPluginReportsTimerErrorsAndRunsLaterCallbacks(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var notices []string
	config := PluginConfig{Log: func(text string) {
		notices = append(notices, text)
	}}
	if err := i.InitPlugin("timers.js", `
ada.registerTool({name: "timer_errors"}, async () => {
  const seen = [];
  await new Promise(done => {
    setTimeout(() => { throw new Error("first line\nsecond line"); }, 5);
    setTimeout(() => { throw "unicode " + "界".repeat(120); }, 5);
    setTimeout(() => { throw {toString() { throw Error("conversion failed"); }}; }, 5);
    setTimeout(() => { throw Symbol("diagnostic"); }, 5);
    setTimeout(() => {
      throw {toString() { return "custom message"; }, get stack() { seen.push("stack getter"); return "stack"; }};
    }, 5);
    setTimeout(() => { seen.push("later timer"); done(); }, 5);
  });
  return seen.join(",");
});
`, config, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err := i.Invoke(ctx, nil, "timer_errors", wire.Object{}, wire.Object{})
	if err != nil || got != "later timer" {
		t.Fatalf("timer sequence = %v, %v", got, err)
	}
	want := []string{
		"timer callback threw: Error: first line",
		"timer callback threw: unicode " + strings.Repeat("界", 97),
		"timer callback threw: [object Object]",
		"timer callback threw: Symbol(diagnostic)",
		"timer callback threw: [object Object]",
	}
	if !slices.Equal(notices, want) {
		t.Fatalf("timer notices = %q, want %q", notices, want)
	}
}

func TestPluginTimerRunsWhileIdleAndUnloadCancelsItsHostCall(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started, cancelled := make(chan struct{}), make(chan struct{})
	handler := deferredHost(func(ctx context.Context, name string, _ wire.Object) (any, error) {
		if name != "llm.complete" {
			t.Errorf("unexpected plugin host call %s", name)
		}
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	})
	if err := i.InitPlugin("timer.js", `setTimeout(() => ada.llm.complete({prompt:"fixture"}), 20);`, PluginConfig{}, nil, ctx, handler, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the idle timer did not fire")
	}
	i.Close()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("unloading the plugin did not cancel its call")
	}
}

func TestPluginsLoadAsClassicScripts(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("classic.js", `
"use strict";
var fixture = "script global";
const calledAtTopLevel = this === globalThis;
let strict = false;
try { undeclaredFixture = true; } catch (error) { strict = error instanceof ReferenceError; }
ada.registerTool({name:"classic"}, () => calledAtTopLevel && strict ? globalThis.fixture : "invalid scope");
new Promise(() => {});
`, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if value, err := i.Invoke(ctx, nil, "classic", wire.Object{}, wire.Object{}); err != nil || value != "script global" {
		t.Fatalf("script scope = %v, %v", value, err)
	}
}

func TestConcurrentPluginCallsUseTheirOwnSession(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("session.js", `
ada.registerTool({name:"remember"}, async (_, ctx) => {
  await new Promise(resolve => setTimeout(resolve, 20));
  const order = [];
  const options = Object.create({get session_id() { order.push("options"); return ctx.session_id; }});
  options.toJSON = () => { throw Error("unrelated options cannot be serialized"); };
  const result = await ada.tools.call({toJSON(key) { order.push(key); return "read"; }}, {
    toJSON(key) { order.push(key); return {key}; },
  }, options);
  if (order.join(",") !== "options,name,input") throw new Error("host argument order: " + order);
  return result;
});
`, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, session := range []string{"s_first", "s_second"} {
		go func() {
			value, err := i.Invoke(ctx, deferredHost(func(_ context.Context, _ string, input wire.Object) (any, error) {
				if got := wire.Str(input["session_id"]); got != session {
					return nil, fmt.Errorf("host call for %q reached %q", got, session)
				}
				if got := wire.Str(wire.Obj(input["input"])["key"]); got != "input" {
					return nil, fmt.Errorf("tool input was serialized under key %q", got)
				}
				return session, nil
			}), "remember", wire.Object{}, wire.Object{"session_id": session})
			if err == nil && value != session {
				err = fmt.Errorf("caller %q got %v", session, value)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func deferredHost(run func(context.Context, string, wire.Object) (any, error)) Handler {
	return func(name string, input wire.Object) (HostOperation, error) {
		return func(ctx context.Context) (any, error) { return run(ctx, name, input) }, nil
	}
}

func TestCancellingPluginToolPreservesStateAndTimers(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan struct{})
	err = i.InitPlugin("cancel.js", `
let count = 0;
ada.registerTool({name:"spin"}, () => {
  count++;
  setTimeout(() => count += 10, 15);
  ada.log("running");
  for (;;) {}
});
ada.registerTool({name:"recover"}, async () => {
  await new Promise(resolve => setTimeout(resolve, 40));
  return count;
});
`, PluginConfig{Log: func(string) { close(started) }}, nil, ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	turn, stopTurn := context.WithCancel(ctx)
	defer stopTurn()
	done := make(chan error, 1)
	go func() {
		_, err := i.Invoke(turn, nil, "spin", wire.Object{}, wire.Object{"session_id": "s_cancelled"})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the plugin tool did not start")
	}
	stopTurn()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled invocation: %v", err)
	}
	value, err := i.Invoke(ctx, nil, "recover", wire.Object{}, wire.Object{"session_id": "s_next"})
	if err != nil || value != float64(11) {
		t.Fatalf("plugin returned %v, error %v, want 11", value, err)
	}
}
