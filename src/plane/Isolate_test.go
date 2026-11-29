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
for (const name of ["Intl", "TextDecoder", "TextEncoder", "structuredClone", "setImmediate", "clearImmediate",
                    "__host_sync", "__host_call", "__host_register"]) {
  if (name in globalThis) throw new Error("unexpected global " + name);
}
const { now, timeOrigin } = performance;
const start = now();
if (start < 0 || now() < start || timeOrigin <= 0 || timeOrigin >= Date.now()) throw new Error("performance clock");
if (Object.keys(performance).join(",") !== "now,timeOrigin" || Reflect.set(performance, "timeOrigin", 0)) {
  throw new Error("performance properties");
}
const suppressed = SuppressedError(1, 2, "fixture", {cause: 3});
if (!Error.isError(suppressed) || suppressed.name !== "SuppressedError" || suppressed.message !== "fixture" ||
    suppressed.error !== 1 || suppressed.suppressed !== 2 || suppressed.cause !== 3) throw new Error("SuppressedError");
class Aborted extends DOMException {}
const aborted = new Aborted("fixture", "AbortError");
if (!(aborted instanceof Aborted && aborted instanceof Error) || Error.isError(aborted) ||
    aborted.name !== "AbortError" || aborted.message !== "fixture" || aborted.code !== DOMException.ABORT_ERR ||
    Object.prototype.toString.call(aborted) !== "[object DOMException]" || typeof aborted.stack !== "string") {
  throw new Error("DOMException");
}
const {escape} = RegExp;
const escapeDescriptor = Object.getOwnPropertyDescriptor(RegExp, "escape");
if (escape.name !== "escape" || escape.length !== 1 || !escapeDescriptor.writable ||
    escapeDescriptor.enumerable || !escapeDescriptor.configurable) throw new Error("RegExp.escape attributes");
if (/(fixture)/.exec("fixture")[1] !== "fixture" ||
    Object.getOwnPropertyNames(RegExp).sort().join(",") !== "escape,length,name,prototype") {
  throw new Error("RegExp static properties");
}
const boxedBigInt = Object(1000n);
boxedBigInt.toString = () => "fixture";
if (BigInt.prototype.toLocaleString !== Object.prototype.toLocaleString ||
    boxedBigInt.toLocaleString() !== "fixture") throw new Error("BigInt.toLocaleString");
