package plane

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

// The walk resolves each property once, in the order it will be written.
// A getter, toJSON, or a replacer can create a RawJSON object during the walk.
type jsonStringify struct {
	realm    *moejs.Realm
	out      engine.StringBuilder
	replacer moejs.Value
	keys     []engine.PropertyKey
	gap      *engine.String
	active   map[*engine.Object]struct{}
	current  moejs.Value
	work     int
	reserved int
}

func stringifyJSON(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	value := moejs.Arg(args, 0)
	w := jsonStringify{realm: r, active: make(map[*engine.Object]struct{})}
	if err := w.options(moejs.Arg(args, 1), moejs.Arg(args, 2)); err != nil {
		return moejs.Undefined(), err
	}
	key := r.KeyFromGoString("")
	var holder *engine.Object
	if engine.IsCallable(w.replacer) {
		holder = r.NewObject()
		if err := holder.CreateDataPropertyOrThrow(r, key, value); err != nil {
			return moejs.Undefined(), err
		}
	}
	release := r.AddLiveRoots(func(add func(moejs.Value)) {
		add(w.current)
		if w.gap != nil {
			add(engine.StringValue(w.gap))
		}
		for _, key := range w.keys {
			add(key.Value())
		}
		if holder != nil {
			add(engine.ObjectValue(holder))
		}
		for object := range w.active {
			add(engine.ObjectValue(object))
		}
	})
	defer release()
	value, err := w.resolve(holder, key, value)
	if err != nil || value.IsUndefined() {
		return moejs.Undefined(), err
	}
	if err := w.write(value); err != nil {
		return moejs.Undefined(), err
	}
	return engine.StringValue(w.out.String()), nil
}

// QuickJS exports an isolated UTF-16 surrogate as its three WTF-8 bytes.
// This matters when raw JSON writes a code unit without quoting it.
func jsOutputText(value moejs.Value) string {
	text := value.String()
	if !value.IsString() || !strings.ContainsRune(text, utf8.RuneError) {
		return text
	}
	source := value.AsString()
	units := source.UTF16()
	var output []byte
	start := 0
	for i := 0; i < len(units); i++ {
		unit := units[i]
		if !utf16.IsSurrogate(rune(unit)) {
			continue
		}
		if unit <= 0xdbff && i+1 < len(units) && units[i+1] >= 0xdc00 && units[i+1] <= 0xdfff {
			i++
			continue
		}
		if output == nil {
			output = make([]byte, 0, len(text))
		}
		output = append(output, source.Substring(start, i).GoString()...)
		output = append(output, byte(0xe0|unit>>12), byte(0x80|(unit>>6)&0x3f), byte(0x80|unit&0x3f))
		start = i + 1
	}
	if output == nil {
		return text
	}
	return string(append(output, source.Substring(start, len(units)).GoString()...))
}

func (w *jsonStringify) options(replacer, space moejs.Value) error {
	r := w.realm
	if engine.IsCallable(replacer) {
		w.replacer = replacer
	} else if array, err := r.IsArray(replacer); err != nil {
		return err
	} else if array {
		if err := w.propertyList(replacer.AsObject()); err != nil {
			return err
		}
	}
	if space.IsObject() {
		switch space.AsObject().Class() {
		case engine.ClassNumber:
			n, err := r.ToNumber(space)
			if err != nil {
				return err
			}
			space = engine.NumberValue(n)
		case engine.ClassString:
			s, err := r.ToString(space)
			if err != nil {
				return err
			}
			space = engine.StringValue(s)
		}
	}
	switch {
	case space.IsNumber():
		if n := engine.ToIntegerOrInfinityFloat(space.AsNumber()); n > 0 {
			w.gap = engine.FromGoString("          "[:int(min(10, n))])
		}
	case space.IsString():
		if s := space.AsString(); s.Len() > 0 {
			w.gap = s.Substring(0, min(10, s.Len()))
		}
	}
	return nil
}

