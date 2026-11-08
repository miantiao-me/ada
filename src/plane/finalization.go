package plane

import (
	"cmp"
	"errors"
	"slices"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

const finalizerFrame = "ada:finalization"

type finalizationRegistry struct {
	callback moejs.Value
	entries  []finalizationEntry
	tracked  bool
}

type finalizationEntry struct {
	target *reachabilityMark
	held   moejs.Value
	token  moejs.Value
	order  uint64
}

func (f *finalizationRegistry) ReportLive(add func(moejs.Value), addBytes func(int)) {
	add(f.callback)
	for _, entry := range f.entries {
		add(entry.held)
		add(entry.token)
	}
	addBytes(48 * cap(f.entries))
}

type trackedRegistry struct {
	object weak.Pointer[engine.Object]
	mark   *reachabilityMark
}

type finalizationState struct {
	queue, keyFor moejs.Value
	registries    []trackedRegistry
	order         uint64
}

type finalizerJob struct {
	callback, held moejs.Value
	target         *reachabilityMark
	order          uint64
}

func (v *Isolate) installFinalizationRegistry(r *moejs.Realm, queue moejs.Value) error {
	symbol, err := r.Global.GetProp(r, r.KeyFromGoString("Symbol"))
	if err != nil {
		return err
	}
	keyFor, err := symbol.AsObject().GetProp(r, r.KeyFromGoString("keyFor"))
	if err != nil {
		return err
	}
	v.finalizers = finalizationState{queue: queue, keyFor: keyFor}
	r.AddLiveRoots(func(add func(moejs.Value)) {
		add(queue)
		add(keyFor)
	})
	prototype := r.NewObject()
	register := r.NewNativeFunction(r.InternGoString("register"), 2, v.registerFinalizer)
	unregister := r.NewNativeFunction(r.InternGoString("unregister"), 1, v.unregisterFinalizer)
	if err := defineRuntimeProperty(r, prototype, "register", engine.ObjectValue(register)); err != nil {
		return err
	}
	if err := defineRuntimeProperty(r, prototype, "unregister", engine.ObjectValue(unregister)); err != nil {
		return err
	}
	tag := engine.DataDescriptor(moejs.String("FinalizationRegistry"), 0)
	tag.SetConfigurable(true)
	if err := prototype.DefinePropertyOrThrow(r, engine.SymbolKey(engine.SymToStringTag), tag); err != nil {
		return err
	}
	var constructor *engine.Object
	constructor = r.NewNativeConstructor(r.InternGoString("FinalizationRegistry"), 1,
		func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), r.TypeError("constructor requires 'new'")
		},
		func(r *moejs.Realm, args []moejs.Value, newTarget *engine.Object) (moejs.Value, error) {
			callback := moejs.Arg(args, 0)
			if !engine.IsCallable(callback) {
				return moejs.Undefined(), r.TypeError("not a function")
			}
			proto, err := r.GetPrototypeFromConstructor(newTarget, constructor, prototype)
			if err != nil {
				return moejs.Undefined(), err
			}
			object := r.NewObjectWithProto(proto)
			object.SetInternal(&finalizationRegistry{callback: callback})
			return engine.ObjectValue(object), nil
		})
	if err := constructor.DefinePropertyOrThrow(r, r.KeyFromGoString("prototype"),
		engine.DataDescriptor(engine.ObjectValue(prototype), 0)); err != nil {
		return err
	}
	if err := defineRuntimeProperty(r, prototype, "constructor", engine.ObjectValue(constructor)); err != nil {
		return err
	}
	return defineRuntimeProperty(r, r.Global, "FinalizationRegistry", engine.ObjectValue(constructor))
}

func registryFrom(r *moejs.Realm, receiver moejs.Value) (*finalizationRegistry, error) {
	if receiver.IsObject() {
		if registry, ok := receiver.AsObject().Internal().(*finalizationRegistry); ok {
			return registry, nil
		}
	}
	return nil, r.TypeError("FinalizationRegistry object expected")
}

func (s *finalizationState) weakTarget(r *moejs.Realm, value moejs.Value) (bool, error) {
	if value.IsObject() {
		return true, nil
	}
	if !value.IsSymbol() {
		return false, nil
	}
	registered, err := r.Call(s.keyFor, moejs.Undefined(), []moejs.Value{value})
	return err == nil && registered.IsUndefined(), err
}

