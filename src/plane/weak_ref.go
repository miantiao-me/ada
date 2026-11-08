package plane

import (
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

type weakRefData struct {
	target *reachabilityMark
	object weak.Pointer[engine.Object]
	symbol weak.Pointer[engine.Symbol]
}

func (v *Isolate) installWeakRef(r *moejs.Realm) error {
	prototype := r.NewObject()
	deref := r.NewNativeFunction(r.InternGoString("deref"), 0, v.derefWeakRef)
	if err := defineRuntimeProperty(r, prototype, "deref", engine.ObjectValue(deref)); err != nil {
		return err
	}
	tag := engine.DataDescriptor(moejs.String("WeakRef"), 0)
	tag.SetConfigurable(true)
	if err := prototype.DefinePropertyOrThrow(r, engine.SymbolKey(engine.SymToStringTag), tag); err != nil {
		return err
	}
	var constructor *engine.Object
	constructor = r.NewNativeConstructor(r.InternGoString("WeakRef"), 1,
		func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), r.TypeError("constructor requires 'new'")
		},
		func(r *moejs.Realm, args []moejs.Value, newTarget *engine.Object) (moejs.Value, error) {
			target := moejs.Arg(args, 0)
			valid, err := v.finalizers.weakTarget(r, target)
			if err != nil {
				return moejs.Undefined(), err
			}
			if !valid {
				return moejs.Undefined(), r.TypeError("invalid target")
			}
			proto, err := r.GetPrototypeFromConstructor(newTarget, constructor, prototype)
			if err != nil {
				return moejs.Undefined(), err
			}
			mark, err := v.reachability.watch(r, target)
			if err != nil {
				return moejs.Undefined(), err
			}
			weakRef := &weakRefData{target: mark}
			if target.IsObject() {
				weakRef.object = weak.Make(target.AsObject())
			} else {
				weakRef.symbol = weak.Make(target.AsSymbol())
			}
			object := r.NewObjectWithProto(proto)
			object.SetInternal(weakRef)
			return engine.ObjectValue(object), nil
		})
	if err := constructor.DefinePropertyOrThrow(r, r.KeyFromGoString("prototype"),
		engine.DataDescriptor(engine.ObjectValue(prototype), 0)); err != nil {
		return err
	}
	if err := defineRuntimeProperty(r, prototype, "constructor", engine.ObjectValue(constructor)); err != nil {
		return err
	}
	return defineRuntimeProperty(r, r.Global, "WeakRef", engine.ObjectValue(constructor))
}

func (v *Isolate) derefWeakRef(r *moejs.Realm, receiver moejs.Value, _ []moejs.Value) (moejs.Value, error) {
	if receiver.IsObject() {
		if ref, ok := receiver.AsObject().Internal().(*weakRefData); ok {
			// QuickJS does not retain a dereferenced object for the rest of the job.
			if ref.target != nil && v.reachability.measure(r) && !ref.target.live() {
				*ref = weakRefData{}
			}
			if target := ref.object.Value(); target != nil {
				return engine.ObjectValue(target), nil
			}
			if target := ref.symbol.Value(); target != nil {
				return engine.SymbolValue(target), nil
			}
			return moejs.Undefined(), nil
		}
	}
	return moejs.Undefined(), r.TypeError("WeakRef object expected")
}
