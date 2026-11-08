package plane

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func installErrorConstructors(realm *moejs.Realm) (*errorStacks, error) {
	base := realm.ErrorPrototypeFor(engine.KindError)
	intrinsic := realm.ErrorConstructorFor(engine.KindError)
	stackKey := realm.KeyFromGoString("stack")
	engineStack, _ := realm.NewError(engine.KindError, "").GetOwnProperty(stackKey)
	stacks := &errorStacks{
		intrinsic: intrinsic,
		prototype: base,
		stackKey:  stackKey,
		get:       engineStack.Get,
		set:       engineStack.Set,
		limit:     engine.IntValue(10),
		prepare:   moejs.Undefined(),
	}
	if err := stacks.installPrototype(realm); err != nil {
		return nil, err
	}
	var err error
	stacks.internal, err = newInternalErrorBrand(realm)
	if err != nil {
		return nil, err
	}

	prototypeKey := realm.KeyFromGoString("prototype")
	constructorKey := realm.KeyFromGoString("constructor")
	names := []string{"Error", "EvalError", "RangeError", "ReferenceError", "SyntaxError", "TypeError", "URIError", "InternalError", "AggregateError", "SuppressedError"}
	for _, name := range names {
		original, err := realm.Global.GetProp(realm, realm.KeyFromGoString(name))
		if err != nil {
			return nil, err
		}
		var prototype *engine.Object
		switch name {
		case "InternalError", "SuppressedError":
			original = engine.ObjectValue(intrinsic)
			prototype = realm.NewObjectWithProto(base)
			if err := defineRuntimeProperty(realm, prototype, "name", moejs.String(name)); err != nil {
				return nil, err
			}
			if err := defineRuntimeProperty(realm, prototype, "message", moejs.String("")); err != nil {
				return nil, err
			}
		default:
			value, err := original.AsObject().GetProp(realm, prototypeKey)
			if err != nil {
				return nil, err
			}
			prototype = value.AsObject()
		}

		length := 1
		if name == "AggregateError" {
			length = 2
		}
		if name == "SuppressedError" {
			length = 3
		}
		var constructor *engine.Object
		construct := func(r *moejs.Realm, args []moejs.Value, target *engine.Object) (moejs.Value, error) {
			proto, err := r.GetPrototypeFromConstructor(target, constructor, prototype)
			if err != nil {
				return moejs.Undefined(), err
			}
			engineArgs := args
			if name == "SuppressedError" {
				engineArgs = []moejs.Value{moejs.Arg(args, 2), moejs.Arg(args, 3)}
			}
			value, err := r.Construct(original, engineArgs, original.AsObject())
			if err != nil {
				return moejs.Undefined(), err
			}
			object := value.AsObject()
			object.SetPrototypeOf(r, proto)
			object.Delete(r, stackKey)
			if name == "InternalError" {
				if err := stacks.internal.mark(r, value); err != nil {
					return moejs.Undefined(), err
				}
			}
			if name == "SuppressedError" {
				if err := defineRuntimeProperty(r, object, "error", moejs.Arg(args, 0)); err != nil {
					return moejs.Undefined(), err
				}
				if err := defineRuntimeProperty(r, object, "suppressed", moejs.Arg(args, 1)); err != nil {
					return moejs.Undefined(), err
				}
			}
			stack, err := stacks.capture(r, value, constructor, nil)
			if err != nil {
				return moejs.Undefined(), err
			}
			_, err = r.Call(stacks.set, value, []moejs.Value{stack})
			return value, err
		}
		constructor = realm.NewNativeConstructor(realm.InternGoString(name), length,
			func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
				return construct(r, args, constructor)
			}, construct)
		if name == "Error" {
			stacks.constructor = constructor
			if err := stacks.installStatics(realm); err != nil {
				return nil, err
			}
		} else {
			constructor.SetPrototypeOf(realm, stacks.constructor)
		}
		if err := constructor.DefinePropertyOrThrow(realm, prototypeKey, engine.DataDescriptor(engine.ObjectValue(prototype), 0)); err != nil {
			return nil, err
		}
		prototype.Delete(realm, constructorKey)
		if err := defineRuntimeProperty(realm, prototype, "constructor", engine.ObjectValue(constructor)); err != nil {
			return nil, err
		}
		if err := defineRuntimeProperty(realm, realm.Global, name, engine.ObjectValue(constructor)); err != nil {
			return nil, err
		}
	}
	realm.AddLiveRoots(func(add func(moejs.Value)) {
		add(stacks.limit)
		add(stacks.prepare)
		add(engine.ObjectValue(stacks.callSitePrototype))
		add(stacks.internal.set)
		add(stacks.internal.add)
		add(stacks.internal.has)
	})
	return stacks, nil
}