func (w *jsonStringify) propertyList(array *engine.Object) error {
	r := w.realm
	length, err := r.LengthOfArrayLike(array)
	if err != nil {
		return err
	}
	w.keys = []engine.PropertyKey{}
	seen := make(map[engine.PropertyKey]struct{})
	for i := int64(0); i < length; i++ {
		if err := w.tick(); err != nil {
			return err
		}
		item, err := array.GetProp(r, w.index(i))
		if err != nil {
			return err
		}
		boxed := item.IsObject() && (item.AsObject().Class() == engine.ClassString ||
			item.AsObject().Class() == engine.ClassNumber)
		if !item.IsString() && !item.IsNumber() && !boxed {
			continue
		}
		text, err := r.ToString(item)
		if err != nil {
			return err
		}
		key := r.KeyFromString(text)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			w.keys = append(w.keys, key)
		}
	}
	return nil
}

func (w *jsonStringify) index(i int64) engine.PropertyKey {
	if i < math.MaxUint32 {
		return engine.IndexKey(uint32(i))
	}
	return w.realm.KeyFromGoString(strconv.FormatInt(i, 10))
}

func (w *jsonStringify) resolve(holder *engine.Object, key engine.PropertyKey, value moejs.Value) (moejs.Value, error) {
	r := w.realm
	if value.IsObject() || value.IsBigInt() {
		method, err := r.GetV(value, engine.StringKey(engine.AtomToJSON))
		if err != nil {
			return moejs.Undefined(), err
		}
		if engine.IsCallable(method) {
			value, err = r.Call(method, value, []moejs.Value{engine.StringValue(key.ToJSString(r))})
			if err != nil {
				return moejs.Undefined(), err
			}
		}
	}
	if engine.IsCallable(w.replacer) {
		var err error
		value, err = r.Call(w.replacer, engine.ObjectValue(holder), []moejs.Value{engine.StringValue(key.ToJSString(r)), value})
		if err != nil {
			return moejs.Undefined(), err
		}
	}
	if value.IsSymbol() || engine.IsCallable(value) {
		return moejs.Undefined(), nil
	}
	if value.IsObject() {
		object := value.AsObject()
		switch object.Class() {
		case engine.ClassNumber:
			n, err := r.ToNumber(value)
			return engine.NumberValue(n), err
		case engine.ClassString:
			s, err := r.ToString(value)
			if err != nil {
				return moejs.Undefined(), err
			}
			return engine.StringValue(s), nil
		case engine.ClassBoolean, engine.ClassBigInt:
			primitive, _ := object.PrimitiveValue()
			return primitive, nil
		}
	}
	return value, nil
}

func (w *jsonStringify) write(value moejs.Value) error {
	w.current = value
	switch value.Type() {
	case engine.TypeObject:
		object := value.AsObject()
		if isRawJSON(value) {
			text, _ := object.GetOwnProperty(w.realm.KeyFromGoString("rawJSON"))
			return w.text(text.Value.AsString())
		}
		return w.container(object)
	case engine.TypeString:
		return w.quote(value.AsString())
	case engine.TypeNumber:
		if n := value.AsNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			var scratch [32]byte
			return w.ascii(string(engine.AppendNumber(scratch[:0], n)))
		}
	case engine.TypeBoolean:
		if value.AsBool() {
			return w.ascii("true")
		}
		return w.ascii("false")
	case engine.TypeBigInt:
		return w.realm.TypeError("BigInt are forbidden in JSON.stringify")
	}
	return w.ascii("null")
}

func (w *jsonStringify) container(object *engine.Object) error {
	if _, cycle := w.active[object]; cycle {
		return w.realm.TypeError("circular reference")
	}
	if len(w.active) >= engine.MaxToGoDepth {
		return w.realm.RangeError("Maximum call stack size exceeded")
	}
	w.active[object] = struct{}{}
	defer delete(w.active, object)
	array, err := w.realm.IsArray(engine.ObjectValue(object))
	if err != nil {
		return err
	}
	if array {
		return w.array(object)
	}
	return w.object(object)
}

