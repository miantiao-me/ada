package plane

import (
	"sync"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

var compileSettlementBinding = sync.OnceValues(func() (*moejs.Script, error) {
	name := promiseSettlementBinding
	return moejs.CompileScript("ada:promise checkpoint", "let "+name+"; (observe => { delete globalThis."+name+
		"; return active => { "+name+" = active ? observe : undefined; }; })(globalThis."+name+")")
})

func (v *Isolate) installPromiseSettlement(r *moejs.Runtime) error {
	observe := r.Function(finalizerFrame, 0, func(realm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		return moejs.Undefined(), v.queuePluginPromiseJobs(realm)
	})
	if err := r.SetGlobal(promiseSettlementBinding, observe); err != nil {
		return err
	}
	script, err := compileSettlementBinding()
	if err != nil {
		return err
	}
	v.settlementSwitch, err = r.RunScript(script)
	r.Realm().AddLiveRoots(func(add func(moejs.Value)) { add(v.settlementSwitch) })
	return err
}

func (v *Isolate) setPromiseSettlement(r *moejs.Realm, active bool) error {
	if v.plugin.settlementChecks == active {
		return nil
	}
	if _, err := r.Call(v.settlementSwitch, moejs.Undefined(), []moejs.Value{moejs.Bool(active)}); err != nil {
		return err
	}
	v.plugin.settlementChecks = active
	return nil
}

type finishPluginPromise func(*moejs.Realm, moejs.Value, bool)

type pluginPromiseObservation struct {
	promise *engine.Object
	finish  finishPluginPromise
	queued  bool
}

type pluginPromiseJob struct {
	result   moejs.Value
	rejected bool
	finish   finishPluginPromise
}

func (job *pluginPromiseJob) ReportLive(add func(moejs.Value), _ func(int)) {
	add(job.result)
}

func (v *Isolate) observePluginPromise(rt *moejs.Runtime, call *pluginInvocation, value moejs.Value, state moejs.PromiseState, finish finishPluginPromise) error {
	if state != moejs.PromisePending {
		v.plugin.observing[call] = pluginPromiseObservation{promise: value.AsObject(), finish: finish}
		return v.queuePluginPromiseJobs(rt.Realm())
	}
	r := rt.Realm()
	promise := value.AsObject()
	key := r.KeyFromGoString("constructor")
	constructor, own := promise.GetOwnProperty(key)
	if v.hasIntrinsicPromiseSpecies(promise, key, constructor, own) {
		return v.attachPluginPromise(rt, call, value, finish)
	}
	// A frozen instance can still inherit a configurable constructor. The
	// descriptor write must be on an ordinary object, without invoking traps.
	owner := promise
	if !own && !promise.IsExtensible() {
		if proto := promise.Proto(); proto != nil && proto.Class() == engine.ClassObject {
			owner = proto
			constructor, own = owner.GetOwnProperty(key)
		}
	}
	// The native then creates an intrinsic reaction when constructor is
	// undefined. Restore the descriptor before the held job queue can run.
	var intrinsic engine.PropertyDescriptor
	intrinsic.SetValue(moejs.Undefined())
	if !own {
		intrinsic.SetConfigurable(true)
	}
	release := r.AddLiveRoots(func(add func(moejs.Value)) {
		add(value)
		add(constructor.Value)
		add(constructor.Get)
		add(constructor.Set)
	})
	defer release()
	shadowed, err := owner.DefineOwnProperty(r, key, intrinsic)
	if err != nil {
		return err
	}
	if shadowed {
		err := v.attachPluginPromise(rt, call, value, finish)
		if own {
			if restoreErr := owner.DefinePropertyOrThrow(r, key, constructor); restoreErr != nil {
				return restoreErr
			}
		} else if restoreErr := owner.DeletePropertyOrThrow(r, key); restoreErr != nil {
			return restoreErr
		}
		return err
	}
	// An immutable constructor can prevent a native reaction. Keep the Go
	// pointer until the next check, while measuring lifetime from JS roots.
	if err := v.setPromiseSettlement(r, true); err != nil {
		return err
	}
	call.promise, err = v.reachability.watch(r, value)
	if err == nil {
		v.plugin.observing[call] = pluginPromiseObservation{promise: promise, finish: finish}
	}
	return err
}

func (v *Isolate) queuePluginPromiseJobs(r *moejs.Realm) error {
	if v.plugin == nil {
		return nil
	}
	for call, observer := range v.plugin.observing {
		state, out, _ := observer.promise.PromiseResult()
		if observer.queued || state == moejs.PromisePending || call.ctx.Err() != nil {
			continue
		}
		observer.queued = true
		v.plugin.observing[call] = observer
		if err := v.queuePluginPromiseJob(r, out, state == moejs.PromiseRejected, observer.finish); err != nil {
			if _, active := v.plugin.active[call]; active {
				observer.queued = false
				v.plugin.observing[call] = observer
			}
			return err
		}
	}
	return nil
}

func (v *Isolate) queuePluginPromiseJob(r *moejs.Realm, result moejs.Value, rejected bool, finish finishPluginPromise) error {
	job := &pluginPromiseJob{result: result, rejected: rejected, finish: finish}
	release := r.AddLiveRoots(func(add func(moejs.Value)) { add(result) })
	defer release()
	callback := r.NewNativeDataFunction(r.InternGoString(""), 0,
		func(r *moejs.Realm, fn *engine.FunctionData, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			job := fn.Data().(*pluginPromiseJob)
			job.finish(r, job.result, job.rejected)
			return moejs.Undefined(), nil
		}, job)
	_, err := r.Call(v.finalizers.queue, moejs.Undefined(), []moejs.Value{engine.ObjectValue(callback)})
	return err
}

func (v *Isolate) hasIntrinsicPromiseSpecies(promise *engine.Object, key engine.PropertyKey, constructor engine.PropertyDescriptor, own bool) bool {
	if !own {
		if promise.Proto() == nil {
			return true
		}
		if promise.Proto() != v.promisePrototype {
			return false
		}
		constructor, own = v.promisePrototype.GetOwnProperty(key)
	}
	if !own || !constructor.IsDataDescriptor() {
		return false
	}
	if constructor.Value.IsUndefined() {
		return true
	}
	intrinsic := v.stacks.promiseConstructor
	if !constructor.Value.IsObject() || constructor.Value.AsObject() != intrinsic {
		return false
	}
	species, ok := intrinsic.GetOwnProperty(engine.SymbolKey(engine.SymSpecies))
	return ok && species.IsAccessorDescriptor() && species.Get == v.promiseSpecies
}

func (v *Isolate) attachPluginPromise(rt *moejs.Runtime, call *pluginInvocation, value moejs.Value, finish finishPluginPromise) error {
	realm := rt.Realm()
	marker, err := v.reachability.watch(realm, value)
	if err != nil {
		return err
	}
	call.promise = marker
	callback := func(rejected bool) moejs.Value {
		return rt.Function("", 1, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			finish(r, moejs.Arg(args, 0), rejected)
			return moejs.Undefined(), nil
		})
	}
	_, err = rt.CallFunction(v.promiseThen, value, callback(false), callback(true))
	return err
}
