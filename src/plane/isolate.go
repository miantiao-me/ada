package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/miantiao-me/ada/src/wire"
)

type Registered struct {
	Tool     wire.Tool
	Deferred bool
	Files    string
	fn       moejs.Value
}

// Handler validates and prepares a host request on the guest's current call stack.
type Handler func(string, wire.Object) (HostOperation, error)
type HostOperation func(context.Context) (any, error)
type Hook func(context.Context, Handler, wire.Object, HookCallbacks) (wire.Object, <-chan struct{}, error)

type HookCallbacks struct {
	ScopedTools              bool
	Queued, Invoked, Pending func()
	Completed                func(fromHostResult bool) <-chan struct{}
	DrainSettled             bool
}

// ObserveWait reports an invocation's transition to and from an unresolved
// promise after its available jobs ran. The caller releases it on return,
// since cancellation can cut the wait short before a JS settlement reaches it.
func (callbacks *HookCallbacks) ObserveWait(change func(waiting bool)) func() {
	const (
		running = iota
		waiting
		finished
	)
	var mu sync.Mutex
	state := running
	finish := func() {
		mu.Lock()
		if state == waiting {
			change(false)
		}
		state = finished
		mu.Unlock()
	}
	pending := callbacks.Pending
	callbacks.Pending = func() {
		mu.Lock()
		if state == running {
			state = waiting
			change(true)
		}
		mu.Unlock()
		if pending != nil {
			pending()
		}
	}
	completed := callbacks.Completed
	callbacks.Completed = func(fromHost bool) <-chan struct{} {
		finish()
		if completed != nil {
			return completed(fromHost)
		}
		return nil
	}
	return finish
}

type pluginHostWorkKey struct{}

type PluginConfig struct {
	Version         string
	CWD             string
	Model           string
	Mode            string
	Options         map[string]any
	Log             func(string)
	ReserveTool     func(string) bool
	RegisterPrompt  func(id, text string)
	RegisterCommand func(spec wire.Object)
	RegisterAgent   func(AgentProfile)
	RegisterHook    func(event string, hook Hook)
	OnStart         func()
	CanRunTimer     func() bool
	HostReady       func() <-chan struct{}
	Scheduler       *PluginScheduler
	Idle            func()

	TimerPollInterval func(hasTimeout bool) time.Duration
	TrackPendingWork  bool
}

type Isolate struct {
	Name       string
	Path       string
	SourceHash string
	LoadHandle int
	metadata   sync.RWMutex
	rt         *moejs.Runtime
	loop       *eventloop.Loop
	mu         sync.Mutex
	tools      map[string]Registered
	plugin     *pluginLoop
	context    context.Context
	handle     Handler
	code       *codeRun
}

func NewIsolate(memory int64) (*Isolate, error) {
	v := &Isolate{
		rt:    moejs.NewRuntime(moejs.Options{MemoryLimit: memory << 20, MutableIntrinsics: true}),
		tools: map[string]Registered{},
	}
	var err error
	v.loop, err = eventloop.New(v.rt, eventloop.Options{OnIdle: v.pauseWatchdog, OnWake: v.startWatchdog, OnError: v.loopError})
	if err != nil {
		return nil, err
	}
	// Plugin deadlines use a monotonic clock, independent of wall clock changes.
	start := time.Now()
	now := v.rt.Function("now", 0, func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
		return moejs.Number(float64(time.Since(start)) / float64(time.Millisecond)), nil
	})
	if err := v.rt.SetGlobal("performance", map[string]any{"now": now, "timeOrigin": start.UnixMilli()}); err != nil {
		v.loop.Terminate()
		return nil, err
	}
	return v, nil
}

// Wait for an in-flight interrupt before the runtime is used again.
func (v *Isolate) interruptOnCancel(ctx context.Context) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		v.loop.Interrupt(ctx.Err())
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (v *Isolate) Close() {
	if v.plugin != nil {
		v.plugin.cancel()
	}
	v.loop.Terminate()
	if v.plugin != nil {
		<-v.plugin.done
	}
}

func (v *Isolate) Tools() map[string]Registered {
	v.metadata.RLock()
	defer v.metadata.RUnlock()
	return maps.Clone(v.tools)
}

