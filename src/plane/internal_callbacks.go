package plane

import (
	"errors"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

const internalCallbackFrame = "ada:async callback"

type internalCallbackKind uint8

const (
	promiseReaction internalCallbackKind = iota
	queuedMicrotask
	pluginTimer
)

type internalCallback struct {
	target moejs.Value
	kind   internalCallbackKind
}

func (cb *internalCallback) ReportLive(add func(moejs.Value), _ func(int)) {
	add(cb.target)
}

func (v *Isolate) wrapInternalCallback(r *moejs.Realm, value moejs.Value, kind internalCallbackKind) moejs.Value {
	if !engine.IsCallable(value) {
		return value
	}
	wrapped := r.NewNativeDataFunction(r.InternGoString(internalCallbackFrame), 0, v.callInternalCallback,
		&internalCallback{target: value, kind: kind})
	return engine.ObjectValue(wrapped)
}

func (v *Isolate) callInternalCallback(r *moejs.Realm, fn *engine.FunctionData, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
	cb := fn.Data().(*internalCallback)
	v.internalCallbacks++
	defer func() { v.internalCallbacks-- }()
	result, err := r.Call(cb.target, this, args)
	thrown, interrupted := errors.AsType[*internalThrow](err)
	if !interrupted {
		if err == nil && (len(v.finalizers.registries) != 0 || v.plugin != nil && len(v.plugin.observing) != 0) {
			release := r.AddLiveRoots(func(add func(moejs.Value)) { add(result) })
			defer release()
			err = v.queueGuestJobs(r)
		}
		return result, err
	}
	switch cb.kind {
	case pluginTimer:
		// The timer's host prelude reports the error and completes the
		// timer after the guest callback has unwound.
		return moejs.Undefined(), r.Throw(thrown.value)
	case promiseReaction:
		v.reportInternalJob(r, thrown)
		// Keep the reaction's derived promise pending, while leaving other
		// jobs in the queue available to run.
		return v.internalPending, nil
	default:
		v.reportInternalJob(r, thrown)
		return moejs.Undefined(), nil
	}
}

func (v *Isolate) installInternalCallbacks(r *moejs.Realm) error {
	pending := r.NewObjectWithProto(nil)
	noop := r.NewNativeFunction(r.InternGoString("then"), 2,
		func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), nil
		})
	if err := defineRuntimeProperty(r, pending, "then", engine.ObjectValue(noop)); err != nil {
		return err
	}
	v.internalPending = engine.ObjectValue(pending)
	promise, err := r.Global.GetProp(r, r.KeyFromGoString("Promise"))
	if err != nil {
		return err
	}
	original := promise.AsObject()
	v.stacks.promiseConstructor = original
	prototype, err := original.GetProp(r, r.KeyFromGoString("prototype"))
	if err != nil {
		return err
	}
	then, err := prototype.AsObject().GetProp(r, r.KeyFromGoString("then"))
	if err != nil {
		return err
	}
	v.promiseThen = then
	v.promisePrototype = prototype.AsObject()
	species, _ := original.GetOwnProperty(engine.SymbolKey(engine.SymSpecies))
	v.promiseSpecies = species.Get
	queue, err := r.Global.GetProp(r, r.KeyFromGoString("queueMicrotask"))
	if err != nil {
		return err
	}
	withReaction := r.NewNativeFunction(r.InternGoString("then"), 2,
		func(r *moejs.Realm, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if err := v.queueGuestJobs(r); err != nil {
				return moejs.Undefined(), err
			}
			ok := v.wrapInternalCallback(r, moejs.Arg(args, 0), promiseReaction)
			fail := v.wrapInternalCallback(r, moejs.Arg(args, 1), promiseReaction)
			return r.Call(then, this, []moejs.Value{ok, fail})
		})
	if err := defineRuntimeProperty(r, prototype.AsObject(), "then", engine.ObjectValue(withReaction)); err != nil {
		return err
	}
	withMicrotask := r.NewNativeFunction(r.InternGoString("queueMicrotask"), 1,
		func(r *moejs.Realm, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if err := v.queueGuestJobs(r); err != nil {
				return moejs.Undefined(), err
			}
			callback := v.wrapInternalCallback(r, moejs.Arg(args, 0), queuedMicrotask)
			return r.Call(queue, this, []moejs.Value{callback})
		})
	if err := defineRuntimeProperty(r, r.Global, "queueMicrotask", engine.ObjectValue(withMicrotask)); err != nil {
		return err
	}
	r.AddLiveRoots(func(add func(moejs.Value)) {
		add(v.internalPending)
		add(then)
		add(prototype)
		add(v.promiseSpecies)
		add(queue)
	})
	if err := v.installFinalizationRegistry(r, queue); err != nil {
		return err
	}
	return v.installWeakRef(r)
}

func (v *Isolate) queueGuestJobs(r *moejs.Realm) error {
	if err := v.queuePluginPromiseJobs(r); err != nil {
		return err
	}
	return v.queueFinalizers(r)
}
