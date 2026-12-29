package plane

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

//go:embed plugin-runtime.js
var pluginPrelude string

var errPluginCallUnfinished = errors.New("the call can never finish (its promise was dropped, or the plugin was unloaded)")

type pluginResult struct {
	value json.RawMessage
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
	live        bool
}

type pluginLoop struct {
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	fallback         Handler
	report           func(error)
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
	promiseThen          moejs.Value
	current              *pluginInvocation
	watchdog             func()
	deliveringHostResult bool
	holdTimerWakes       bool
	runPendingTimers     moejs.Value
	resumeTimerWakes     moejs.Value
}

func (v *Isolate) startPluginLoop(fallback Handler, report func(error), config PluginConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &pluginLoop{
		ctx: ctx, cancel: cancel, done: make(chan struct{}), fallback: fallback,
		report: report, hostReady: config.HostReady, idle: config.Idle, scheduler: config.Scheduler,
		trackPendingWork: config.TrackPendingWork || config.Idle != nil,
		active:           map[*pluginInvocation]struct{}{},
	}
	if p.scheduler == nil && (config.TimerPollInterval != nil || config.HostReady != nil) {
		p.scheduler = NewPluginScheduler(func() []*Isolate { return []*Isolate{v} }, nil)
	}
	v.plugin = p
	v.rt.Realm().AddLiveRoots(func(add func(moejs.Value)) {
		add(p.promiseThen)
		add(p.runPendingTimers)
		add(p.resumeTimerWakes)
	})
	release := v.loop.Hold()
	go func() {
		defer close(p.done)
		defer cancel()
		defer release(nil)
		defer clear(p.active)
		for p.ctx.Err() == nil {
			err := v.loop.Run(nil)
			v.pauseWatchdog()
			if p.ctx.Err() != nil {
				return
			}
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && p.report != nil {
				p.report(err)
			}
			if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
				return
			}
			// MoeJS pauses its loop on interrupt and keeps the isolate and queued work.
			v.rt.ClearInterrupt()
		}
	}()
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

func (v *Isolate) submit(ctx context.Context, handler Handler, session string, callbacks HookCallbacks, fn func(*moejs.Runtime) (moejs.Value, error)) pluginResult {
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

		defer v.interruptOnCancel(callCtx)()

		completed := false
		complete := func(result pluginResult) {
			if completed {
				return
			}
			delete(p.active, call)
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
		call.dropped = func() { complete(pluginResult{err: errPluginCallUnfinished}) }
		realm := rt.Realm()
		realm.HoldJobs()
		finish := func(value moejs.Value, err error) {
			var result pluginResult
			if exc, ok := errors.AsType[*moejs.Exception](err); ok {
				result.err = scriptError(realm, exc.Value)
			} else if err != nil {
				result.err = err
			} else {
				result.value, result.err = v.stringifyValue(value)
			}
			complete(result)
		}
		value, err := fn(rt)
		if _, _, promise := moejs.PromiseResult(value); err != nil || !promise {
			finish(value, err)
		} else if err := call.observe(rt, p.promiseThen, value, finish); err != nil {
			finish(moejs.Undefined(), err)
		}
		v.releasePluginJobs(realm)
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
		v.loop.RunOnLoop(func(_ *moejs.Runtime) { delete(p.active, call) })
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

func (v *Isolate) releasePluginJobs(r *moejs.Realm) {
	if err := r.ReleaseJobs(nil); err != nil {
		if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
			v.loopError(err)
		}
	}
}

func (call *pluginInvocation) observe(rt *moejs.Runtime, then, promise moejs.Value, finish func(moejs.Value, error)) error {
	callback := func(rejected bool) moejs.Value {
		fn := rt.Realm().NewNativeDataFunction(engine.AtomEmpty, 1, func(_ *moejs.Realm, _ *engine.FunctionData, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			value := moejs.Arg(args, 0)
			if rejected {
				finish(moejs.Undefined(), &moejs.Exception{Value: value})
			} else {
				finish(value, nil)
			}
			return moejs.Undefined(), nil
		}, call)
		return engine.ObjectValue(fn)
	}
	_, err := rt.CallFunction(then, promise, callback(false), callback(true))
	return err
}

// MoeJS visits the native reactions while their promise is reachable from JS.
func (call *pluginInvocation) ReportLive(func(moejs.Value), func(int)) {
	call.live = true
}

func (v *Isolate) checkPluginPromises(r *moejs.Realm) {
	active := v.plugin.active
	if len(active) == 0 || r.Interrupted() || r.JobsPending() {
		return
	}
	for call := range active {
		call.live = false
	}
	if r.MeasureLive(nil) <= 0 || r.Interrupted() {
		return
	}
	for call := range active {
		if !call.live {
			call.dropped()
		}
	}
}