func (v *Isolate) Tool(name string) (Registered, bool) {
	v.metadata.RLock()
	defer v.metadata.RUnlock()
	t, ok := v.tools[name]
	return t, ok
}

func (v *Isolate) stringifyValue(value moejs.Value) (json.RawMessage, error) {
	if value.IsUndefined() {
		return nil, nil
	}
	result, err := v.rt.AppendJSON(nil, value)
	if exception, ok := errors.AsType[*moejs.Exception](err); ok {
		return json.Marshal(wire.Object{"error": scriptError(v.rt.Realm(), exception.Value).Error()})
	}
	return result, err
}

type scriptFailure struct {
	message string
	cause   error
}

func (e *scriptFailure) Error() string { return e.message }
func (e *scriptFailure) Unwrap() error { return e.cause }

// Snapshot the error on the loop. The script can still mutate it in later jobs.
func scriptError(r *moejs.Realm, value moejs.Value) error {
	exc := &moejs.Exception{Value: value}
	message := exc.Error()
	if stack := r.StackTrace(value); stack != "" && stack != message {
		message += "\n" + strings.TrimPrefix(stack, message+"\n")
	}
	return &scriptFailure{message, exc.Unwrap()}
}

func hostText(r *moejs.Realm, value moejs.Value) (string, error) {
	text, err := r.ToString(value)
	if err != nil {
		return "", err
	}
	return text.GoString(), nil
}

func (v *Isolate) hostCall(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	op := moejs.Arg(args, 0).String()
	var name string
	switch {
	case op == "tool.call":
		name = "tools.call"
	case op == "state" && v.plugin != nil:
		name = "state"
	case op == "fetch" && v.plugin != nil:
		name = "fetch"
	case op == "llm" && v.plugin != nil:
		name = "llm.complete"
	default:
		return moejs.Undefined(), fmt.Errorf("unknown host op %q", op)
	}
	payloadText, err := hostText(r, moejs.Arg(args, 1))
	if err != nil {
		return moejs.Undefined(), err
	}
	var payload any
	if err := wire.UnmarshalExact([]byte(payloadText), &payload); err != nil {
		return moejs.Undefined(), errors.New("host call: payload must be JSON")
	}
	input := wire.Obj(payload)
	if input == nil {
		input = wire.Object{}
	}
	if name == "tools.call" {
		tool := wire.Str(input["name"])
		if tool == "" {
			return moejs.Undefined(), errors.New("tool.call: name is required")
		}
		if v.code != nil && tool == "codemode" {
			return moejs.Undefined(), errors.New("codemode cannot call itself")
		}
		if _, exists := input["input"]; !exists {
			input["input"] = wire.Object{}
		}
	}
	ctx, handler := v.context, v.handle
	plugin := v.plugin
	if plugin != nil {
		ctx, handler = plugin.host(name, wire.Str(input["session_id"]))
	}
	if ctx == nil || handler == nil {
		return moejs.Undefined(), errors.New("no active Ada call")
	}
	if err := ctx.Err(); err != nil {
		return moejs.Undefined(), err
	}
	run, err := handler(name, input)
	if err != nil {
		return moejs.Undefined(), err
	}
	p, settle := v.loop.NewPromise()
	track := plugin != nil && plugin.trackPendingWork
	if track {
		plugin.hostJobs.Add(1)
		if name == "tools.call" {
			ctx = context.WithValue(ctx, pluginHostWorkKey{}, &plugin.hostJobs)
		}
	}
	if v.code != nil && name == "tools.call" {
		v.code.toolCalls++
		v.observeCodeHeap()
	}
	go func() {
		out, err := run(ctx)
		delivering := false
		if plugin != nil && plugin.hostReady != nil {
			// One pass delivers the host result, and the next runs the
			// promise callbacks before draining the next completion batch.
			for range 2 {
				if ready := plugin.hostReady(); ready != nil {
					select {
					case <-ready:
					case <-ctx.Done():
					}
				}
				if ctx.Err() != nil {
					err = ctx.Err()
					break
				}
			}
			delivering = ctx.Err() == nil
		}
		post := func() {
			settle(func(r *moejs.Runtime) (moejs.Value, error) {
				if track {
					plugin.hostJobs.Add(-1)
				}
				if err != nil {
					return moejs.Undefined(), err
				}
				return r.FromGo(out)
			})
		}
		if plugin != nil && plugin.scheduler != nil {
			plugin.scheduler.post(pluginHostResult{owner: v, settle: post, delivering: delivering})
		} else {
			post()
		}
	}()
	return p, nil
}

