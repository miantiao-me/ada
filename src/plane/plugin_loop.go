package plane

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moejs"
)

const pluginPrelude = `(function (sync, call, register) {
  "use strict";
  const fmt = (a) => a.map((x) => {
    if (typeof x === "string") return x;
    try { return JSON.stringify(x); } catch { return String(x); }
  }).join(" ");
  const log = (...a) => sync("log", fmt(a));
  globalThis.console = Object.freeze({ log, info: log, warn: log, error: log, debug: log });
  // Timers belong to the plugin: unloading it drops them.
  const timer = (repeat) => (fn, ms, ...args) => {
    if (typeof fn !== "function") throw new TypeError("the callback must be a function");
    return Number(register("timer", JSON.stringify({ ms: Number(ms) || 0, repeat }), args.length ? () => fn(...args) : fn));
  };
  const clear = (id) => { if (id != null) sync("timer.clear", String(id)); };
  globalThis.setTimeout = timer(false);
  globalThis.setInterval = timer(true);
  globalThis.clearTimeout = clear;
  globalThis.clearInterval = clear;
  globalThis.ada = Object.freeze({
    version: sync("version", ""),
    // {cwd, model, mode, plugin, options}: options from plugins.<name>.options
    config: JSON.parse(sync("config", "")),
    log,
    // Every registration is tagged with this plugin's handle in the kernel and
    // swept when the plugin is unloaded or reloaded.
    // handler(input, {session_id, agent, call_id})
    registerTool(spec, handler) {
      if (!spec || typeof spec.name !== "string") throw new TypeError("registerTool: spec.name is required");
      if (typeof handler !== "function") throw new TypeError("registerTool: a handler function is required");
      register("tool", JSON.stringify(spec), (p) => handler(p.input, p.ctx));
    },
    on(hook, fn) { register("hook", JSON.stringify({ hook }), fn); },
    registerPrompt(id, text) { sync("prompt", JSON.stringify({ id: String(id), text: String(text) })); },
    // A sub-agent profile: {name, description, prompt?, tools?, mode?, model?, effort?, max_steps?, context?, isolation?, background?, spawn?}
    registerAgent(spec) {
      if (!spec || typeof spec.name !== "string") throw new TypeError("registerAgent: spec.name is required");
      sync("agent", JSON.stringify(spec));
    },
    // A slash command: {name, description?, argument_hint?, model?, prompt} where prompt may use $ARGUMENTS, $1..$9
    registerCommand(spec) {
      if (!spec || typeof spec.name !== "string" || typeof spec.prompt !== "string") throw new TypeError("registerCommand: spec.name and spec.prompt are required");
      sync("command", JSON.stringify(spec));
    },
    state: Object.freeze({
      get: (key, opts) => call("state", JSON.stringify({key, scope:opts?.scope, session_id:opts?.session_id})),
      set: (key, value, opts) => call("state", JSON.stringify({key, value, scope:opts?.scope, session_id:opts?.session_id})),
    }),
    tools: Object.freeze({
      // -> Promise<{content: string, is_error: boolean}>; gated like any other call.
      // opts.session_id: the session to act for (its agent's permissions apply).
      call: (name, input, opts) => call("tool.call", JSON.stringify({ name, input: input ?? {}, session_id: opts?.session_id ?? "" })),
    }),
    // A placeholder for a credential in plugins.<name>.secrets: ada.fetch sends the
    // value in its place; the plugin never sees it.
    secret: (name) => sync("secret", String(name)),
    // HTTP to the hosts in plugins.<name>.net -> {url, status, ok, headers, body, encoding?, json()}
    async fetch(url, opts) {
      opts = opts ?? {};
      const headers = {};
      for (const [k, v] of Object.entries(opts.headers ?? {})) headers[String(k)] = String(v);
      let body = opts.body ?? null;
      if (body !== null && typeof body !== "string") {
        body = JSON.stringify(body);
        if (!Object.keys(headers).some((h) => h.toLowerCase() === "content-type")) headers["content-type"] = "application/json";
      }
      const r = await call("fetch", JSON.stringify({ url: String(url), method: String(opts.method ?? "GET").toUpperCase(), headers: Object.entries(headers), body, timeout_ms: Number(opts.timeout_ms) || 0 }));
      r.json = () => JSON.parse(r.body);
      return Object.freeze(r);
    },
    llm: Object.freeze({
      // {prompt | messages, system?, model? ("provider/model" | "small"), max_tokens?, effort?, session_id?}
      // -> {text, stop_reason, model, usage}
      complete: async (req) => call("llm", JSON.stringify(req ?? {})),
      decide: async ({model, session_id, state, questions}) =>
        call("llm", JSON.stringify({model, session_id, decision:{state, questions}})),
    }),
    agents: Object.freeze({
      // {task, profile?, description?, background?, isolation?, output_schema?} for a running session
      // -> {report, is_error, child, usage}; throws when the agent could not start
      async spawn(spec, opts) {
        const r = await call("tool.call", JSON.stringify({ name: "agent", input: spec ?? {}, session_id: opts?.session_id ?? "" }));
        if (r.is_error && !r.child) throw new Error(r.content);
        return { report: r.content, is_error: r.is_error, child: r.child ?? "", usage: r.usage ?? {} };
      },
    }),
  });
})(__host_sync, __host_call, __host_register);
delete globalThis.__host_sync; delete globalThis.__host_call; delete globalThis.__host_register;
`

