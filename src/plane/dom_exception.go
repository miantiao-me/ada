package plane

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

var domExceptionCodes = [...]struct{ constant, name string }{
	{"INDEX_SIZE_ERR", "IndexSizeError"},
	{"DOMSTRING_SIZE_ERR", ""},
	{"HIERARCHY_REQUEST_ERR", "HierarchyRequestError"},
	{"WRONG_DOCUMENT_ERR", "WrongDocumentError"},
	{"INVALID_CHARACTER_ERR", "InvalidCharacterError"},
	{"NO_DATA_ALLOWED_ERR", ""},
	{"NO_MODIFICATION_ALLOWED_ERR", "NoModificationAllowedError"},
	{"NOT_FOUND_ERR", "NotFoundError"},
	{"NOT_SUPPORTED_ERR", "NotSupportedError"},
	{"INUSE_ATTRIBUTE_ERR", "InUseAttributeError"},
	{"INVALID_STATE_ERR", "InvalidStateError"},
	{"SYNTAX_ERR", "SyntaxError"},
	{"INVALID_MODIFICATION_ERR", "InvalidModificationError"},
	{"NAMESPACE_ERR", "NamespaceError"},
	{"INVALID_ACCESS_ERR", "InvalidAccessError"},
	{"VALIDATION_ERR", ""},
	{"TYPE_MISMATCH_ERR", "TypeMismatchError"},
	{"SECURITY_ERR", "SecurityError"},
	{"NETWORK_ERR", "NetworkError"},
	{"ABORT_ERR", "AbortError"},
	{"URL_MISMATCH_ERR", "URLMismatchError"},
	{"QUOTA_EXCEEDED_ERR", "QuotaExceededError"},
	{"TIMEOUT_ERR", "TimeoutError"},
	{"INVALID_NODE_TYPE_ERR", "InvalidNodeTypeError"},
	{"DATA_CLONE_ERR", "DataCloneError"},
}

func installDOMException(realm *moejs.Realm, stacks *errorStacks) error {
	baseError := engine.ObjectValue(stacks.intrinsic)
	prototypeValue, err := realm.Construct(baseError, nil, baseError.AsObject())
	if err != nil {
		return err
	}
	prototype := prototypeValue.AsObject()
	stackKey := realm.KeyFromGoString("stack")
	if _, err := realm.Call(stacks.set, prototypeValue, []moejs.Value{moejs.Undefined()}); err != nil {
		return err
	}
	prototype.Delete(realm, stackKey)

	weakMap, err := realm.Global.GetProp(realm, realm.KeyFromGoString("WeakMap"))
	if err != nil {
		return err
	}
	data, err := realm.Construct(weakMap, nil, weakMap.AsObject())
	if err != nil {
		return err
	}
	get, err := data.AsObject().GetProp(realm, realm.KeyFromGoString("get"))
	if err != nil {
		return err
	}
	set, err := data.AsObject().GetProp(realm, realm.KeyFromGoString("set"))
	if err != nil {
		return err
	}

	var ctor *engine.Object
	ctor = realm.NewNativeConstructor(realm.InternGoString("DOMException"), 0,
		func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), r.TypeError("constructor requires 'new'")
		}, func(r *moejs.Realm, args []moejs.Value, target *engine.Object) (moejs.Value, error) {
			proto, err := r.GetPrototypeFromConstructor(target, ctor, prototype)
			if err != nil {
				return moejs.Undefined(), err
			}
			message, name := moejs.String(""), moejs.String("Error")
			for i, field := range []*moejs.Value{&message, &name} {
				if arg := moejs.Arg(args, i); !arg.IsUndefined() {
					text, err := r.ToString(arg)
					if err != nil {
						return moejs.Undefined(), err
					}
					*field = engine.StringValue(text)
				}
			}
			nameText := name.String()
			var code int64
			for i, item := range domExceptionCodes {
				if item.name != "" && item.name == nameText {
					code = int64(i + 1)
					break
				}
			}
			object := engine.ObjectValue(r.NewObjectWithProto(proto))
			fields := engine.ObjectValue(r.NewArray(name, message, engine.Int64Value(code)))
			if _, err := r.Call(set, data, []moejs.Value{object, fields}); err != nil {
				return moejs.Undefined(), err
			}
			stack, err := stacks.capture(r, object, ctor, nil)
			if err != nil {
				return moejs.Undefined(), err
			}
			return object, defineRuntimeProperty(r, object.AsObject(), "stack", stack)
		})
	for i, name := range []string{"name", "message", "code"} {
		getter := realm.NewNativeFunction(realm.InternGoString("get "+name), 0,
			func(r *moejs.Realm, this moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				fields, err := r.Call(get, data, []moejs.Value{this})
				if err != nil {
					return moejs.Undefined(), err
				}
				if fields.IsUndefined() {
					return moejs.Undefined(), r.TypeError("DOMException object expected")
				}
				return fields.AsObject().GetProp(r, engine.IndexKey(uint32(i)))
			})
		desc := engine.AccessorDescriptor(getter, nil, 0)
		desc.SetEnumerable(true)
		desc.SetConfigurable(true)
		if err := prototype.DefinePropertyOrThrow(realm, realm.KeyFromGoString(name), desc); err != nil {
			return err
		}
	}
	symbol, err := realm.Global.GetProp(realm, realm.KeyFromGoString("Symbol"))
	if err != nil {
		return err
	}
	tag, err := symbol.AsObject().GetProp(realm, realm.KeyFromGoString("toStringTag"))
	if err != nil {
		return err
	}
	desc := engine.DataDescriptor(moejs.String("DOMException"), 0)
	desc.SetConfigurable(true)
	if err := prototype.DefinePropertyOrThrow(realm, engine.SymbolKey(tag.AsSymbol()), desc); err != nil {
		return err
	}
	if err := defineRuntimeProperty(realm, prototype, "constructor", engine.ObjectValue(ctor)); err != nil {
		return err
	}
	if err := ctor.DefinePropertyOrThrow(realm, realm.KeyFromGoString("prototype"), engine.DataDescriptor(prototypeValue, 0)); err != nil {
		return err
	}
	for i, item := range domExceptionCodes {
		desc := engine.DataDescriptor(engine.Int64Value(int64(i+1)), 0)
		desc.SetEnumerable(true)
		for _, object := range []*engine.Object{ctor, prototype} {
			if err := object.DefinePropertyOrThrow(realm, realm.KeyFromGoString(item.constant), desc); err != nil {
				return err
			}
		}
	}
	return defineRuntimeProperty(realm, realm.Global, "DOMException", engine.ObjectValue(ctor))
}