func ValidCommandName(name string) bool {
	if name == "" || len(name) > 64 || name[0] == ':' || name[len(name)-1] == ':' {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == ':') {
			return false
		}
	}
	return true
}

func PluginName(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); ext != base {
		return strings.TrimSuffix(base, ext)
	}
	return base
}

func decodePluginRegistration(payload string) (wire.Object, bool) {
	data := []byte(payload)
	if !wire.ValidJSONDocument(data) {
		return nil, false
	}
	return wire.ParseExact(data), true
}

var compilePluginPrelude = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("<prelude>", pluginPrelude)
})

func (v *Isolate) InitPlugin(name, source string, config PluginConfig, secretNames map[string]bool, ctx context.Context, handler Handler, report func(error)) error {
	v.Name = PluginName(name)
	v.Path = name
	undefined := moejs.Undefined()
	options := config.Options
	if options == nil {
		options = map[string]any{}
	}
	configJSON, err := json.Marshal(struct {
		CWD     string         `json:"cwd"`
		Model   string         `json:"model"`
		Mode    string         `json:"mode"`
		Plugin  string         `json:"plugin"`
		Options map[string]any `json:"options"`
	}{config.CWD, config.Model, config.Mode, v.Name, options})
	if err != nil {
		return err
	}
	syncHost := func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		op := moejs.Arg(args, 0).String()
		payload, err := hostText(r, moejs.Arg(args, 1))
		if err != nil {
			return undefined, err
		}
		switch op {
		case "version":
			return moejs.String(config.Version), nil
		case "config":
			return moejs.String(string(configJSON)), nil
		case "log":
			if config.Log != nil {
				config.Log(payload)
			}
		case "secret":
			if !secretNames[payload] {
				return undefined, fmt.Errorf("plugin %s has no secret \"%s\" (set plugins.%s.secrets.%s in your config.json)", v.Name, payload, v.Name, payload)
			}
			return moejs.String("{{secret:" + payload + "}}"), nil
		case "prompt":
			spec, ok := decodePluginRegistration(payload)
			if !ok {
				return undefined, errors.New("prompt: payload must be JSON")
			}
			if config.RegisterPrompt != nil {
				config.RegisterPrompt(wire.Str(spec["id"]), wire.Str(spec["text"]))
			}
		case "agent":
			spec, ok := decodePluginRegistration(payload)
			if !ok {
				return undefined, errors.New("registerAgent: spec must be JSON")
			}
			profile, err := parseAgentSpec(spec)
			if err != nil {
				return undefined, err
			}
			profile.Source = "plugin:" + v.Name
			if config.RegisterAgent != nil {
				config.RegisterAgent(profile)
			}
		case "command":
			spec, ok := decodePluginRegistration(payload)
			if !ok {
				return undefined, errors.New("registerCommand: spec must be JSON")
			}
			name := wire.Str(spec["name"])
			prompt := wire.Str(spec["prompt"])
			switch {
			case !ValidCommandName(name):
				return undefined, errors.New("invalid command name (use [a-z0-9_:-])")
			case name == "compact":
				return undefined, errors.New("that command name is reserved")
			case prompt == "":
				return undefined, errors.New("prompt (the command's template) is required")
			}
			if config.RegisterCommand != nil {
				config.RegisterCommand(spec)
			}
		default:
			return undefined, fmt.Errorf("unknown host op %q", op)
		}
		return undefined, nil
	}
	register := func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		kind := moejs.Arg(args, 0).String()
		payload, err := hostText(r, moejs.Arg(args, 1))
		if err != nil {
			return undefined, err
		}
		callback := moejs.Arg(args, 2)
		if !engine.IsCallable(callback) {
			return undefined, errors.New("register: a function is required")
		}
		spec, ok := decodePluginRegistration(payload)
		if !ok {
			return undefined, errors.New("register: spec must be JSON")
		}
		switch kind {
		case "tool":
			name := wire.Str(spec["name"])
			if name == "" {
				return undefined, errors.New("tool name is required")
			}
			for _, c := range name {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
					return undefined, fmt.Errorf("invalid tool name %q (use [A-Za-z0-9_-])", name)
				}
			}
			schema := wire.Obj(spec["input_schema"])
			if schema == nil {
				schema = wire.Object{"type": "object", "properties": wire.Object{}}
			}
			// Only scheduling hints cross this boundary. Permissions and replay stay host-owned.
			files := wire.Str(wire.Obj(spec["access"])["files"])
			switch files {
			case "", "read", "write", "workspace":
			default:
				return undefined, errors.New("registerTool: access.files must be read, write or workspace")
			}
			v.metadata.Lock()
			defer v.metadata.Unlock()
			if _, exists := v.tools[name]; exists || config.ReserveTool != nil && !config.ReserveTool(name) {
				return undefined, fmt.Errorf("tool %q is already registered", name)
			}
			v.tools[name] = Registered{
				Tool:     wire.Tool{Name: name, Description: wire.Str(spec["description"]), Schema: schema},
				Deferred: spec["deferred"] == true, Files: files, fn: callback,
			}
		case "hook":
			name := wire.Str(spec["hook"])
			switch name {
			case "before_model", "before_tool", "after_tool", "user_prompt", "session_start", "stop", "notification", "plugin_load", "plugin_unload", "turn_start", "turn_end", "after_model", "model_changed", "before_compact", "after_compact", "branch_changed", "task_wait", "task_resume", "agent_start", "agent_end", "agent_message":
			default:
				return undefined, fmt.Errorf("unknown hook %q", name)
			}
			if config.RegisterHook == nil {
				return undefined, nil
			}
			config.RegisterHook(name, func(ctx context.Context, h Handler, payload wire.Object, callbacks HookCallbacks) (wire.Object, <-chan struct{}, error) {
				result := v.call(ctx, h, wire.Str(payload["session_id"]), callback, callbacks, payload)
				var patch any
				if result.err == nil && len(result.value) > 0 {
					result.err = wire.UnmarshalExact(result.value, &patch)
				}
				return wire.Obj(patch), result.ready, result.err
			})
		default:
			return undefined, fmt.Errorf("unknown registration kind %q", kind)
		}
		// Registered closures can be the only reference to a pending promise.
		r.AddLiveRoots(func(add func(moejs.Value)) { add(callback) })
		return undefined, nil
	}
	prelude, err := compilePluginPrelude()
	if err != nil {
		return err
	}
	script, err := moejs.CompileScript(v.Name, source)
	if err != nil {
		return err
	}
	v.startPluginLoop(handler, report, config)
	if config.OnStart != nil {
		config.OnStart()
	}
	result := v.submit(ctx, handler, "", HookCallbacks{}, func(rt *moejs.Runtime) (moejs.Value, error) {
		init, err := rt.RunScript(prelude)
		if err != nil {
			return undefined, err
		}
		canRunTimer := undefined
		if config.CanRunTimer != nil {
			canRunTimer = rt.Function("canRunTimer", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				return moejs.Bool(config.CanRunTimer()), nil
			})
		}
		reportTimerError := rt.Function("reportTimerError", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			line, _, _ := strings.Cut((&moejs.Exception{Value: moejs.Arg(args, 0)}).Error(), "\n")
			line = strings.ToValidUTF8(line[:min(300, len(line))], "")
			if config.Log != nil {
				config.Log("timer callback threw: " + line)
			}
			return undefined, nil
		})
		timerPollInterval := undefined
		if config.TimerPollInterval != nil {
			timerPollInterval = rt.Function("timerPollInterval", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
				hasTimeout := moejs.Arg(args, 0).AsBool()
				return moejs.Number(float64(config.TimerPollInterval(hasTimeout).Milliseconds())), nil
			})
		}
		timeoutArmed := undefined
		if v.plugin.trackPendingWork {
			timeoutArmed = rt.Function("timeoutArmed", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
				v.plugin.timeoutArmed.Store(moejs.Arg(args, 0).AsBool())
				return undefined, nil
			})
		}
		holdTimerWakes := undefined
		requestTimerTick := undefined
		if scheduler := v.plugin.scheduler; scheduler != nil {
			holdTimerWakes = rt.Function("holdTimerWakes", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				return moejs.Bool(v.plugin.holdTimerWakes), nil
			})
			requestTimerTick = rt.Function("requestTimerTick", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				scheduler.timerDue()
				return undefined, nil
			})
		}
		control, err := rt.CallFunction(init, undefined,
			rt.Function("sync", 2, syncHost), rt.Function("call", 2, v.hostCall), rt.Function("register", 3, register),
			canRunTimer, reportTimerError, timerPollInterval, timeoutArmed, holdTimerWakes, requestTimerTick)
		if err != nil {
			return undefined, err
		}
		for _, field := range []struct {
			name string
			dest *moejs.Value
		}{
			{"promiseThen", &v.plugin.promiseThen},
			{"runPendingTimers", &v.plugin.runPendingTimers},
			{"resumeTimerWakes", &v.plugin.resumeTimerWakes},
		} {
			*field.dest, err = rt.Get(control, field.name)
			if err != nil {
				return undefined, err
			}
		}
		// A script's completion value is ignored even if it is a promise.
		_, err = rt.RunScript(script)
		return undefined, err
	})
	return result.err
}

