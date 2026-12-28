package plane

import (
	"cmp"
	"math"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func installLocaleMethods(r *moejs.Realm) error {
	normalize, err := r.StringPrototype.GetProp(r, r.KeyFromGoString("normalize"))
	if err != nil {
		return err
	}
	numberString, err := r.NumberPrototype.GetProp(r, r.KeyFromGoString("toString"))
	if err != nil {
		return err
	}
	r.AddLiveRoots(func(add func(moejs.Value)) {
		add(normalize)
		add(numberString)
	})
	compare := r.NewNativeFunction(r.InternGoString("localeCompare"), 1,
		func(r *moejs.Realm, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
			return compareLocaleStrings(r, this, moejs.Arg(args, 0), normalize)
		})
	if err := defineRuntimeProperty(r, r.StringPrototype, "localeCompare", engine.ObjectValue(compare)); err != nil {
		return err
	}
	number := r.NewNativeFunction(r.InternGoString("toLocaleString"), 0,
		func(r *moejs.Realm, this moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			if !this.IsNumber() && !(this.IsObject() && this.AsObject().Class() == engine.ClassNumber) {
				return moejs.Undefined(), r.TypeError("not a number")
			}
			return r.Call(numberString, this, nil)
		})
	if err := defineRuntimeProperty(r, r.NumberPrototype, "toLocaleString", engine.ObjectValue(number)); err != nil {
		return err
	}
	for _, format := range []struct{ name, layout string }{
		{"toLocaleString", "01/02/2006, 03:04:05 PM"},
		{"toLocaleDateString", "01/02/2006"},
		{"toLocaleTimeString", "03:04:05 PM"},
	} {
		method := r.NewNativeFunction(r.InternGoString(format.name), 0,
			func(r *moejs.Realm, this moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				return formatJSDate(r, this, format.layout)
			})
		if err := defineRuntimeProperty(r, r.DatePrototype, format.name, engine.ObjectValue(method)); err != nil {
			return err
		}
	}
	return nil
}

// Ada compares NFC-normalized code points and does not consult a locale.
func compareLocaleStrings(r *moejs.Realm, this, other, normalize moejs.Value) (moejs.Value, error) {
	if this.IsNullish() {
		return moejs.Undefined(), r.TypeError("null or undefined are forbidden")
	}
	left, err := r.ToString(this)
	if err != nil {
		return moejs.Undefined(), err
	}
	right, err := r.ToString(other)
	if err != nil {
		return moejs.Undefined(), err
	}
	if a, ascii := left.ASCII(); ascii {
		if b, ascii := right.ASCII(); ascii {
			return engine.IntValue(strings.Compare(a, b)), nil
		}
	}
	a, err := r.Call(normalize, engine.StringValue(left), nil)
	if err != nil {
		return moejs.Undefined(), err
	}
	b, err := r.Call(normalize, engine.StringValue(right), nil)
	if err != nil {
		return moejs.Undefined(), err
	}
	x, y := a.AsString().UTF16(), b.AsString().UTF16()
	for i := 0; len(x) != 0 && len(y) != 0; i++ {
		if i%1024 == 0 {
			if err := r.CheckInterrupt(); err != nil {
				return moejs.Undefined(), err
			}
		}
		leftPoint, restX := nextLocaleCodePoint(x)
		rightPoint, restY := nextLocaleCodePoint(y)
		if order := cmp.Compare(leftPoint, rightPoint); order != 0 {
			return engine.IntValue(order), nil
		}
		x, y = restX, restY
	}
	return engine.IntValue(cmp.Compare(len(x), len(y))), nil
}

func nextLocaleCodePoint(units []uint16) (rune, []uint16) {
	lead := rune(units[0])
	if lead >= 0xd800 && lead <= 0xdbff && len(units) > 1 {
		if trail := rune(units[1]); trail >= 0xdc00 && trail <= 0xdfff {
			return utf16.DecodeRune(lead, trail), units[2:]
		}
	}
	return lead, units[1:]
}

func formatJSDate(r *moejs.Realm, this moejs.Value, layout string) (moejs.Value, error) {
	if !this.IsObject() {
		return moejs.Undefined(), r.TypeError("not a Date object")
	}
	ms, ok := this.AsObject().DateValue()
	if !ok {
		return moejs.Undefined(), r.TypeError("not a Date object")
	}
	if math.IsNaN(ms) {
		return engine.StringValue(r.InternGoString("Invalid Date")), nil
	}
	stamp := time.UnixMilli(int64(ms)).In(r.TimeZone())
	// QuickJS truncates historical offsets to minutes before computing the local clock.
	if _, offset := stamp.Zone(); offset%60 != 0 {
		stamp = stamp.In(time.FixedZone("", offset/60*60))
	}
	return engine.StringValue(engine.FromGoString(stamp.Format(layout))), nil
}