const functionSource = Function.prototype.toString;
const nativeSuffix = "() {\n    [native code]\n}";
if (functionSource.call(escape) !== "function escape" + nativeSuffix ||
    functionSource.call(escape.bind(null)) !== "function bound escape" + nativeSuffix ||
    functionSource.call(new Proxy(escape, {get: (_, key) => key === "name" ? "proxied" : undefined})) !==
      "function proxied" + nativeSuffix ||
    functionSource.call(function fixture() { return 1; }) !== "function fixture() { return 1; }") {
  throw new Error("Function.prototype.toString result");
}
try {
  new RegExp.escape("fixture");
  throw new Error("RegExp.escape accepted new");
} catch (error) {
  if (!(error instanceof TypeError) || error.message !== "not a constructor") throw error;
}
for (const [input, escaped] of [
  ["", ""], ["1abc", "\\x31abc"], ["a-Z.[x]/", "\\x61\\x2dZ\\.\\[x\\]\\/"],
  ["\0\t\n\v\f\r ", "\\x00\\t\\n\\v\\f\\r\\x20"], ["é中\u2003\u2028\ufeff", "\\xe9中\\u2003\\u2028\\ufeff"],
  ["\ud800😀\udfff", "\\ud800\\ud83d\\ude00\\udfff"],
]) {
  if (escape(input) !== escaped || !new RegExp("^(?:" + escaped + ")$", "u").test(input)) {
    throw new Error("RegExp.escape result " + JSON.stringify(input));
  }
}
if (escape("\x7f") !== "\\" + "\x7f") throw new Error("RegExp.escape ASCII delete");
try {
  escape(new String("fixture"));
  throw new Error("RegExp.escape accepted an object");
} catch (error) {
  if (!(error instanceof TypeError) || error.message !== "not a string") throw error;
}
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
const pluginAPI = "version,config,log,registerTool,on,registerPrompt,registerAgent,registerCommand,tools,secret,fetch,llm,agents";
if (Object.keys(ada).join(",") !== pluginAPI || Object.keys(ada.config).join(",") !== "cwd,model,mode,plugin,options") {
  throw new Error("plugin API property order");
}
if (ada.registerTool.name !== "registerTool" || ada.registerTool.length !== 2) {
  throw new Error("registerTool function metadata");
}
if (ada.registerPrompt.fileName !== "<prelude>" || ada.registerPrompt.lineNumber !== 33 ||
    !String(setTimeout).includes('register("timer", JSON.stringify(')) {
  throw new Error("plugin prelude function source");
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
if (print !== console.log || print.fileName !== "<prelude>" || print.lineNumber !== 7 ||
    tools.call.fileName !== "<prelude>" || tools.call.lineNumber !== 10) {
  throw new Error("Codemode prelude function source");
}
`, time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPluginAndCodemodeLocaleMethods(t *testing.T) {
	const check = `
const compare = String.prototype.localeCompare;
const originals = String.prototype.normalize;
String.prototype.normalize = () => { throw new Error("overridden normalize"); };
for (const [left, right, want] of [
  ["ä", "z", 1], ["Z", "a", -1], ["e\u0301", "é", 0], ["\u212a", "K", 0],
  ["😀", "\uffff", 1], ["\ud800", "\ud801", -1], ["abc", "ab", 1],
]) {
  if (compare.call(left, right) !== want) throw new Error("localeCompare(" + left + ", " + right + ")");
}
String.prototype.normalize = originals;
const unused = { get length() { throw new Error("locales were read"); } };
const options = { get timeZone() { throw new Error("options were read"); } };
const boxed = new Number(12345.125);
boxed.toString = () => { throw new Error("overridden number toString"); };
if (boxed.toLocaleString(unused, options) !== "12345.125" || (-0).toLocaleString() !== "0") {
  throw new Error("number locale format");
}
const d = new Date("2020-01-02T03:04:05.678Z");
if (d.toLocaleString(unused, options) !== "01/02/2020, 10:34:05 AM" ||
    d.toLocaleDateString() !== "01/02/2020" || d.toLocaleTimeString() !== "10:34:05 AM" ||
    d.toString() !== "Thu Jan 02 2020 10:34:05 GMT+0730" || d.toTimeString() !== "10:34:05 GMT+0730" ||
    !Date().endsWith(" GMT+0730") ||
    new Date(NaN).toLocaleString() !== "Invalid Date") throw new Error("date locale format");
for (const [method, receiver, want] of [
  [compare, null, "null or undefined are forbidden"],
  [Number.prototype.toLocaleString, {}, "not a number"],
  [Date.prototype.toLocaleString, Date.prototype, "not a Date object"],
]) {
  let caught;
  try { method.call(receiver); } catch (error) { caught = error; }
  if (!(caught instanceof TypeError) || caught.message !== want) throw new Error("invalid receiver: " + want);
}
`
	for _, plugin := range []bool{true, false} {
		name := "codemode"
		if plugin {
			name = "plugin"
		}
		t.Run(name, func(t *testing.T) {
			isolate, err := NewIsolate(8)
			if err != nil {
				t.Fatal(err)
			}
			defer isolate.Close()
			isolate.rt.Realm().SetTimeZone(time.FixedZone("fixture", 7*3600+30*60+25))
			if plugin {
				err = isolate.InitPlugin("locale.js", check, PluginConfig{}, nil, t.Context(), nil, nil)
			} else {
				_, err = isolate.Code(t.Context(), check, time.Second, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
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
      if (error instanceof type && error.message === message) return;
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
  expectError(() => ada.on(cyclic, () => {}), TypeError, "circular reference");
  expectError(() => ada.on(cyclic), TypeError, "circular reference");
  expectError(() => ada.tools.call("", cyclic), TypeError, "circular reference");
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
  for (let i = 0; i < 10; ++i) clearTimeout(setTimeout(() => {}, 60_000));
  const cancelled = setTimeout(() => { fired = true; }, 1);
  clearTimeout(String(cancelled).split("").join("__"));
  const stringify = JSON.stringify;
  const seen = [];
  JSON.stringify = function (payload, ...args) {
    if (payload.id === "prompt") payload.text = "rewritten";
    if (Object.hasOwn(payload, "ms")) payload.ms = 0;
    if (payload.name === "agent") payload.input.task = "rewritten";
    seen.push(Object.keys(payload).join(","));
    return stringify(payload, ...args);
  };
  let child;
  try {
    ada.registerPrompt("prompt", "original");
    const set = Map.prototype.set;
    Map.prototype.set = () => { throw new Error("timer accessed the guest Map prototype"); };
    const timer = new Promise(resolve => setTimeout(resolve, 60_000));
    Map.prototype.set = set;
    await timer;
    child = await ada.agents.spawn({task:"original"}, {session_id:"fixture"});
  } finally {
    JSON.stringify = stringify;
  }
  await new Promise(resolve => setTimeout(resolve, 15));
  if (fired || seen.join(";") !== "id,text;ms,repeat;name,input,session_id" ||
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

func TestCollectionsGetOrInsert(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	if _, err := isolate.Code(t.Context(), `
const assert = (ok, label) => { if (!ok) throw new Error(label); };
const typeError = (fn, message) => {
  try { fn(); } catch (error) {
    assert(error instanceof TypeError && error.message === message, error.message);
    assert(!error.stack.includes("ada:collections"), "internal collection frame");
    return;
  }
  throw new Error("expected " + message);
};
for (const Collection of [Map, WeakMap]) {
  const map = new Collection();
  const key = {};
  const other = {};
  assert(map.getOrInsert(key, undefined) === undefined && map.has(key), "insert undefined");
  assert(map.getOrInsert(key, "replacement") === undefined, "present undefined");
  assert(map.getOrInsertComputed(key, () => { throw new Error("called on a hit"); }) === undefined, "skip callback on hit");
  assert(map.getOrInsertComputed(other, function (input) {
    "use strict";
    assert(this === undefined && input === other, "callback receiver or key");
    return "value";
  }) === "value" && map.get(other) === "value", "store computed value");
  typeError(() => map.getOrInsertComputed(key, null), "not a function");
  typeError(() => Collection.prototype.getOrInsert.call({}, key, 1), Collection.name + " object expected");
  for (const name of ["getOrInsert", "getOrInsertComputed"]) {
    const descriptor = Object.getOwnPropertyDescriptor(Collection.prototype, name);
    assert(descriptor.value.name === name && descriptor.value.length === 2 && descriptor.writable &&
      descriptor.configurable && !descriptor.enumerable && !Object.hasOwn(descriptor.value, "prototype"), name);
  }
}
const map = new Map();
map.getOrInsertComputed("first", key => {
  map.set(key, "callback value");
  map.set("second", 2);
  return 1;
});
assert([...map.keys()].join(",") === "second,first" && map.get("first") === 1, "replace callback insertion");
assert(map.getOrInsertComputed(-0, key => Object.is(key, 0)), "normalize negative zero");
assert(map.getOrInsert(NaN, true) && map.getOrInsert(NaN, false), "NaN key");
const interrupted = new Error("callback failed");
try {
  map.getOrInsertComputed("error", key => { map.set(key, 3); throw interrupted; });
  throw new Error("expected callback error");
} catch (error) {
  assert(error === interrupted && map.get("error") === 3, "preserve callback effects on failure");
}
const weak = new WeakMap();
for (const key of [Symbol("local"), Symbol.iterator]) {
  assert(weak.getOrInsert(key, "symbol") === "symbol" && weak.get(key) === "symbol", "weak symbol key");
}
for (const key of [null, 1, Symbol.for("registered")]) {
  typeError(() => weak.getOrInsertComputed(key, () => { throw new Error("called for invalid key"); }),
    "invalid value used as WeakMap key");
}
`, time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDisposableStackLifecycle(t *testing.T) {
	const script = `
const sync = new DisposableStack();
const trace = [];
const resource = {
  [Symbol.dispose]() { trace.push(this === resource ? "resource" : "wrong receiver"); },
};
if (sync.use(resource) !== resource) throw new Error("use must return its resource");
sync.adopt("adopted", value => trace.push(value));
sync.defer(() => trace.push("deferred"));
const moved = sync.move();
sync.dispose();
if (!sync.disposed || moved.disposed || trace.length !== 0) throw new Error("move must transfer ownership");
moved[Symbol.dispose]();
moved.dispose();
if (trace.join(",") !== "deferred,adopted,resource") throw new Error("synchronous cleanup order");

const stack = new AsyncDisposableStack();
const later = [];
stack.defer(() => { later.push("last"); return Promise.reject("last"); });
stack.use({
  [Symbol.dispose]() {
    later.push("fallback");
    return { get then() { throw new Error("fallback must ignore its return value"); } };
  },
});
stack.use({
  [Symbol.asyncDispose]() {
    later.push("first");
    return Promise.reject("first");
  },
});
const promise = stack[Symbol.asyncDispose]();
if (!stack.disposed || later.join(",") !== "first") throw new Error("first cleanup runs synchronously");
try {
  await promise;
  throw new Error("expected cleanup to reject");
} catch (error) {
  if (!(error instanceof SuppressedError) || error.error !== "last" || error.suppressed !== "first") throw error;
}
await stack.disposeAsync();
if (later.join(",") !== "first,fallback,last") throw new Error("asynchronous cleanup order");

let closed = false;
const iterator = (async function* () {
  try { yield 1; } finally { closed = true; }
})();
await iterator.next();
await iterator[Symbol.asyncDispose]();
if (!closed) throw new Error("async iterator did not close");
return "ok";
`
	testIsolateScopes(t, script)
}

func TestIteratorLifecycle(t *testing.T) {
	const script = `
const calls = [];
const input = {
  [Symbol.iterator]() { calls.push("open"); return this; },
  next() { calls.push("next"); return { value: 2, done: false }; },
  return() { calls.push("close"); return {}; },
};
const mapped = Iterator.concat(input).map((value, index) => value + index).take(2);
if (calls.length) throw new Error("iterator opened before being consumed");
if (mapped.toArray().join(",") !== "2,3" || calls.join(",") !== "open,next,next,close") {
  throw new Error("iterator did not consume and close exactly once");
}
let cleanup, caught;
const failure = new Error("bad callback");
try {
  Iterator.from({
    next() { return { value: 1, done: false }; },
    return() { cleanup = true; throw new Error("close failure"); },
  }).map(() => { throw failure; }).next();
} catch (error) {
  caught = error;
}
if (!cleanup || caught !== failure) throw new Error("callback failure did not close the source");
const values = Iterator.from([1, 2, 3]).chunks(2).toArray();
if (JSON.stringify(values) !== "[[1,2],[3]]") throw new Error("partial chunk was lost");
if (JSON.stringify(Iterator.from([1, 2]).windows(3, "allow-partial").toArray()) !== "[[1,2]]") {
  throw new Error("partial window was lost");
}
const keyed = Iterator.zipKeyed({a: [1, 2], b: [3]}, {mode: "longest", padding: {b: 4}});
const next = keyed.next;
try {
  new next();
  throw new Error("zip next accepted construction");
} catch (error) {
  if (!(error instanceof TypeError)) throw error;
}
const first = next().value;
const second = next().value;
if (Object.getPrototypeOf(first) !== null || first.a !== 1 || first.b !== 3 ||
    second.a !== 2 || second.b !== 4 || !next().done) throw new Error("unexpected keyed zip result");
try {
  Iterator.zip([[1, 2], [3]], {mode:"strict"}).toArray();
  throw new Error("strict zip accepted differing lengths");
} catch (error) {
  if (!(error instanceof TypeError) || error.message !== "mismatched inputs") throw error;
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestErrorStackProperties(t *testing.T) {
	const script = `
const inherited = Object.getOwnPropertyDescriptor(Error.prototype, "stack");
if (inherited.enumerable || !inherited.configurable || inherited.get.name !== "get stack" ||
    inherited.set.name !== "set stack") throw new Error("incorrect stack accessor descriptor");

function make() { return new SuppressedError("cleanup", "body", "fixture"); }
const errors = [new Error("fixture"), new TypeError("fixture"), new AggregateError([], "fixture"), make()];
for (const error of errors) {
  if (Object.hasOwn(error, "stack") || !Error.isError(error)) throw new Error("expected an inherited error stack");
  const stack = error.stack;
  if (!stack.startsWith("    at ") || !stack.endsWith("\n")) throw new Error("expected a frame-only stack");
  if (typeof ada === "object" && !stack.includes("(<prelude>:")) throw new Error("plugin callback frame is missing");
  try {
    Reflect.set(error, "stack", 7);
    throw new Error("stack setter accepted a number");
  } catch (error) {
    if (!(error instanceof TypeError) || error.message !== "Error.prototype.stack setter expects a string") throw error;
  }
  error.stack = "replacement";
  if (!Object.keys(error).includes("stack") || error.stack !== "replacement") throw new Error("expected an own override");
  delete error.stack;
  if (error.stack !== stack) throw new Error("deleting the override lost the original stack");
}
const dom = new DOMException("fixture");
const descriptor = Object.getOwnPropertyDescriptor(dom, "stack");
if (descriptor.enumerable || !descriptor.writable || typeof descriptor.value !== "string" ||
    DOMException.prototype.stack !== undefined) {
  throw new Error("expected a DOMException data property");
}
Error.stackTraceLimit = 0;
try { null.fail(); } catch (error) {
  if (error.stack.includes("    at ")) throw new Error("VM error ignored the trace limit");
}
Error.stackTraceLimit = "1";
if (make().stack.split("\n").length !== 2) throw new Error("trace limit was not coerced");
let prepared = 0;
Error.prepareStackTrace = (error, frames) => {
  prepared++;
  if (!Error.isError(error) || frames.length !== 1 || frames[0].getFunction() !== make ||
      frames[0].getFunctionName() !== "make" || frames[0].isNative() ||
      Object.prototype.toString.call(frames[0]) !== "[object CallSite]") throw new Error("bad frame");
  return frames[0];
};
const custom = make();
if (prepared !== 1 || custom.stack?.getFunctionName() !== "make") throw new Error("stack was not prepared at construction");
Error.prepareStackTrace = undefined;
const target = {};
Error.captureStackTrace(target);
const captured = Object.getOwnPropertyDescriptor(target, "stack");
if (captured.enumerable || !captured.writable || typeof captured.value !== "string") {
  throw new Error("captureStackTrace must define a data property");
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestImplicitExceptions(t *testing.T) {
	const script = `
const fail = () => null.field;
const expected = "cannot read property 'field' of null";
try {
  fail();
} catch ({message, stack}) {
  if (message !== expected || !stack.startsWith("    at fail (")) {
    throw new Error("incorrect error in destructuring catch");
  }
}

const check = error => {
  if (!(error instanceof TypeError) || error.message !== expected || Object.hasOwn(error, "stack")) {
    throw new Error("incorrect implicit error: " + error);
  }
};
await Promise.resolve().then(fail).catch(check);
const [result] = await Promise.allSettled([Promise.resolve().then(fail)]);
check(result.reason);

try {
  eval("const amount = 1; amount++;");
} catch (error) {
  if (error.message !== "'amount' is read-only") throw error;
}

const explicit = new TypeError("Cannot read properties of null (reading 'field')");
explicit.stack = "custom stack";
const same = await Promise.reject(explicit).catch(error => error);
if (same !== explicit || same.message === expected || same.stack !== "custom stack") {
  throw new Error("explicit error was changed");
}

let prepared = 0;
Error.stackTraceLimit = "1";
Error.prepareStackTrace = (error, frames) => {
  prepared++;
  return [error.message, frames.map(frame => frame.getFunctionName())];
};
let cleanedUp = false;
try {
  try {
    fail();
  } finally {
    cleanedUp = true;
  }
} catch (error) {
  if (!cleanedUp || prepared !== 1 || error.stack?.[0] !== expected ||
      error.stack?.[1]?.join(",") !== "fail") {
    throw "incorrect prepared stack during unwinding";
  }
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestNativeBuiltinDiagnostics(t *testing.T) {
	const script = `
const cases = [
  [() => decodeURI("%2"), URIError, "expecting hex digit"],
  [() => decodeURIComponent("%E2%8"), URIError, "expecting hex digit"],
  [() => decodeURI("%E2%82"), URIError, "expecting %"],
  [() => decodeURIComponent("%C3x"), URIError, "expecting %"],
  [() => decodeURI("%E2%28"), URIError, "malformed UTF-8"],
  [() => decodeURIComponent("%ED%A0%80"), URIError, "malformed UTF-8"],
  [() => encodeURI("\ud800"), URIError, "expecting surrogate pair"],
  [() => encodeURIComponent("\udc00"), URIError, "invalid character"],
  [() => new Date(NaN).toISOString(), RangeError, "Date value is NaN"],
  [() => Date.prototype.toDateString.call({}), TypeError, "not a Date object"],
  [() => String.prototype.toLowerCase.call(null), TypeError, "null or undefined are forbidden"],
  [() => "a".repeat(-2), RangeError, "invalid repeat count"],
  [() => (42).toFixed(101), RangeError, "invalid number of digits"],
  [() => (42).toString(1), RangeError, "toString() radix argument must be between 2 and 36"],
  [() => [1,2].with(2, 3), RangeError, "invalid array index: 2"],
  [() => new Uint8Array(-1), RangeError, "invalid array index"],
  [() => { throw new RangeError("Invalid time value"); }, RangeError, "Invalid time value"],
];
for (const [fn, kind, message] of cases) {
  let caught;
  try { fn(); } catch (error) { caught = error; }
  if (!(caught instanceof kind) || caught.message !== message) throw new Error("expected " + message + ", got " + caught);
}
if (decodeURI("%3f%2f%20%EF%BF%BD") !== "%3f%2f �" ||
    decodeURIComponent("%3f%2f%20%F0%9F%98%80") !== "?/ 😀" || encodeURIComponent("😀") !== "%F0%9F%98%80") {
  throw new Error("valid URI round trip");
}
for (const date of ["-000000-01-01", " -000000/01/01 ", "-00"]) {
  if (!Number.isNaN(Date.parse(date)) || !Number.isNaN(new Date(date).getTime())) throw new Error("accepted a negative zero year");
}
if (new Date("+000000-01-01").getUTCFullYear() !== 0 || new Date("-000001-01-01").getUTCFullYear() !== -1 ||
    Date.parse("2020-01-02T03:04:05-00:00") !== Date.parse("2020-01-02T03:04:05Z")) throw new Error("valid signed year or zone");
return "ok";
`
	testIsolateScopes(t, script)
}

func TestPluginAndCodemodeAtomics(t *testing.T) {
	const script = `
const names = "add,and,or,sub,xor,exchange,compareExchange,load,store,isLockFree,pause,wait,notify";
if (Object.getOwnPropertyNames(Atomics).join(",") !== names) throw new Error("Atomics properties");
const { value: pause, writable, enumerable, configurable } = Object.getOwnPropertyDescriptor(Atomics, "pause");
if (pause.name !== "pause" || pause.length !== 0 || !writable || enumerable || !configurable ||
    String(pause) !== "function pause() {\n    [native code]\n}") throw new Error("Atomics.pause attributes");
if (pause() !== undefined) throw new Error("Atomics.pause return value");
for (const hint of [undefined, -1, -0, 0, 7, 1e25]) {
  if (pause(hint) !== undefined) throw new Error("Atomics.pause rejected an integral hint");
}
const data = new Int32Array(new SharedArrayBuffer(8));
const local = new Int32Array(2);
const large = new BigUint64Array(new SharedArrayBuffer(8));
if (Atomics.store(data, 0, 4294967297) !== 4294967297 || Atomics.add(data, 0, 2) !== 1 ||
    Atomics.load(data, 0) !== 3 || Atomics.notify(data, 0, 1) !== 0 || Atomics.notify(local, 0, 1) !== 0 ||
    Atomics.store(large, 0, 18446744073709551616n) !== 18446744073709551616n ||
    Atomics.add(large, 0, 5n) !== 0n || Atomics.load(large, 0) !== 5n) {
  throw new Error("Atomics integer operations");
}
const hints = [null, "1", 1n, 1.5, NaN, Infinity, Symbol("hint"), {
  valueOf() { throw new Error("hint was coerced"); },
}];
const cases = [
  ...hints.map(hint => [() => pause(hint), TypeError, "not an integral number"]),
  [() => new pause(), TypeError, "not a constructor"],
  [() => Atomics.load({}, 0), TypeError, "integer TypedArray expected"],
  [() => Atomics.load(new Float32Array(2), 0), TypeError, "integer TypedArray expected"],
  [() => Atomics.load(data, 2), RangeError, "out-of-bound access"],
  [() => Atomics.wait(new Uint8Array(2), 0, 0, 1), TypeError, "integer TypedArray expected"],
  [() => Atomics.wait(local, 0, 0, 1), TypeError, "not a SharedArrayBuffer TypedArray"],
  [() => Atomics.wait(data, 0, 0, 1), TypeError, "cannot block in this thread"],
];
for (const [fn, kind, message] of cases) {
  let caught;
  try { fn(); } catch (error) { caught = error; }
  if (!(caught instanceof kind) || caught.message !== message) throw new Error("expected " + message + ", got " + caught);
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestInternalErrorConstructorAndRejection(t *testing.T) {
	const script = `
class Subclass extends InternalError {}
const error = InternalError("fixture", {cause: 17});
if (InternalError.length !== 1 || Object.getPrototypeOf(InternalError) !== Error ||
    Object.getPrototypeOf(InternalError.prototype) !== Error.prototype ||
    !Error.isError(error) || !Error.isError(new Subclass()) || !(error instanceof InternalError) ||
    error.cause !== 17 || String(error) !== "InternalError: fixture" ||
    Reflect.ownKeys(error).join(",") !== "message,cause") {
  throw new Error("invalid InternalError object");
}
if (await Promise.reject(error).catch(value => value) !== error) {
  throw new Error("explicit rejection changed the thrown value");
}
let ran = false;
const rejected = await new Promise(() => {
  try { throw error; } finally { ran = true; }
}).catch(value => value);
if (ran || rejected !== error) throw new Error("Promise executor unwound incorrectly");

const spoof = Object.setPrototypeOf(new Error("fixture"), InternalError.prototype);
try { throw spoof; }
catch (value) {
  if (value === spoof) return "ok";
}
throw new Error("ordinary error became uncatchable");
`
	testIsolateScopes(t, script)
}

func TestInternalErrorCodemodeUnwinding(t *testing.T) {
	tests := []struct {
		name, script, value, error string
		wantNotice                 bool
	}{
		{name: "direct", script: `try { throw new InternalError("fixture"); } catch (e) { print("caught"); } finally { print("finally"); }`,
			error: "InternalError: fixture"},
		{name: "after await", script: `await 0; try { throw new InternalError("fixture"); } finally { print("finally"); }`,
			error: "timed out after 200 ms (wall clock, including awaited tool calls)", wantNotice: true},
		{name: "reaction", script: `await Promise.resolve().then(() => { throw new InternalError("fixture"); }).catch(() => print("caught"));`,
			error: "timed out after 200 ms (wall clock, including awaited tool calls)", wantNotice: true},
		{name: "sibling after resumed async",
			script: `(async () => { await 0; throw new InternalError("fixture"); })(); return await Promise.resolve().then(() => "sibling");`,
			value:  `"sibling"`, wantNotice: true},
		{name: "sibling after thenable",
			script: `(async () => { await { then() { throw new InternalError("fixture"); } }; })(); return await Promise.resolve().then(() => "sibling");`,
			value:  `"sibling"`, wantNotice: true},
		{name: "async generator rejects its request",
			script: `const gen = (async function*() { try { await 0; throw new InternalError("fixture"); } finally { print("finally"); } })(); return await gen.next().catch(error => error.name);`,
			value:  `"InternalError"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate, err := NewIsolate(8)
			if err != nil {
				t.Fatal(err)
			}
			defer isolate.Close()
			var notices []string
			result, err := isolate.CodeWithNotice(t.Context(), tt.script, 200*time.Millisecond, nil, func(s string) {
				notices = append(notices, s)
			})
			if len(result.logs) != 0 || result.value != tt.value {
				t.Fatalf("result = %q with logs %v", result.value, result.logs)
			}
			var message string
			if err != nil {
				message, _, _ = strings.Cut(err.Error(), "\n")
			}
			if message != tt.error {
				t.Fatalf("error = %v, want %q", err, tt.error)
			}
			if tt.wantNotice && (len(notices) != 1 || notices[0] != "codemode: unhandled error in job: InternalError: fixture") ||
				!tt.wantNotice && len(notices) != 0 {
				t.Fatalf("notices = %v", notices)
			}
		})
	}
}

func TestInternalErrorPluginPreservesPendingTimer(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const script = `
ada.registerTool({name:"failed"}, async () => {
  await Promise.resolve().then(() => { throw new InternalError("fixture"); });
});
ada.registerTool({name:"late"}, async () => {
  await new Promise(resolve => setTimeout(resolve, 10));
  throw new InternalError("fixture");
});
ada.registerTool({name:"sibling"}, () => {
  Promise.resolve().then(() => { throw new InternalError("fixture"); });
  return new Promise(resolve => setTimeout(() => resolve("sibling"), 20));
});
`
	if err := isolate.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"failed", "late"} {
		if _, err := isolate.Invoke(ctx, nil, name, wire.Object{}, wire.Object{}); err == nil ||
			err.Error() != "the call can never finish (its promise was dropped, or the plugin was unloaded)" {
			t.Fatalf("incomplete plugin call %q = %v", name, err)
		}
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
		if message == "unhandled error in job: InternalError: awaiting release" {
			close(started)
		}
	}}
	const script = `
let pending;
ada.registerTool({name:"retain"}, () => {
  let finish;
  pending = new Promise(resolve => { finish = resolve; });
  pending.finish = finish;
  pending.then = () => { throw new Error("overridden then was called"); };
  Promise.resolve().then(() => { throw new InternalError("awaiting release"); });
  return pending;
});
ada.registerTool({name:"release"}, () => {
  pending.finish("retained");
  pending = undefined;
  return {data:"ok", then(){throw new Error("ordinary object was awaited");}};
});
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

func TestPluginPromiseIgnoresCustomConstructor(t *testing.T) {
	isolate, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer isolate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const script = `