// RunPendingTimers lets expired timers run before a blocking client starts
// its next turn. Timer callbacks keep their usual plugin scope.
func (v *Isolate) RunPendingTimers(ctx context.Context) {
	if v.PluginAlive() && v.plugin.scheduler != nil {
		v.plugin.scheduler.RunTimers(ctx)
		return
	}
	v.runPluginTask(ctx, func(rt *moejs.Runtime) { v.drainPluginTimersAt(rt, 0, 0) })
}

func (v *Isolate) runPluginTask(ctx context.Context, fn func(*moejs.Runtime)) bool {
	p := v.plugin
	if p == nil || p.ctx.Err() != nil || ctx.Err() != nil {
		return false
	}
	done := make(chan bool, 1)
	if !v.loop.RunOnLoop(func(rt *moejs.Runtime) {
		ran := p.ctx.Err() == nil && ctx.Err() == nil
		if ran {
			fn(rt)
		}
		done <- ran
	}) {
		return false
	}
	select {
	case ran := <-done:
		return ran
	case <-p.done:
	case <-ctx.Done():
	}
	return false
}

func (v *Isolate) drainPluginTimersAt(rt *moejs.Runtime, elapsed, nextPoll time.Duration) {
	p := v.plugin
	if p.ctx.Err() != nil || p.runPendingTimers.IsUndefined() {
		return
	}
	if _, err := rt.CallFunction(p.runPendingTimers, moejs.Undefined(),
		moejs.Number(float64(elapsed)/float64(time.Millisecond)), moejs.Number(float64(nextPoll)/float64(time.Millisecond))); err != nil {
		v.loopError(err)
	}
}

