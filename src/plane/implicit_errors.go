package plane

import (
	"errors"
	"strings"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/engine"
)

func (v *Isolate) installExceptionAdapter(rt *moejs.Runtime) error {
	s := v.stacks
	realm := rt.Realm()
	// The guest limit is coerced when the stack is built. Retain enough
	// native frames to apply that limit after internal frames are removed.
	if err := s.intrinsic.SetProp(realm, realm.KeyFromGoString("stackTraceLimit"), engine.IntValue(2*maxErrorStackFrames)); err != nil {
		return err
	}
	adapter := rt.Function("", 1, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		return v.dispatchException(r, moejs.Arg(args, 0))
	})
	return bindRuntimeFunction(rt, exceptionBinding, adapter)
}

func bindRuntimeFunction(rt *moejs.Runtime, name string, fn moejs.Value) error {
	if err := rt.SetGlobal(name, fn); err != nil {
		return err
	}
	script, err := moejs.CompileScript("ada:runtime binding", "const "+name+" = globalThis."+name+"; delete globalThis."+name)
	if err != nil {
		return err
	}
	_, err = rt.RunScript(script)
	return err
}

func (v *Isolate) adaptThrown(r *moejs.Realm, err error) error {
	if exception, ok := errors.AsType[*engine.Exception](err); ok {
		if _, adaptErr := v.dispatchException(r, exception.Value); adaptErr != nil {
			return adaptErr
		}
	}
	return err
}

func (s *errorStacks) adaptImplicit(r *moejs.Realm, value moejs.Value) error {
	if !value.IsObject() || s.building {
		return nil
	}
	object := value.AsObject()
	data := object.ErrorData()
	if data == nil {
		return nil
	}
	if desc, own := object.GetOwnProperty(s.stackKey); !own || desc.Get != s.get {
		// Errors constructed through the guest constructors already have
		// the inherited stack. Leave their messages and overrides intact.
		return nil
	}
	frames := data.Frames()
	s.building = true
	defer func() { s.building = false }()
	key := r.KeyFromGoString("message")
	if desc, ok := object.GetOwnProperty(key); ok && desc.Value.IsString() && object.Proto() != nil {
		old := desc.Value.String()
		name, _ := object.Proto().GetOwnProperty(r.KeyFromGoString("name"))
		if message := implicitMessage(name.Value.String(), old, frames); message != old {
			if err := object.SetProp(r, key, moejs.String(message)); err != nil {
				return err
			}
		}
	}
	stack := moejs.Undefined()
	if len(frames) == 0 && !engine.IsCallable(s.prepare) {
		// A native stack can already have been read or explicitly assigned
		// before reaching us, for example through a promise reaction.
		old, err := r.Call(s.get, value, nil)
		if err != nil {
			return err
		}
		if old.IsString() {
			text := old.String()
			header := (&engine.Exception{Value: value}).Error()
			if text == header {
				text = ""
			}
			stack = moejs.String(text)
		}
	} else {
		limit, err := s.traceLimit(r)
		if err != nil {
			return err
		}
		if _, err := r.Call(s.set, value, []moejs.Value{moejs.Undefined()}); err != nil {
			return err
		}
		object.Delete(r, s.stackKey)
		stack, err = s.render(r, value, s.stackSites(frames, limit))
		if err != nil {
			return err
		}
	}
	object.Delete(r, s.stackKey)
	_, err := r.Call(s.set, value, []moejs.Value{stack})
	return err
}

func implicitMessage(kind, message string, frames []engine.StackFrame) string {
	switch kind {
	case "TypeError":
		if prefix, rest, ok := strings.Cut(message, " (reading '"); ok && strings.HasSuffix(rest, "')") {
			if base, ok := strings.CutPrefix(prefix, "Cannot read properties of "); ok && (base == "undefined" || base == "null") {
				return "cannot read property '" + strings.TrimSuffix(rest, "')") + "' of " + base
			}
		}
		if rest, ok := strings.CutPrefix(message, "Cannot set property '"); ok {
			return "cannot set property '" + rest
		}
		if rest, ok := strings.CutPrefix(message, "Cannot assign to read only property '"); ok {
			if name, _, ok := strings.Cut(rest, "' of "); ok {
				return "'" + name + "' is read-only"
			}
		}
		if strings.HasPrefix(message, "String.prototype.") && strings.HasSuffix(message, " called on null or undefined") {
			return "null or undefined are forbidden"
		}
		if strings.HasPrefix(message, "Date.prototype.") && strings.HasSuffix(message, " requires that 'this' be a Date object") {
			return "not a Date object"
		}
		switch message {
		case "Cannot mix BigInt and other types, use explicit conversions", "Cannot convert a BigInt value to a number":
			return "cannot convert BigInt to number"
		case "Cannot convert a Symbol value to a number":
			return "cannot convert symbol to number"
		case "Cannot convert a Symbol value to a string":
			return "cannot convert symbol to string"
		case "null is not iterable":
			return "cannot read property 'Symbol.iterator' of null"
		case "undefined is not iterable":
			return "cannot read property 'Symbol.iterator' of undefined"
		case "Assignment to constant variable.":
			if name := constantAssignmentName(frames); name != "" {
				return "'" + name + "' is read-only"
			}
		}
		if strings.HasSuffix(message, " is not iterable") {
			return "value is not iterable"
		}
		if strings.HasSuffix(message, " is not a constructor") {
			return "not a constructor"
		}
		if strings.HasSuffix(message, " is not a function") {
			return "not a function"
		}
	case "ReferenceError":
		if name, found := strings.CutPrefix(message, "Cannot access '"); found && strings.HasSuffix(name, "' before initialization") {
			return strings.TrimSuffix(name, "' before initialization") + " is not initialized"
		}
	case "RangeError":
		switch message {
		case "Invalid array length":
			return "invalid array length"
		case "Division by zero":
			return "BigInt division by zero"
		case "Invalid time value":
			return "Date value is NaN"
		case "Invalid index":
			return "invalid array index"
		case "toFixed() digits argument must be between 0 and 100", "toExponential() argument must be between 0 and 100", "toPrecision() argument must be between 1 and 100":
			return "invalid number of digits"
		case "toString() radix must be between 2 and 36":
			return "toString() radix argument must be between 2 and 36"
		}
		if strings.HasPrefix(message, "Invalid count value: ") {
			return "invalid repeat count"
		}
		if index, ok := strings.CutPrefix(message, "Invalid index : "); ok {
			return "invalid array index: " + index
		}
	case "SyntaxError":
		if strings.HasPrefix(message, "Invalid regular expression: ") && strings.HasSuffix(message, ": Unterminated character class") {
			return "unexpected end"
		}
	}
	return message
}

func constantAssignmentName(frames []engine.StackFrame) string {
	if len(frames) == 0 {
		return ""
	}
	frame := frames[0]
	code := frame.Code()
	pc := int(frame.PC)
	if code == nil || pc+1 >= len(code.Code) || bytecode.Op(code.Code[pc]) != bytecode.ThrowConstAssign {
		return ""
	}
	return code.Consts[code.Code[pc+1]].Str
}
