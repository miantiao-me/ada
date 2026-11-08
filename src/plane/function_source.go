package plane

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func installFunctionSource(r *moejs.Realm) error {
	proto := r.FunctionPrototype
	original, err := proto.GetProp(r, r.KeyFromGoString("toString"))
	if err != nil {
		return err
	}
	prefix := r.InternGoString("function ")
	suffix := r.InternGoString("() {\n    [native code]\n}")
	method := r.NewHostFunction(r.InternGoString("toString"), 0,
		func(r *moejs.Realm, this moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			if !engine.IsCallable(this) {
				return moejs.Undefined(), r.TypeError("not a function")
			}
			obj := this.AsObject()
			if fn := obj.FunctionData(); fn != nil && fn.Kind() == engine.FuncBytecode &&
				fn.Code() != nil && fn.Code().SourceText() != "" {
				return r.Call(original, this, nil)
			}
			// QuickJS reads the current name for functions without recorded source.
			name, err := obj.GetProp(r, r.KeyFromGoString("name"))
			if err != nil {
				return moejs.Undefined(), err
			}
			text := engine.AtomEmpty
			if !name.IsUndefined() {
				text, err = r.ToString(name)
				if err != nil {
					return moejs.Undefined(), err
				}
			}
			head, err := r.Concat(prefix, text)
			if err != nil {
				return moejs.Undefined(), err
			}
			source, err := r.Concat(head, suffix)
			if err != nil {
				return moejs.Undefined(), err
			}
			return engine.StringValue(source), nil
		})
	r.AddLiveRoots(func(add func(moejs.Value)) { add(original) })
	if err := defineRuntimeProperty(r, proto, "toString", engine.ObjectValue(method)); err != nil {
		return err
	}
	for _, name := range []string{"fileName", "lineNumber", "columnNumber"} {
		get := r.NewNativeFunction(r.InternGoString("get "+name), 0,
			func(r *moejs.Realm, this moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				if !this.IsObject() {
					return moejs.Undefined(), nil
				}
				fn := this.AsObject().FunctionData()
				if fn == nil || fn.Kind() != engine.FuncBytecode || fn.Code() == nil {
					return moejs.Undefined(), nil
				}
				source := fn.Code().Source
				if source == nil || source.DefinitionLine == 0 {
					return moejs.Undefined(), nil
				}
				switch name {
				case "fileName":
					return engine.StringValue(r.InternGoString(source.Name)), nil
				case "lineNumber":
					return engine.NumberValue(float64(source.DefinitionLine)), nil
				default:
					return engine.NumberValue(float64(source.DefinitionColumn)), nil
				}
			})
		desc := engine.AccessorDescriptor(get, nil, 0)
		desc.SetConfigurable(true)
		if err := proto.DefinePropertyOrThrow(r, r.KeyFromGoString(name), desc); err != nil {
			return err
		}
	}
	return nil
}