const pluginTimers = `
((canRunTimer, wrapCallback, reportTimerError, timerPollInterval, timeoutArmed, holdTimerWakes, requestTimerTick) => {
  const scheduleTimeout = globalThis.setTimeout;
  const cancelTimer = globalThis.clearTimeout;
  const now = performance.now;
  const { ceil, max, min, trunc } = Math;
  const timers = new Map();
  const eachTimer = timers.forEach.bind(timers);
  const addTimer = timers.set.bind(timers);
  const getTimer = timers.get.bind(timers);
  const removeTimer = timers.delete.bind(timers);
  const timerCount = Object.getOwnPropertyDescriptor(Map.prototype, "size").get.bind(timers);
  let nextTimer = 0;
  let pendingTimeouts = 0;
  let lastTick = now();
  let pollUntil = 0;
  const forgetTimer = (timer) => {
    removeTimer(timer.id);
    if (!timer.repeat && --pendingTimeouts === 0) timeoutArmed?.(false);
  };
  const runPendingTimers = (elapsed = 0, nextPoll = 0) => {
    if (canRunTimer?.() === false) return;
    // A tick runs the due callbacks in registration order before draining jobs.
    const tick = lastTick = now() - elapsed;
    pollUntil = tick + nextPoll;
    eachTimer((timer) => {
      if (timer.due > tick || canRunTimer?.() === false) return;
      cancelTimer(timer.handle);
      if (timer.repeat) armTimer(timer, tick + timer.delay);
      else forgetTimer(timer);
      const { callback } = timer;
      try { callback(); } catch (error) { reportTimerError(error); }
    });
  };
  const wakeAt = (due) => {
    const interval = timerPollInterval?.(pendingTimeouts > 0) ?? 0;
    if (interval === 0) return max(due, pollUntil, lastTick);
    const next = due > lastTick ? lastTick + interval * ceil((due - lastTick) / interval) : due;
    return max(next, pollUntil);
  };
  const armTimer = (timer, due) => {
    timer.due = due;
    const wake = () => {
      timer.handle = undefined;
      if (holdTimerWakes?.() || canRunTimer?.() === false) return;
      const wait = wakeAt(due) - now();
      if (wait > 0) timer.handle = scheduleTimeout(wake, max(1, ceil(wait)));
      else if (requestTimerTick) requestTimerTick();
      else runPendingTimers();
    };
    // Check the client's mode when the timer is due, not when it is armed.
    timer.handle = scheduleTimeout(wake, max(1, ceil(due - now())));
  };
  const schedule = (ms, repeat, callback) => {
    if (timerCount() >= 10000) throw new Error("too many timers (at most 10000 per plugin)");
    const delay = max(repeat ? 10 : 1, min(trunc(ms), 86400000));
    nextTimer = (nextTimer + 1) >>> 0 || 1;
    const timer = { id: nextTimer, callback: wrapCallback(callback), repeat, delay };
    const registeredAt = now();
    if (timerCount() === 0 && pollUntil <= registeredAt) lastTick = registeredAt;
    if (!repeat && ++pendingTimeouts === 1) timeoutArmed?.(true);
    armTimer(timer, registeredAt + timer.delay);
    addTimer(timer.id, timer);
    return "" + timer.id;
  };
  const clear = (id) => {
    const timer = getTimer(id);
    if (timer) {
      forgetTimer(timer);
      cancelTimer(timer.handle);
    }
  };
  const resumeTimerWakes = () => {
    if (canRunTimer?.() === false) return;
    eachTimer((timer) => {
      if (timer.handle === undefined) armTimer(timer, timer.due);
    });
  };
  return {schedule, clear, runPendingTimers, resumeTimerWakes};
});
`

