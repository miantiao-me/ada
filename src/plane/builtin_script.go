package plane

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func installBuiltinScript(rt *moejs.Runtime, script *moejs.Script) error {
	factory, err := rt.RunScript(script)
	if err != nil {
		return err
	}
	realm := rt.Realm()
	var methods []moejs.Value
	wrapMethod := rt.Function("", 3, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		name, length, fn := r.InternGoString(args[0].String()), int(args[1].AsNumber()), args[2]
		methods = append(methods, fn)
		builtin := r.NewHostFunction(name, length, func(r *moejs.Realm, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
			return r.Call(fn, this, args)
		})
		return engine.ObjectValue(builtin), nil
	})
	wrapConstructor := rt.Function("", 4, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		name, prototype, init := r.InternGoString(args[0].String()), args[1].AsObject(), args[2]
		abstract := args[3].AsBool()
		if !init.IsUndefined() {
			methods = append(methods, init)
		}
		var ctor *engine.Object
		ctor = r.NewNativeConstructor(name, 0,
			func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				if abstract {
					return moejs.Undefined(), r.TypeError("constructor requires 'new'")
				}
				return moejs.Undefined(), r.TypeError("Constructor requires 'new'")
			}, func(r *moejs.Realm, _ []moejs.Value, target *engine.Object) (moejs.Value, error) {
				if abstract && target == ctor {
					return moejs.Undefined(), r.TypeError("abstract class not constructable")
				}
				proto, err := r.GetPrototypeFromConstructor(target, ctor, prototype)
				if err != nil {
					return moejs.Undefined(), err
				}
				object := engine.ObjectValue(r.NewObjectWithProto(proto))
				if !init.IsUndefined() {
					_, err = r.Call(init, object, nil)
				}
				return object, err
			})
		return engine.ObjectValue(ctor), nil
	})
	if _, err := rt.CallFunction(factory, moejs.Undefined(), wrapMethod, wrapConstructor); err != nil {
		return err
	}
	// Native functions hold these JavaScript closures in Go, outside MoeJS's object graph.
	realm.AddLiveRoots(func(add func(moejs.Value)) {
		for _, method := range methods {
			add(method)
		}
	})
	return nil
}