func (v *Isolate) registerFinalizer(r *moejs.Realm, receiver moejs.Value, args []moejs.Value) (moejs.Value, error) {
	registry, err := registryFrom(r, receiver)
	if err != nil {
		return moejs.Undefined(), err
	}
	target, held, token := moejs.Arg(args, 0), moejs.Arg(args, 1), moejs.Arg(args, 2)
	valid, err := v.finalizers.weakTarget(r, target)
	if err != nil {
		return moejs.Undefined(), err
	}
	if !valid {
		return moejs.Undefined(), r.TypeError("invalid target")
	}
	if engine.SameValue(target, receiver) {
		return moejs.Undefined(), nil
	}
	if engine.SameValue(target, held) {
		return moejs.Undefined(), r.TypeError("held value cannot be the target")
	}
	if !token.IsUndefined() {
		valid, err := v.finalizers.weakTarget(r, token)
		if err != nil {
			return moejs.Undefined(), err
		}
		if !valid {
			return moejs.Undefined(), r.TypeError("invalid unregister token")
		}
	}
	marker, err := v.reachability.watch(r, target)
	if err != nil {
		return moejs.Undefined(), err
	}
	if !registry.tracked {
		mark, err := v.reachability.watch(r, receiver)
		if err != nil {
			return moejs.Undefined(), err
		}
		registry.tracked = true
		v.finalizers.registries = append(v.finalizers.registries, trackedRegistry{
			object: weak.Make(receiver.AsObject()), mark: mark,
		})
	}
	v.finalizers.order++
	registry.entries = append(registry.entries, finalizationEntry{
		target: marker, held: held, token: token, order: v.finalizers.order,
	})
	return moejs.Undefined(), nil
}

func (v *Isolate) unregisterFinalizer(r *moejs.Realm, receiver moejs.Value, args []moejs.Value) (moejs.Value, error) {
	registry, err := registryFrom(r, receiver)
	if err != nil {
		return moejs.Undefined(), err
	}
	token := moejs.Arg(args, 0)
	valid, err := v.finalizers.weakTarget(r, token)
	if err != nil {
		return moejs.Undefined(), err
	}
	if !valid {
		return moejs.Undefined(), r.TypeError("invalid unregister token")
	}
	if err := v.queueFinalizers(r); err != nil {
		return moejs.Undefined(), err
	}
	count := len(registry.entries)
	registry.entries = slices.DeleteFunc(registry.entries, func(entry finalizationEntry) bool {
		return engine.SameValue(entry.token, token)
	})
	return moejs.Bool(len(registry.entries) != count), nil
}

func (v *Isolate) queueFinalizers(r *moejs.Realm) error {
	s := &v.finalizers
	if len(s.registries) == 0 || !v.reachability.measure(r) {
		return nil
	}
	var jobs []finalizerJob
	tracked := s.registries[:0]
	for _, record := range s.registries {
		object := record.object.Value()
		if object == nil || !record.mark.live() {
			if object != nil {
				registry := object.Internal().(*finalizationRegistry)
				registry.tracked = false
			}
			continue
		}
		registry := object.Internal().(*finalizationRegistry)
		registry.entries = slices.DeleteFunc(registry.entries, func(entry finalizationEntry) bool {
			if entry.target.live() {
				return false
			}
			jobs = append(jobs, finalizerJob{callback: registry.callback, held: entry.held, target: entry.target, order: entry.order})
			return true
		})
		if len(registry.entries) != 0 {
			tracked = append(tracked, record)
		} else {
			registry.tracked = false
		}
	}
	clear(s.registries[len(tracked):])
	s.registries = tracked
	if len(jobs) == 0 {
		return nil
	}
	// A scan can find several targets together. Keep each target's
	// registrations adjacent, with the newest first as in QuickJS.
	newest := make(map[*reachabilityMark]uint64)
	for _, job := range jobs {
		newest[job.target] = max(newest[job.target], job.order)
	}
	slices.SortFunc(jobs, func(a, b finalizerJob) int {
		if order := cmp.Compare(newest[b.target], newest[a.target]); order != 0 {
			return order
		}
		return cmp.Compare(b.order, a.order)
	})
	release := r.AddLiveRoots(func(add func(moejs.Value)) {
		for _, job := range jobs {
			add(job.callback)
			add(job.held)
		}
	})
	defer release()
	for i := range jobs {
		job := &jobs[i]
		run := r.NewNativeDataFunction(r.InternGoString(finalizerFrame), 0, v.runFinalizer, job)
		if _, err := r.Call(s.queue, moejs.Undefined(), []moejs.Value{engine.ObjectValue(run)}); err != nil {
			return err
		}
	}
	return nil
}

func (job *finalizerJob) ReportLive(add func(moejs.Value), addBytes func(int)) {
	add(job.callback)
	add(job.held)
	addBytes(48)
}

func (v *Isolate) runFinalizer(r *moejs.Realm, fn *engine.FunctionData, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
	job := fn.Data().(*finalizerJob)
	_, err := r.Call(job.callback, moejs.Undefined(), []moejs.Value{job.held})
	if caught, ok := errors.AsType[*internalThrow](err); ok {
		v.reportInternalJob(r, caught)
	} else if value, ok := r.ThrownValue(err); ok {
		v.reportJobMessage(v.javascriptErrorLine(r, value))
	} else if err != nil {
		return moejs.Undefined(), err
	}
	// The completed job must release its held value before looking for the
	// next target. The native function carrying job is still a VM root.
	job.callback, job.held = moejs.Undefined(), moejs.Undefined()
	return moejs.Undefined(), v.queueFinalizers(r)
}