var errPluginCallUnfinished = errors.New("the call can never finish (its promise was dropped, or the plugin was unloaded)")

type pluginResult struct {
	value any
	err   error
	ready <-chan struct{}
}

type pluginInvocation struct {
	scopedTools bool
	ctx         context.Context
	handler     Handler
	session     string
	result      chan pluginResult
	dropped     func()
	promise     *reachabilityMark
}

type pluginLoop struct {
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	fallback         Handler
	report           func(error)
	log              func(string)
	hostReady        func() <-chan struct{}
	scheduler        *PluginScheduler
	idle             func()
	quiescent        atomic.Bool
	hostJobs         atomic.Int32
	timeoutArmed     atomic.Bool
	heap             atomic.Int64
	peakHeap         atomic.Int64
	trackPendingWork bool

	// The event loop owns the invocation table, the current callback and the watchdog.
	active               map[*pluginInvocation]struct{}
	observing            map[*pluginInvocation]pluginPromiseObservation
	settlementChecks     bool
	current              *pluginInvocation
	watchdog             func()
	deliveringHostResult bool
	holdTimerWakes       bool
	scheduleTimer        moejs.Value
	clearTimer           moejs.Value
	runPendingTimers     moejs.Value
	resumeTimerWakes     moejs.Value
	invoking             bool
}

func (v *Isolate) startPluginLoop(fallback Handler, report func(error), config PluginConfig) error {
	ctx, cancel := context.WithCancel(context.Background())
	p := &pluginLoop{
		ctx: ctx, cancel: cancel, done: make(chan struct{}), fallback: fallback,
		report: report, log: config.Log, hostReady: config.HostReady, idle: config.Idle, scheduler: config.Scheduler,
		trackPendingWork: config.TrackPendingWork || config.Idle != nil,
		active:           map[*pluginInvocation]struct{}{},
		observing:        map[*pluginInvocation]pluginPromiseObservation{},
	}
	if p.scheduler == nil && (config.TimerPollInterval != nil || config.HostReady != nil) {
		p.scheduler = NewPluginScheduler(func() []*Isolate { return []*Isolate{v} }, nil)
	}
	v.plugin = p
	v.rt.Realm().AddLiveRoots(func(add func(moejs.Value)) {
		add(p.scheduleTimer)
		add(p.clearTimer)
		add(p.runPendingTimers)
		add(p.resumeTimerWakes)
	})
	release := v.loop.Hold()
	go func() {
		defer close(p.done)
		defer cancel()
		defer release(nil)
		defer clear(p.active)
		defer clear(p.observing)
		for p.ctx.Err() == nil {
			err := v.loop.Run(nil)
			v.pauseWatchdog()
			if p.ctx.Err() != nil {
				return
			}
			if thrown, ok := errors.AsType[*internalThrow](err); ok {
				v.reportInternalJob(v.rt.Realm(), thrown)
			} else if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && p.report != nil {
				p.report(err)
			}
			if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
				return
			}
			// MoeJS pauses its loop on interrupt and keeps the isolate and queued work.
			v.rt.ClearInterrupt()
		}
	}()
	return nil
}

func (v *Isolate) PluginAlive() bool {
	return v.plugin != nil && v.plugin.ctx.Err() == nil
}

// PluginQuiescent excludes intervals, which do not keep an Ada terminal wait alive.
func (v *Isolate) PluginQuiescent() bool {
	return !v.PluginAlive() || v.plugin.quiescent.Load() && v.plugin.hostJobs.Load() == 0
}

// PluginHasPendingWork reports work that keeps an otherwise idle daemon polling.
func (v *Isolate) PluginHasPendingWork() bool {
	return v.PluginAlive() && (v.plugin.timeoutArmed.Load() || v.plugin.hostJobs.Load() > 0)
}

