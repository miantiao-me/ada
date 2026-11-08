package plane

import (
	"strconv"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func (s *errorStacks) newJSONParse(r *moejs.Realm) (*engine.Object, error) {
	reflect, err := r.Global.GetProp(r, r.KeyFromGoString("Reflect"))
	if err != nil {
		return nil, err
	}
	deleteProperty, err := reflect.AsObject().GetProp(r, r.KeyFromGoString("deleteProperty"))
	if err != nil {
		return nil, err
	}
	return r.NewNativeFunction(r.InternGoString("parse"), 2,
		func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			text, err := r.ToString(moejs.Arg(args, 0))
			if err != nil {
				return moejs.Undefined(), err
			}
			value, err := r.JSONParse(text)
			if err != nil {
				return moejs.Undefined(), s.jsonParseError(r, text, err)
			}
			reviver := moejs.Arg(args, 1)
			if !engine.IsCallable(reviver) {
				return value, nil
			}
			return reviveJSON(r, text, value, reviver, deleteProperty)
		}), nil
}

func (s *errorStacks) jsonParseError(r *moejs.Realm, text *engine.String, err error) error {
	exception, ok := err.(*engine.Exception)
	if !ok || !exception.Value.IsObject() ||
		exception.Value.AsObject().Proto() != r.ErrorPrototypeFor(engine.KindSyntaxError) {
		return err
	}
	_, source, scanErr := scanJSONSource(r, text, false)
	if scanErr != nil {
		return scanErr
	}
	if source.message == "" {
		return err
	}
	value := exception.Value
	object := value.AsObject()
	if err := object.SetProp(r, r.KeyFromGoString("message"), moejs.String(source.syntaxMessage())); err != nil {
		return err
	}
	if _, err := r.Call(s.set, value, []moejs.Value{moejs.Undefined()}); err != nil {
		return err
	}
	object.Delete(r, s.stackKey)
	location := errorCallSite{
		file: "<input>", line: source.line, sourceOnly: true,
		column: source.byteOffset(source.start) - source.byteOffset(source.lineStart) + 1,
	}
	stack, stackErr := s.capture(r, value, nil, nil, location)
	if stackErr != nil {
		return stackErr
	}
	if _, err := r.Call(s.set, value, []moejs.Value{stack}); err != nil {
		return err
	}
	return exception
}

type jsonRevival struct {
	realm      *moejs.Realm
	text       *engine.String
	fn, remove moejs.Value
	active     []moejs.Value
	visits     int
}

func reviveJSON(r *moejs.Realm, text *engine.String, value, fn, remove moejs.Value) (moejs.Value, error) {
	root := r.NewObject()
	key := r.KeyFromGoString("")
	if err := root.CreateDataPropertyOrThrow(r, key, value); err != nil {
		return moejs.Undefined(), err
	}
	revival := jsonRevival{realm: r, text: text, fn: fn, remove: remove}
	var record *jsonSourceValue
	release := r.AddLiveRoots(func(add func(moejs.Value)) {
		add(engine.ObjectValue(root))
		if record != nil {
			record.live(add)
		}
		for _, value := range revival.active {
			add(value)
		}
	})
	defer release()
	var err error
	record, _, err = scanJSONSource(r, text, true)
	if err != nil {
		return moejs.Undefined(), err
	}
	if err := record.bind(r, text, value); err != nil {
		return moejs.Undefined(), err
	}
	return revival.visit(root, key, record, 0)
}

func (v *jsonSourceValue) primitive() bool { return v.object == nil && v.array == nil }

func (v *jsonSourceValue) bind(r *moejs.Realm, text *engine.String, value moejs.Value) error {
	if v.duplicate {
		if v.primitive() {
			var err error
			v.original, err = r.JSONParse(text.Substring(v.start, v.end))
			return err
		}
		// A duplicated container was overwritten before the reviver
		// started. The first record can never match its replacement.
		return nil
	}
	v.original = value
	for key, child := range v.object {
		item, err := value.AsObject().GetProp(r, key)
		if err != nil {
			return err
		}
		if err := child.bind(r, text, item); err != nil {
			return err
		}
	}
	for i, child := range v.array {
		item, err := value.AsObject().GetProp(r, r.KeyFromGoString(strconv.Itoa(i)))
		if err != nil {
			return err
		}
		if err := child.bind(r, text, item); err != nil {
			return err
		}
	}
	return nil
}

func (v *jsonSourceValue) live(add func(moejs.Value)) {
	add(v.original)
	for _, child := range v.object {
		child.live(add)
	}
	for _, child := range v.array {
		child.live(add)
	}
}

func (w *jsonRevival) visit(holder *engine.Object, key engine.PropertyKey, record *jsonSourceValue, depth int) (moejs.Value, error) {
	r := w.realm
	if depth > engine.MaxToGoDepth {
		return moejs.Undefined(), r.RangeError("Maximum call stack size exceeded")
	}
	w.visits++
	if w.visits%256 == 0 {
		if err := r.CheckInterrupt(); err != nil {
			return moejs.Undefined(), err
		}
	}
	value, err := holder.GetProp(r, key)
	if err != nil {
		return moejs.Undefined(), err
	}
	if record != nil && (!engine.SameValue(record.original, value) || record.duplicate && !record.primitive()) {
		record = nil
	}
	context := r.NewObject()
	w.active = append(w.active, value, engine.ObjectValue(context))
	defer func() { w.active = w.active[:len(w.active)-2] }()
	if value.IsObject() {
		if err := w.children(value, record, depth); err != nil {
			return moejs.Undefined(), err
		}
	} else if record != nil {
		source := engine.StringValue(w.text.Substring(record.start, record.end))
		if err := context.CreateDataPropertyOrThrow(r, r.KeyFromGoString("source"), source); err != nil {
			return moejs.Undefined(), err
		}
	}
	return r.Call(w.fn, engine.ObjectValue(holder), []moejs.Value{
		engine.StringValue(key.ToJSString(r)), value, engine.ObjectValue(context),
	})
}

func (w *jsonRevival) children(value moejs.Value, record *jsonSourceValue, depth int) error {
	r := w.realm
	holder := value.AsObject()
	array, err := r.IsArray(value)
	if err != nil {
		return err
	}
	if array {
		length, err := r.LengthOfArrayLike(holder)
		if err != nil {
			return err
		}
		for i := int64(0); i < length; i++ {
			var child *jsonSourceValue
			if record != nil && i < int64(len(record.array)) {
				child = record.array[i]
			}
			if err := w.update(holder, r.KeyFromGoString(strconv.FormatInt(i, 10)), child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	keys, err := r.EnumerableOwnKeys(holder)
	if err != nil {
		return err
	}
	for _, key := range keys {
		var child *jsonSourceValue
		if record != nil {
			child = record.object[key]
		}
		if err := w.update(holder, key, child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (w *jsonRevival) update(holder *engine.Object, key engine.PropertyKey, record *jsonSourceValue, depth int) error {
	value, err := w.visit(holder, key, record, depth)
	if err != nil {
		return err
	}
	if value.IsUndefined() {
		_, err = w.realm.Call(w.remove, moejs.Undefined(), []moejs.Value{
			engine.ObjectValue(holder), engine.StringValue(key.ToJSString(w.realm)),
		})
	} else {
		_, err = holder.CreateDataProperty(w.realm, key, value)
	}
	return err
}