func (w *jsonStringify) array(object *engine.Object) error {
	length, err := w.realm.LengthOfArrayLike(object)
	if err != nil {
		return err
	}
	if err := w.ascii("["); err != nil {
		return err
	}
	for i := int64(0); i < length; i++ {
		value, err := w.property(object, w.index(i))
		if err != nil {
			return err
		}
		if err := w.separator(i != 0); err != nil {
			return err
		}
		if err := w.write(value); err != nil {
			return err
		}
	}
	if length != 0 {
		if err := w.newline(len(w.active) - 1); err != nil {
			return err
		}
	}
	return w.ascii("]")
}

func (w *jsonStringify) object(object *engine.Object) error {
	keys := w.keys
	if keys == nil {
		var err error
		keys, err = w.realm.EnumerableOwnKeys(object)
		if err != nil {
			return err
		}
	}
	if err := w.ascii("{"); err != nil {
		return err
	}
	wrote := false
	for _, key := range keys {
		value, err := w.property(object, key)
		if err != nil {
			return err
		}
		if value.IsUndefined() {
			continue
		}
		w.current = value
		if err := w.separator(wrote); err != nil {
			return err
		}
		if err := w.quote(key.ToJSString(w.realm)); err != nil {
			return err
		}
		colon := ":"
		if w.gap != nil {
			colon = ": "
		}
		if err := w.ascii(colon); err != nil {
			return err
		}
		if err := w.write(value); err != nil {
			return err
		}
		wrote = true
	}
	if wrote {
		if err := w.newline(len(w.active) - 1); err != nil {
			return err
		}
	}
	return w.ascii("}")
}

func (w *jsonStringify) property(holder *engine.Object, key engine.PropertyKey) (moejs.Value, error) {
	if err := w.tick(); err != nil {
		return moejs.Undefined(), err
	}
	value, err := holder.GetProp(w.realm, key)
	if err != nil {
		return moejs.Undefined(), err
	}
	value, err = w.resolve(holder, key, value)
	w.current = value
	return value, err
}

func (w *jsonStringify) tick() error {
	w.work++
	if w.work%1024 == 0 {
		return w.realm.CheckInterrupt()
	}
	return nil
}

func (w *jsonStringify) separator(comma bool) error {
	if comma {
		if err := w.ascii(","); err != nil {
			return err
		}
	}
	return w.newline(len(w.active))
}

func (w *jsonStringify) newline(depth int) error {
	if w.gap == nil {
		return nil
	}
	if err := w.reserve(1 + depth*w.gap.Len()); err != nil {
		return err
	}
	w.out.WriteASCII('\n')
	for range depth {
		w.out.WriteString(w.gap)
	}
	return nil
}

func (w *jsonStringify) quote(s *engine.String) error {
	if text, ok := s.ASCII(); ok {
		plain := true
		for i := range len(text) {
			c := text[i]
			if c < 0x20 || c == '"' || c == '\\' {
				plain = false
				break
			}
			if i != 0 && i%65536 == 0 {
				if err := w.realm.CheckInterrupt(); err != nil {
					return err
				}
			}
		}
		if plain {
			if err := w.reserve(2 + len(text)); err != nil {
				return err
			}
			w.out.WriteASCII('"')
			w.out.WriteString(s)
			w.out.WriteASCII('"')
			return nil
		}
	}
	quoted, err := w.realm.JSONStringify(engine.StringValue(s))
	if err != nil {
		return err
	}
	return w.text(quoted)
}

func (w *jsonStringify) ascii(text string) error {
	if err := w.reserve(len(text)); err != nil {
		return err
	}
	w.out.WriteGoString(text)
	return nil
}

func (w *jsonStringify) text(text *engine.String) error {
	if err := w.reserve(text.Len()); err != nil {
		return err
	}
	w.out.WriteString(text)
	return nil
}

func (w *jsonStringify) reserve(units int) error {
	length := w.out.Len() + units
	if length > engine.MaxStringLength {
		return w.realm.RangeError("Invalid string length")
	}
	if length <= w.reserved {
		return nil
	}
	// Meter the growing buffer before appending to it. It can switch from
	// ASCII to UTF-16 when a value or the indentation uses wide characters.
	next := min(engine.MaxStringLength, max(length, w.reserved*2, 64))
	if err := w.realm.ChargeMemory(2 * (next - w.reserved)); err != nil {
		return err
	}
	w.reserved = next
	return nil
}