func (v *Isolate) startWatchdog() error {
	if v.plugin != nil {
		v.plugin.quiescent.Store(false)
		finished := make(chan struct{})
		timer := time.AfterFunc(30*time.Second, func() {
			defer close(finished)
			v.loop.Interrupt(errors.New("deadline exceeded"))
		})
		v.plugin.watchdog = func() {
			if !timer.Stop() {
				<-finished
			}
		}
	}
	return nil
}

func (v *Isolate) pauseWatchdog() {
	if v.code != nil {
		v.observeCodeHeap()
	}
	if p := v.plugin; p != nil {
		v.samplePluginHeap()
		if p.ctx.Err() == nil {
			v.checkPluginPromises(v.rt.Realm())
		}
		if p.watchdog != nil {
			p.watchdog()
			p.watchdog = nil
		}
		if p.idle != nil && p.ctx.Err() == nil && !p.holdTimerWakes && !v.rt.Realm().Interrupted() && !v.rt.Realm().JobsPending() && !p.timeoutArmed.Load() {
			p.quiescent.Store(true)
			p.idle()
		}
	}
}

func (v *Isolate) samplePluginHeap() {
	stats := v.rt.Stats()
	used := stats.LiveBytes + stats.RequestAllocatedBytes
	p := v.plugin
	p.peakHeap.Store(max(used, p.peakHeap.Load()))
	p.heap.Store(used)
}

func (v *Isolate) PluginHeap() (used, peak int64) {
	return v.plugin.heap.Load(), v.plugin.peakHeap.Load()
}

func (v *Isolate) loopError(err error) {
	if v.code != nil {
		if !v.code.settled {
			v.code.err = err
		}
		v.loop.StopNoWait()
	} else if v.plugin != nil && v.plugin.report != nil {
		v.plugin.report(err)
	}
}

func (p *pluginLoop) host(name, session string) (context.Context, Handler) {
	if name == "tools.call" {
		// Awaited continuations can run after current has been cleared. Never
		// substitute the launch scope for a restricted invocation.
		if call := p.current; call != nil && call.scopedTools {
			return call.ctx, call.handler
		}
		if p.current == nil {
			var scoped *pluginInvocation
			for active := range p.active {
				if !active.scopedTools || active.ctx.Err() != nil {
					continue
				}
				if session != "" && active.session == session {
					return active.ctx, active.handler
				}
				if session == "" && scoped != nil && scoped.session != active.session {
					return nil, nil
				}
				scoped = active
			}
			if scoped != nil {
				return scoped.ctx, scoped.handler
			}
		}
	}
	if session == "" && (name == "tools.call" || name == "llm.complete") {
		// An unbound call can outlive the callback that started it.
		return p.ctx, p.fallback
	}
	if call := p.current; call != nil && (session == "" || session == call.session) {
		return call.ctx, call.handler
	}
	var match *pluginInvocation
	for call := range p.active {
		if call.ctx.Err() != nil || session != "" && call.session != session {
			continue
		}
		if match != nil && match.session != call.session {
			return p.ctx, p.fallback
		}
		match = call
	}
	if match != nil {
		return match.ctx, match.handler
	}
	return p.ctx, p.fallback
}

