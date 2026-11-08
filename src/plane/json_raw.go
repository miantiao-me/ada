package plane

import (
	"errors"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

type rawJSONBrand struct{}

func isRawJSON(value moejs.Value) bool {
	if !value.IsObject() {
		return false
	}
	_, branded := value.AsObject().Internal().(rawJSONBrand)
	return branded
}

func (s *errorStacks) rawJSON(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	text, err := r.ToString(moejs.Arg(args, 0))
	if err != nil {
		return moejs.Undefined(), err
	}
	if text.Len() == 0 || !rawJSONBoundary(text.At(0)) || !rawJSONBoundary(text.At(text.Len()-1)) {
		return moejs.Undefined(), r.SyntaxError("invalid rawJSON string")
	}
	if _, err := r.JSONParse(text); err != nil {
		err = s.jsonParseError(r, text, err)
		if _, ok := errors.AsType[*engine.Exception](err); ok {
			err = r.SyntaxError("invalid rawJSON string")
		}
		return moejs.Undefined(), err
	}
	object := r.NewObjectWithProto(nil)
	desc := engine.DataDescriptor(engine.StringValue(text), 0)
	desc.SetEnumerable(true)
	if err := object.DefinePropertyOrThrow(r, r.KeyFromGoString("rawJSON"), desc); err != nil {
		return moejs.Undefined(), err
	}
	object.SetInternal(rawJSONBrand{})
	object.PreventExtensions(r)
	return engine.ObjectValue(object), nil
}

func rawJSONBoundary(c uint16) bool {
	return jsonDigit(c) || c >= 'a' && c <= 'z' || c == '-' || c == '"'
}

func (v *Isolate) installJSON(r *moejs.Realm) error {
	value, err := r.Global.GetProp(r, r.KeyFromGoString("JSON"))
	if err != nil {
		return err
	}
	object := value.AsObject()
	parse, err := v.stacks.newJSONParse(r)
	if err != nil {
		return err
	}
	keys, err := r.OwnKeys(object)
	if err != nil {
		return err
	}
	type tagProperty struct {
		key  engine.PropertyKey
		desc engine.PropertyDescriptor
	}
	var tags []tagProperty
	for _, key := range keys {
		if key.IsSymbol() {
			desc, _ := object.GetOwnProperty(key)
			tags = append(tags, tagProperty{key, desc})
		}
		if err := object.DeletePropertyOrThrow(r, key); err != nil {
			return err
		}
	}
	isRaw := r.NewNativeFunction(r.InternGoString("isRawJSON"), 1,
		func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			return moejs.Bool(isRawJSON(moejs.Arg(args, 0))), nil
		})
	raw := r.NewNativeFunction(r.InternGoString("rawJSON"), 1, v.stacks.rawJSON)
	stringify := r.NewNativeFunction(r.InternGoString("stringify"), 3, stringifyJSON)
	v.jsonStringify = engine.ObjectValue(stringify)
	r.AddLiveRoots(func(add func(moejs.Value)) { add(v.jsonStringify) })
	for _, method := range []struct {
		name string
		fn   *engine.Object
	}{{"isRawJSON", isRaw}, {"parse", parse}, {"rawJSON", raw}, {"stringify", stringify}} {
		if err := defineRuntimeProperty(r, object, method.name, engine.ObjectValue(method.fn)); err != nil {
			return err
		}
	}
	for _, tag := range tags {
		if err := object.DefinePropertyOrThrow(r, tag.key, tag.desc); err != nil {
			return err
		}
	}
	return nil
}