let lookups = 0;
function forbidden() { lookups++; throw new Error("constructor lookup"); }
class Custom extends Promise { static get [Symbol.species]() { return forbidden(); } }
ada.registerTool({name:"settled"}, () => Object.freeze(new Custom(resolve => resolve("settled"))));
ada.registerTool({name:"rejected"}, () => new Custom((_, reject) => {
  const reason = new Error("fixture rejected");
  reason.stack = "custom frame";
  reject(reason);
}));
function pending(freeze) {
  const trace = [];
  const promise = new Custom(resolve => queueMicrotask(() => {
    resolve({toJSON(){return [trace, lookups, Custom.prototype.constructor === Custom];}});
    queueMicrotask(() => trace.push("later"));
  }));
  return freeze(promise);
}
ada.registerTool({name:"subclass"}, () => pending(promise => promise));
ada.registerTool({name:"frozen"}, () => pending(Object.freeze));
ada.registerTool({name:"immutable"}, () => pending(promise => Object.defineProperty(promise, "constructor", {get:forbidden})));
ada.registerTool({name:"dropped"}, () => Object.defineProperty(new Custom(() => {}), "constructor", {get:forbidden}));
function asyncCompletion(rejected) {
  const trace = [];
  const promise = (async () => {
    await 0;
    if (rejected) throw {toString(){return trace.join(",") || "earlier";}};
    return {toJSON(){return [trace, lookups, Custom.prototype.constructor === Custom];}};
  })();
  (async () => { await 0; })().then(() => trace.push("later"));
  return Object.defineProperty(promise, "constructor", {get:forbidden});
}
ada.registerTool({name:"async-fulfill"}, () => asyncCompletion(false));
ada.registerTool({name:"async-reject"}, () => asyncCompletion(true));
`
	if err := isolate.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"settled", "subclass", "frozen", "immutable", "async-fulfill"} {
		t.Run(name, func(t *testing.T) {
			result, err := isolate.InvokeJSON(ctx, nil, name, wire.Object{}, wire.Object{})
			want := `[[],0,true]`
			if name == "settled" {
				want = `"settled"`
			}
			if err != nil || string(result) != want {
				t.Fatalf("result = %s, %v, want %s", result, err, want)
			}
		})
	}
	for _, tt := range []struct{ name, want string }{
		{"rejected", "Error: fixture rejected\ncustom frame"},
		{"dropped", "the call can never finish (its promise was dropped, or the plugin was unloaded)"},
		{"async-reject", "earlier"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := isolate.InvokeJSON(ctx, nil, tt.name, wire.Object{}, wire.Object{}); err == nil || err.Error() != tt.want {
				t.Fatalf("error = %v, want %s", err, tt.want)
			}
		})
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
  return Object.defineProperty(promise, "constructor", {get(){throw new Error("constructor was read");}});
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

func TestFinalizationRegistryQueuesCleanupBeforeAwait(t *testing.T) {
	testIsolateScopes(t, `