func (v *Isolate) submit(ctx context.Context, handler Handler, session string, callbacks HookCallbacks, output func(moejs.Value) (any, error), fn func(*moejs.Runtime) (moejs.Value, error)) pluginResult {
	p := v.plugin
	if err := ctx.Err(); err != nil {
		return pluginResult{err: err}
	}
	if p.ctx.Err() != nil {
		return pluginResult{err: errors.New("plugin is not loaded")}
	}
	if jobs, ok := ctx.Value(pluginHostWorkKey{}).(*atomic.Int32); ok {
		// A host tool call waiting on another plug-in is waiting on JS again.
		defer callbacks.ObserveWait(func(waiting bool) {
			if waiting {
				jobs.Add(-1)
			} else {
				jobs.Add(1)
			}
		})()
	}
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	defer cancel()
	defer stop()
	call := &pluginInvocation{ctx: callCtx, scopedTools: callbacks.ScopedTools, handler: handler, session: session, result: make(chan pluginResult, 1)}
	var settled atomic.Bool
	if !v.loop.RunOnLoop(func(rt *moejs.Runtime) {
		if callCtx.Err() != nil {
			return
		}
		p.active[call] = struct{}{}
		p.current = call
		defer func() { p.current = nil }()

		interrupted := make(chan struct{})
		stopInterrupt := context.AfterFunc(callCtx, func() {
			v.loop.Interrupt(callCtx.Err())
			close(interrupted)
		})
		defer func() {
			if !stopInterrupt() {
				<-interrupted
			}
		}()

		completed := false
		complete := func(result pluginResult) {
			if completed {
				return
			}
			completed = true
			if callbacks.DrainSettled {
				settled.Store(true)
			}
			if callbacks.Completed != nil {
				result.ready = callbacks.Completed(p.deliveringHostResult)
			}
			v.loop.RunOnLoop(func(*moejs.Runtime) {
				v.samplePluginHeap()
				select {
				case call.result <- result:
				default:
				}
			})
		}
		call.dropped = func() {
			p.remove(call)
			complete(pluginResult{err: errPluginCallUnfinished})
		}
		realm := rt.Realm()
		realm.HoldJobs()
		p.invoking = true
		value, err := fn(rt)
		p.invoking = false
		if err == nil {
			finish := func(realm *moejs.Realm, out moejs.Value, rejected bool) {
				p.remove(call)
				var result pluginResult
				if rejected {
					result.err = errors.New(v.javascriptErrorText(realm, out))
				} else {
					result.value, result.err = output(out)
				}
				complete(result)
			}
			if state, _, promise := moejs.PromiseResult(value); promise {
				err = v.observePluginPromise(rt, call, value, state, finish)
			} else {
				finish(realm, value, false)
			}
		}
		if err != nil {
			p.remove(call)
			complete(pluginResult{err: v.finishGuestThrow(realm, err)})
		}
		if jobErr := v.releaseJobs(realm, nil); jobErr != nil {
			if thrown, ok := errors.AsType[*internalThrow](jobErr); ok {
				v.reportInternalJob(realm, thrown)
			} else if _, interrupted := errors.AsType[*moejs.InterruptedError](jobErr); !interrupted {
				v.loopError(jobErr)
			}
		}
		v.checkPluginPromises(realm)
		if !completed && callbacks.Pending != nil {
			callbacks.Pending()
		}
	}) {
		return pluginResult{err: errors.New("plugin is not loaded")}
	}
	if callbacks.Queued != nil {
		callbacks.Queued()
	}
	select {
	case result := <-call.result:
		return result
	case <-ctx.Done():
		if settled.Load() {
			// The promise settled before cancellation. Its result is already queued.
			select {
			case result := <-call.result:
				return result
			case <-p.ctx.Done():
			}
		}
		v.loop.RunOnLoop(func(_ *moejs.Runtime) { p.remove(call) })
		return pluginResult{err: ctx.Err()}
	case <-p.ctx.Done():
		select {
		case result := <-call.result:
			return result
		default:
		}
		if err := ctx.Err(); err != nil {
			return pluginResult{err: err}
		}
		return pluginResult{err: errPluginCallUnfinished}
	}
}

func (p *pluginLoop) remove(call *pluginInvocation) {
	delete(p.active, call)
	delete(p.observing, call)
}

func (v *Isolate) checkPluginPromises(r *moejs.Realm) {
	// A settled promise can lose its last root while its reaction is still queued.
	if r.Interrupted() || r.JobsPending() {
		return
	}
	// We are outside the drain. A queued observer still present here can
	// be posted again if an interrupt discarded its job.
	for call, observer := range v.plugin.observing {
		observer.queued = false
		v.plugin.observing[call] = observer
	}
	if err := v.queuePluginPromiseJobs(r); err != nil {
		if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
			v.loopError(err)
		}
		return
	}
	p := v.plugin
	if len(p.active) != 0 && v.reachability.measure(r) {
		for call := range p.active {
			if call.promise != nil && !call.promise.live() {
				call.dropped()
			}
		}
	}
	if p.settlementChecks && len(p.observing) == 0 && !r.Interrupted() {
		if err := v.setPromiseSettlement(r, false); err != nil {
			if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
				v.loopError(err)
			}
		}
	}
}