func (v *Isolate) call(ctx context.Context, h Handler, session string, fn moejs.Value, callbacks HookCallbacks, payload wire.Object) pluginResult {
	return v.submit(ctx, h, session, callbacks, func(rt *moejs.Runtime) (moejs.Value, error) {
		if callbacks.Invoked != nil {
			defer callbacks.Invoked()
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return moejs.Undefined(), err
		}
		arg, err := rt.ParseJSON(b)
		if err != nil {
			return moejs.Undefined(), err
		}
		return rt.CallFunction(fn, moejs.Undefined(), arg)
	})
}

func (v *Isolate) Invoke(ctx context.Context, h Handler, name string, input, scope wire.Object) (any, error) {
	raw, err := v.InvokeJSON(ctx, h, name, input, scope)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var out any
	err = json.Unmarshal(raw, &out)
	return out, err
}

// InvokeJSON keeps the order and spelling of properties in a tool's JSON result.
func (v *Isolate) InvokeJSON(ctx context.Context, h Handler, name string, input, scope wire.Object) (json.RawMessage, error) {
	return v.InvokeTool(ctx, h, name, input, scope, HookCallbacks{})
}

func (v *Isolate) InvokeTool(ctx context.Context, h Handler, name string, input, scope wire.Object, callbacks HookCallbacks) (json.RawMessage, error) {
	fn, ok := v.Tool(name)
	if !ok {
		return nil, fmt.Errorf("unknown plugin tool %s", name)
	}
	result := v.call(ctx, h, wire.Str(scope["session_id"]), fn.fn, callbacks, wire.Object{"input": input, "ctx": scope})
	return result.value, result.err
}