const trace = [];
const registry = new FinalizationRegistry(value => trace.push(value));
const token = {};
queueMicrotask(() => trace.push("earlier"));
function registerTemporaryTargets() {
  const removed = {}, target = {};
  registry.register(removed, "removed", token);
  if (!registry.unregister(token) || registry.unregister(token)) throw new Error("unregister result");
  registry.register(target, "first");
  registry.register(target, "second");
}
registerTemporaryTargets();
trace.push("synchronous");
await 0;
if (trace.join(",") !== "synchronous,earlier,second,first") throw new Error("cleanup ordering: " + trace);
function makeWeakRef() {
  const target = {};
  const ref = new WeakRef(target);
  if (ref.deref() !== target) throw new Error("live weak reference");
  return ref;
}
if (makeWeakRef().deref() !== undefined) throw new Error("weak reference retained its target");
if (new WeakRef(Symbol.iterator).deref() !== Symbol.iterator) throw new Error("well-known symbol");
return "ok";
`)
}

func TestFinalizationRegistryReleasesAwaitTemporary(t *testing.T) {
	testIsolateScopes(t, `
const trace = [];
const registry = new FinalizationRegistry(value => trace.push(value));
let object = {};
registry.register(object, "object");
object = null;
await 0;
if (trace.join(",") !== "object") throw new Error("object cleanup: " + trace);
let symbol = Symbol("fixture");
registry.register(symbol, "symbol");
symbol = null;
await 0;
if (trace.join(",") !== "object,symbol") throw new Error("symbol cleanup: " + trace);
let target = {};
const ref = new WeakRef(target);
registry.register(target, "weak");
target = null;
await 0;
if (ref.deref() !== undefined || trace.join(",") !== "object,symbol,weak") {
  throw new Error("weak reference cleanup: " + trace);
}
const retained = {};
const live = new WeakRef(retained);
registry.register(retained, "retained");
await 0;
if (live.deref() !== retained || trace.includes("retained")) throw new Error("lost a live target");
let first = {}, second = {}, third = {};
registry.register(third, "third");
registry.register(third, "third again");
registry.register(first, "first");
registry.register(second, "second");
first = null;
second = null;
third = null;
await 0;
if (trace.slice(3).join(",") !== "first,second,third again,third") {
  throw new Error("multiple target cleanup order: " + trace);
}
const fields = {one:{}, two:{}};
registry.register(fields.two, "two");
registry.register(fields.one, "one");
fields.two = null;
delete fields.one;
await 0;
if (trace.slice(-2).join(",") !== "two,one") throw new Error("property cleanup order: " + trace);
return "ok";
`)
}

func TestFinalizationRegistryReleasesCompletedJobHold(t *testing.T) {
	testIsolateScopes(t, `
const trace = [];
const registry = new FinalizationRegistry(value => trace.push(typeof value === "object" ? "outer" : value));
function registerTargets() {
  const outer = {}, inner = {};
  registry.register(inner, "inner");
  registry.register(outer, {inner});
}
registerTargets();
(async () => { await 0; })().then(() => trace.push("after"));
await 0;
if (trace.join(",") !== "outer") throw new Error("held target cleared early: " + trace);
await 0;
if (trace.join(",") !== "outer,inner,after") throw new Error("held target cleanup order: " + trace);
return "ok";
`)
}

func TestJSONParseDiagnosticsAndReviver(t *testing.T) {
	const script = `
let coerced = 0;
const input = {
  toString() {
    coerced++;
    return '{"x":1.2e+2,"removed":2,"changed":3,"array":[-0,"\\uD800"],"dup":42,"dup":4.2e1}';
  }
};
const sources = [];
const value = JSON.parse(input, function (key, value, context) {
  if (arguments.length !== 3 || Object.getPrototypeOf(context) !== Object.prototype) {
    throw new Error("invalid reviver arguments");
  }
  sources.push([key, context.source ?? null]);
  if (key === "x") this.changed = 17;
  if (key === "removed") return undefined;
  return value;
});
const expected = [["x", "1.2e+2"], ["removed", "2"], ["changed", null], ["0", "-0"],
  ["1", '"\\uD800"'], ["array", null], ["dup", "42"], ["", null]];
if (coerced !== 1 || JSON.stringify(sources) !== JSON.stringify(expected) ||
    value.changed !== 17 || "removed" in value || !Object.is(value.array[0], -0) ||
    value.array[1].charCodeAt(0) !== 0xd800) {
  throw new Error("invalid result or reviver source");
}

const cases = [
  ["{", "Expected property name or '}' in JSON at position 1 (line 1 column 2)", "1:2"],
  ["1 2", "unexpected data at the end", "1:3"],
  ['["🍕", !]', "unexpected token: '!'", "1:10"],
  ["[\r\n1\r\n2]", "Expected ',' or ']' after array element in JSON at position 6 (line 3 column 2)", "3:1"],
  ['"\\uAB??"', "Bad Unicode escape in JSON at position 5 (line 1 column 6)", "1:1"],
];
for (const [input, message, position] of cases) {
  try {
    JSON.parse(input);
    throw new Error("invalid JSON was accepted");
  } catch (error) {
    if (!(error instanceof SyntaxError) || error.message !== message || Object.hasOwn(error, "stack") ||
        !error.stack.startsWith("    at <input>:" + position + "\n    at parse (native)\n")) throw error;
  }
}
Error.stackTraceLimit = "2";
Error.prepareStackTrace = (error, frames) => frames.map(frame => [
  frame.getFunctionName(), frame.getFileName(), frame.getLineNumber(), frame.getColumnNumber(), frame.isNative()
]);
try {
  JSON.parse("{", () => { throw new Error("reviver called on invalid JSON"); });
  throw new Error("invalid JSON was accepted");
} catch (error) {
  if (!(error instanceof SyntaxError) ||
      JSON.stringify(error.stack) !== JSON.stringify([[null, "<input>", 1, 2, false], ["parse", null, null, null, true]])) {
    throw error;
  }
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestRawJSON(t *testing.T) {
	const script = `
const createdByGetter = JSON.stringify({get x() { return JSON.rawJSON("1e+4"); }});
const raw = JSON.rawJSON("9007199254740993");
const desc = Object.getOwnPropertyDescriptor(raw, "rawJSON");
if (createdByGetter !== '{"x":1e+4}' || !JSON.isRawJSON(raw) || JSON.isRawJSON(new Proxy(raw, {})) ||
    JSON.isRawJSON({rawJSON: raw.rawJSON}) || Object.getPrototypeOf(raw) !== null ||
    !Object.isFrozen(raw) || desc.writable || !desc.enumerable || desc.configurable) {
  throw new Error("invalid raw JSON object");
}

const seen = [];
const replaced = JSON.stringify({
  a: 1,
  b: {toJSON(key) { seen.push(key); return raw; }},
  c: 3,
}, function (key, value) {
  seen.push([key, arguments.length, JSON.isRawJSON(value)]);
  if (key === "a") return JSON.rawJSON("-0.0e+2");
  if (key === "c") return undefined;
  return value;
});
const expected = [["",2,false],["a",2,false],"b",["b",2,true],["c",2,false]];
if (replaced !== '{"a":-0.0e+2,"b":9007199254740993}' || JSON.stringify(seen) !== JSON.stringify(expected) ||
    JSON.stringify({z:raw,a:[raw]}, ["a", "z"], 2) !== '{\n  "a": [\n    9007199254740993\n  ],\n  "z": 9007199254740993\n}' ||
    JSON.stringify([JSON.rawJSON('"\\ud800"')]) !== '["\\ud800"]') {
  throw new Error("raw JSON literal was changed");
}

const frames = [];
Error.prepareStackTrace = (_, stack) => {
  frames.push(stack[0]?.getFileName() ?? stack[0]?.getFunctionName());
};
try {
  JSON.rawJSON("01");
  throw new Error("invalid raw JSON was accepted");
} catch (error) {
  if (!(error instanceof SyntaxError) || error.message !== "invalid rawJSON string" ||
      frames.join(",") !== "<input>,rawJSON") throw error;
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestRawJSONPluginToolResult(t *testing.T) {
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
  return {z:JSON.rawJSON("9007199254740993"), a:[JSON.rawJSON("-0.0e+2")], text:JSON.rawJSON('"\uD800"')};
});
`
	if err := i.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	result, err := i.InvokeJSON(ctx, nil, "fixture", wire.Object{}, wire.Object{})
	want := `{"z":9007199254740993,"a":[-0.0e+2],"text":"` + "\xed\xa0\x80" + `"}`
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
	for _, tc := range []struct{ name, message string }{
		{"big", "TypeError: BigInt are forbidden in JSON.stringify"},
		{"cyclic", "TypeError: circular reference"},
	} {
		result, err := i.InvokeJSON(ctx, nil, tc.name, wire.Object{}, wire.Object{})
		if err != nil || !strings.HasPrefix(wire.Str(wire.Parse(string(result))["error"]), tc.message) {
			t.Errorf("plugin tool %s returned %s, %v", tc.name, result, err)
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
function helper() { throw new Error("sync fixture"); }
ada.registerTool({name:"sync"}, function run() { helper(); });
ada.registerTool({name:"implicit"}, () => null.missing);
ada.registerTool({name:"object"}, () => {
  throw { toString() { return "custom detail"; }, stack: " \u00a0custom frame\u00a0\n" };
});
const unprintable = { toString() { throw new Error("coercion failed"); }, stack: "unused stack" };
ada.registerTool({name:"unprintable"}, () => { throw unprintable; });
ada.registerTool({name:"async_unprintable"}, async () => { throw unprintable; });
ada.registerTool({name:"primitive"}, () => { throw "primitive fixture"; });
ada.registerTool({name:"healthy"}, () => "still running");
`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("fixture.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, message string
		frames        []string
	}{
		{"sync", "Error: sync fixture", []string{"at helper (fixture:", "at run (fixture:"}},
		{"implicit", "TypeError: cannot read property 'missing' of null", []string{"at <anonymous> (fixture:"}},
		{"object", "custom detail\n\u00a0custom frame\u00a0", nil},
		{"unprintable", "InternalError: out of memory", nil},
		{"async_unprintable", "InternalError: out of memory", nil},
		{"primitive", "primitive fixture", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := i.InvokeJSON(ctx, nil, tc.name, wire.Object{}, wire.Object{}); err == nil {
				t.Fatal("plugin tool did not report a throw")
			} else if len(tc.frames) == 0 {
				if err.Error() != tc.message {
					t.Fatalf("error = %q, want %q", err, tc.message)
				}
			} else {
				if !strings.HasPrefix(err.Error(), tc.message+"\n") {
					t.Fatalf("error = %q, want message %q and a guest stack", err, tc.message)
				}
				for _, frame := range tc.frames {
					if !strings.Contains(err.Error(), frame) {
						t.Errorf("error %q is missing frame %q", err, frame)
					}
				}
			}
		})
	}
	if result, err := i.Invoke(ctx, nil, "healthy", wire.Object{}, wire.Object{}); err != nil || result != "still running" {
		t.Fatalf("plugin did not recover after the errors: %v, %v", result, err)
	}
}

func TestPluginConstructorStackPositions(t *testing.T) {
	i, err := NewIsolate(8)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	const script = `
ada.registerTool({name:"positions"}, () => {
  const named = { Error };
  return [
    new Error("simple").stack,
    new /* line break */
      Error().stack,
    new (Error)().stack,
    new named.Error().stack,
    new Error(...["spread"]).stack,
    new /* 東京 */ Error().stack,
  ].map(stack => stack.split("\n")[0].trim());
});
`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := i.InitPlugin("positions.js", script, PluginConfig{}, nil, ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	result, err := i.InvokeJSON(ctx, nil, "positions", wire.Object{}, wire.Object{})
	want := `["at <anonymous> (positions:5:9)","at <anonymous> (positions:7:7)","at <anonymous> (positions:8:10)","at <anonymous> (positions:9:9)","at <anonymous> (positions:10:9)","at <anonymous> (positions:11:22)"]`
	if err != nil || string(result) != want {
		t.Fatalf("stack frames = %s, %v\nwant %s", result, err, want)
	}
}

func TestCallStackPositionsInResourceScope(t *testing.T) {
	const script = `
function fail() { throw new Error("fixture"); }
const first = 1, second = 2;
function trace(fn) {
  try { fn(); } catch (error) { return error.stack.split("\n")[1].trim(); }
}
const spaced = () => fail(first +( 123 ));
const append = () => {
  using item = null;
  return fail(first, second);
};
class Child extends fail {
  constructor() { super(first); }
}
const plugin = typeof ada === "object";
const file = plugin ? "fixture" : "<codemode>";
const start = plugin ? 2 : 3;
for (const [fn, name, row, col] of [
  [spaced, "spaced", start + 5, 33],
  [append, "append", start + 8, 22],
  [() => new Child(), "Child", start + 11, 25],
]) {
  const want = "at " + name + " (" + file + ":" + row + ":" + col + ")";
  const got = trace(fn);
  if (got !== want) throw new Error("caller was " + got + ", expected " + want);
}
return "ok";
`
	testIsolateScopes(t, script)
}

func TestResourceScopeDeclarations(t *testing.T) {
	const script = `
const ordered = [];
function resource(label) { return { [Symbol.dispose]() { ordered.push(label); } }; }
function scope() {
  using outer = resource("outer");
  for (using entry of [resource("first"), resource("second")]) {
    ordered.push("loop");
    continue;
  }
  return "value";
}
if (scope() !== "value" || ordered.join(",") !== "loop,first,loop,second,outer") {
  throw new Error("scope or iteration did not dispose on exit");
}
try {
  using outer = {[Symbol.dispose]() { throw "cleanup"; }};
  throw "body";
} catch (error) {
  if (!(error instanceof SuppressedError) || error.message || error.error !== "cleanup" || error.suppressed !== "body") throw error;
}
let lexical = 0;
const completion = eval("{ using entry = resource('eval'); lexical += 2; lexical; }");
const constructed = Function("resource", "using entry = resource('constructor'); return 7;");
if (completion !== 2 || lexical !== 2 || constructed(resource) !== 7 ||
    ordered.slice(-2).join(",") !== "eval,constructor") {
  throw new Error("dynamic code lost its lexical scope or completion value");
}
class Base { value() { return 9; } }
class Child extends Base {
  value() { return eval("{ using entry = resource('method eval'); super.value(); }"); }
}
if (new Child().value() !== 9 || ordered.at(-1) !== "method eval") {
  throw new Error("direct eval lost its method context");
}
let cycles = 0;
outer: for (using entry = resource("loop closed"); cycles < 2; cycles++) {
  ordered.push("classic loop");
  continue outer;
}
if (ordered.slice(-3).join(",") !== "classic loop,classic loop,loop closed") {
  throw new Error("classic loop disposed before its outer scope exited");
}
const globals = Object.getOwnPropertyNames(globalThis).join(",");
(0, eval)("for (using entry of [null]) {}");
if (Object.getOwnPropertyNames(globalThis).join(",") !== globals) throw new Error("temporary bindings escaped to the global object");

const later = [];
const work = (async () => {
  await using fallback = {
    [Symbol.asyncDispose]: null,
    [Symbol.dispose]() {
      later.push("fallback");
      return { get then() { throw new Error("sync fallback result was awaited"); } };
    },
  };
  using last = {[Symbol.dispose]() { later.push("sync"); }};
  later.push("body");
})();
later.push("caller");
await work;
if (later.join(",") !== "body,sync,caller,fallback") throw new Error("mixed async cleanup has the wrong order");
return "ok";
`
	testIsolateScopes(t, script)
}

func TestResourceScopeSource(t *testing.T) {
	const script = `
function /* retain */ diagnostic() {
  using item = null;
  return new Error("fixture");
}
const original = "function /* retain */ diagnostic() {\n  using item = null;\n  return new Error(\"fixture\");\n}";
if (String(diagnostic) !== original) throw new Error("function source lost its original spelling");
const literal = () => '🧪';
if (String(literal) !== "() => '🧪'") throw new Error("source lost the end of an expression-bodied function");
const escaped = () => \u0061;
const wrapped = () => (42 /* keep */);
if (String(escaped) !== "() => \\u0061" || String(wrapped) !== "() => (42 /* keep */)") {
  throw new Error("source lost an escape or body parentheses");
}

const loop = function () { for (using item = null; ; ) { return () => item; } };
if (String(loop) !== "function () { for (using item = null; ; ) { return () => item; } }" ||
    String(loop()) !== "() => item") throw new Error("classic loop source was lost during the two transformations");

const evaluated = eval("{ using item = null; function /* keep */ f() { return item; } f; }");
if (String(evaluated) !== "function /* keep */ f() { return item; }") throw new Error("eval lost its function source");
const constructed = Function("value", "{ using item = value; return item; }");
if (!String(constructed).includes("{ using item = value; return item; }") ||
    constructed(null) !== null) throw new Error("Function lost the original body");

Error.prepareStackTrace = (_, frames) => frames[0].getLineNumber();
const line = diagnostic().stack;
const expected = typeof ada === "object" ? 4 : 5;
if (line !== expected) throw new Error("stack reported a generated source line: " + line);
return "ok";
`
	testIsolateScopes(t, script)
}

func TestFunctionLocations(t *testing.T) {
	const script = `
const text = "寒😀"; const arrow = x => x;
class Located {
  constructor /* keep */ (n) { using item = null; }
  ["sample".slice(0)]
    (n) {}
  attached() {}
}
class Defaulted {}
const plain = { method() {} };
const scriptName = typeof ada === "object" ? "fixture" : "<codemode>";
const start = typeof ada === "object" ? 2 : 3;
for (const [fn, file, line, column] of [
  [arrow, scriptName, start, 39],
  [Located, scriptName, start + 2, 26],
  [Located.prototype.sample, scriptName, start + 4, 5],
  [Located.prototype.attached, scriptName, start + 5, 3],
  [Defaulted, scriptName, start + 7, 18],
  [plain.method, scriptName, start + 8, 17],
  [eval(" /*\r*/  function f(){};f"), "<input>", 1, 8],
  [Function("using item = null;"), "<input>", 1, 1],
  [new Proxy(Located, {}), undefined, undefined, undefined],
  [Located.bind(null), undefined, undefined, undefined],
  [Object, undefined, undefined, undefined],
]) {
  if (fn.fileName !== file || fn.lineNumber !== line || fn.columnNumber !== column) {
    throw new Error(fn.name + " location " + [fn.fileName, fn.lineNumber, fn.columnNumber]);
  }
}
for (const name of ["fileName", "lineNumber", "columnNumber"]) {
  const {get, set, enumerable, configurable} = Object.getOwnPropertyDescriptor(Function.prototype, name);
  if (get.name !== "get " + name || get.length !== 0 || get.call(null) !== undefined ||
      get.call({}) !== undefined || set !== undefined || enumerable || !configurable) throw new Error(name);
}
return "ok";
`
	testIsolateScopes(t, script)
}

func testIsolateScopes(t *testing.T, script string) {
	t.Helper()
	for _, scope := range []string{"plugin", "codemode"} {
		t.Run(scope, func(t *testing.T) {
			isolate, err := NewIsolate(8)
			if err != nil {
				t.Fatal(err)
			}
			defer isolate.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if scope == "codemode" {
				result, err := isolate.Code(ctx, script, time.Second, nil)
				if err != nil || result.value != `"ok"` {
					t.Fatalf("codemode result = %s, %v", result.value, err)
				}
				return
			}
			if err := isolate.InitPlugin("fixture.js", `ada.registerTool({name:"fixture"}, async () => {`+script+`});`, PluginConfig{}, nil, ctx, nil, nil); err != nil {
				t.Fatal(err)
			}
			if result, err := isolate.Invoke(ctx, nil, "fixture", wire.Object{}, wire.Object{}); err != nil || result != "ok" {
				t.Fatalf("plugin result = %v, %v", result, err)
			}
		})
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
	if err != nil || got != "stack getter,later timer" {
		t.Fatalf("timer sequence = %v, %v", got, err)
	}
	want := []string{
		"timer callback threw: Error: first line",
		"timer callback threw: unicode " + strings.Repeat("界", 97),
		"timer callback threw: InternalError: out of memory",
		"timer callback threw: InternalError: out of memory",
		"timer callback threw: custom message",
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
