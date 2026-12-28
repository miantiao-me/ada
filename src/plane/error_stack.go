package plane

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/engine"
)

type errorStacks struct {
	intrinsic          *engine.Object
	constructor        *engine.Object
	prototype          *engine.Object
	callSitePrototype  *engine.Object
	stackKey           engine.PropertyKey
	get, set           moejs.Value
	limit, prepare     moejs.Value
	building           bool
	internal           internalErrorBrand
	promiseConstructor *engine.Object
	constructorSites   map[constructorSite]stackPosition
}

func (s *errorStacks) installPrototype(realm *moejs.Realm) error {
	get := realm.NewNativeFunction(realm.InternGoString("get stack"), 0,
		func(r *moejs.Realm, receiver moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			if !receiver.IsObject() {
				return moejs.Undefined(), r.TypeError("not an object")
			}
			return r.Call(s.get, receiver, nil)
		})
	set := realm.NewNativeFunction(realm.InternGoString("set stack"), 1,
		func(r *moejs.Realm, receiver moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if !receiver.IsObject() {
				return moejs.Undefined(), r.TypeError("not an object")
			}
			value := moejs.Arg(args, 0)
			if !value.IsString() {
				return moejs.Undefined(), r.TypeError("Error.prototype.stack setter expects a string")
			}
			object := receiver.AsObject()
			if object == s.prototype {
				return moejs.Undefined(), r.TypeError("Error.prototype.stack setter called on the home object")
			}
			has, err := r.HasOwn(object, s.stackKey)
			if err != nil {
				return moejs.Undefined(), err
			}
			if has {
				return moejs.Undefined(), object.SetProp(r, s.stackKey, value)
			}
			return moejs.Undefined(), object.CreateDataPropertyOrThrow(r, s.stackKey, value)
		})
	descriptor := engine.AccessorDescriptor(get, set, 0)
	descriptor.SetConfigurable(true)
	return s.prototype.DefinePropertyOrThrow(realm, s.stackKey, descriptor)
}

func (s *errorStacks) installStatics(realm *moejs.Realm) error {
	isError, err := s.intrinsic.GetProp(realm, realm.KeyFromGoString("isError"))
	if err != nil {
		return err
	}
	if err := defineRuntimeProperty(realm, s.constructor, "isError", isError); err != nil {
		return err
	}
	var capture *engine.Object
	capture = realm.NewNativeFunction(realm.InternGoString("captureStackTrace"), 2,
		func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			object, filter := moejs.Arg(args, 0), moejs.Arg(args, 1)
			if !object.IsObject() {
				return moejs.Undefined(), r.TypeError("not an object")
			}
			if s.building {
				return moejs.Undefined(), nil
			}
			var skip *engine.Object
			if engine.IsCallable(filter) {
				skip = filter.AsObject()
			}
			stack, err := s.capture(r, object, capture, skip)
			if err != nil {
				return moejs.Undefined(), err
			}
			descriptor := engine.DataDescriptor(stack, 0)
			descriptor.SetWritable(true)
			descriptor.SetConfigurable(true)
			_, err = object.AsObject().DefineOwnProperty(r, s.stackKey, descriptor)
			return moejs.Undefined(), ignoreStackException(err)
		})
	if err := defineRuntimeProperty(realm, s.constructor, "captureStackTrace", engine.ObjectValue(capture)); err != nil {
		return err
	}

	for _, attr := range []struct {
		name  string
		value *moejs.Value
	}{{"stackTraceLimit", &s.limit}, {"prepareStackTrace", &s.prepare}} {
		get := realm.NewNativeFunction(realm.InternGoString("get "+attr.name), 0,
			func(r *moejs.Realm, receiver moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				if receiver.IsNull() || receiver.IsUndefined() {
					return moejs.Undefined(), r.TypeError("not an object")
				}
				return *attr.value, nil
			})
		set := realm.NewNativeFunction(realm.InternGoString("set "+attr.name), 1,
			func(r *moejs.Realm, receiver moejs.Value, args []moejs.Value) (moejs.Value, error) {
				if receiver.IsNull() || receiver.IsUndefined() {
					return moejs.Undefined(), r.TypeError("not an object")
				}
				value := moejs.Arg(args, 0)
				*attr.value = value
				return moejs.Undefined(), nil
			})
		descriptor := engine.AccessorDescriptor(get, set, 0)
		descriptor.SetConfigurable(true)
		if err := s.constructor.DefinePropertyOrThrow(realm, realm.KeyFromGoString(attr.name), descriptor); err != nil {
			return err
		}
	}
	prototype, err := newCallSitePrototype(realm)
	if err != nil {
		return err
	}
	s.callSitePrototype = prototype
	return nil
}

func ignoreStackException(err error) error {
	if _, ok := errors.AsType[*engine.Exception](err); ok {
		return nil
	}
	return err
}

const maxErrorStackFrames = 64

func (s *errorStacks) traceLimit(r *moejs.Realm) (int, error) {
	limit, err := r.ToNumber(s.limit)
	if err != nil || math.IsNaN(limit) || limit < 0 {
		return 0, ignoreStackException(err)
	}
	return int(min(limit, maxErrorStackFrames)), nil
}

func (s *errorStacks) capture(r *moejs.Realm, target moejs.Value, caller, filter *engine.Object, leading ...errorCallSite) (moejs.Value, error) {
	if s.building {
		return moejs.Undefined(), nil
	}
	s.building = true
	defer func() { s.building = false }()

	limit, err := s.traceLimit(r)
	if err != nil {
		return moejs.Undefined(), err
	}
	stack := leading[:min(len(leading), limit)]
	if remaining := limit - len(stack); remaining > 0 {
		frames, err := s.captureFrames(r, remaining, filter != nil)
		if err != nil {
			return moejs.Undefined(), err
		}
		start := 0
		for i, frame := range frames {
			if frame.Fn == filter && filter != nil {
				start = i + 1
				break
			}
			if caller != nil && frame.Fn == caller {
				start = i + 1
				if filter == nil {
					break
				}
			}
		}
		stack = append(stack, s.stackSites(frames[start:], remaining)...)
	}
	return s.render(r, target, stack)
}

func (s *errorStacks) stackSites(frames []engine.StackFrame, limit int) []errorCallSite {
	if limit == 0 {
		return nil
	}
	var stack []errorCallSite
	for _, frame := range frames {
		site := s.stackCallSite(frame)
		if site.native && site.name == internalCallbackFrame {
			if callback, ok := frame.Fn.FunctionData().Data().(*internalCallback); ok && callback.kind == pluginTimer {
				break // Ada enters the guest timer directly from the host.
			}
			continue
		}
		if site.native && site.name == finalizerFrame {
			continue
		}
		switch site.file {
		case "ada:Iterator", "ada:collections", "ada:disposable stacks", "ada:resource scope", "ada:plugin timers":
			continue
		}
		stack = append(stack, site)
		if len(stack) == limit {
			break
		}
	}
	return stack
}

func (s *errorStacks) render(r *moejs.Realm, target moejs.Value, stack []errorCallSite) (moejs.Value, error) {
	if engine.IsCallable(s.prepare) {
		sites := make([]moejs.Value, 0, len(stack))
		for i := range stack {
			site := stack[i]
			object := r.NewObjectWithProto(s.callSitePrototype)
			object.SetInternal(&site)
			sites = append(sites, engine.ObjectValue(object))
		}
		result, err := r.Call(s.prepare, engine.ObjectValue(s.constructor), []moejs.Value{target, engine.ObjectValue(r.NewArray(sites...))})
		if err != nil {
			return moejs.Null(), ignoreStackException(err)
		}
		return result, nil
	}

	var output strings.Builder
	for _, site := range stack {
		if site.sourceOnly {
			fmt.Fprintf(&output, "    at %s:%d:%d\n", site.file, site.line, site.column)
			continue
		}
		name := site.name
		if name == "" {
			name = "<anonymous>"
		}
		if site.native {
			fmt.Fprintf(&output, "    at %s (native)\n", name)
			continue
		}
		file := site.file
		if file == "" {
			file = "<null>"
		}
		if site.line > 0 {
			fmt.Fprintf(&output, "    at %s (%s:%d:%d)\n", name, file, site.line, site.column)
		} else {
			fmt.Fprintf(&output, "    at %s (%s)\n", name, file)
		}
	}
	return moejs.String(output.String()), nil
}

func (s *errorStacks) captureFrames(r *moejs.Realm, limit int, filter bool) ([]engine.StackFrame, error) {
	key := r.KeyFromGoString("stackTraceLimit")
	original, err := s.intrinsic.GetProp(r, key)
	if err != nil {
		return nil, err
	}
	// Leave room for the wrapper frame and internal helpers. A filter may
	// point to an older frame well below the frames that will be returned.
	count := limit + maxErrorStackFrames
	if filter {
		count = math.MaxInt32
	}
	if err := s.intrinsic.SetProp(r, key, engine.IntValue(count)); err != nil {
		return nil, err
	}
	defer s.intrinsic.SetProp(r, key, original)
	return r.NewError(engine.KindError, "").ErrorData().Frames(), nil
}

type errorCallSite struct {
	function     *engine.Object
	name, file   string
	line, column int
	native       bool
	constructor  bool
	sourceOnly   bool
}

func (s *errorCallSite) ReportLive(add func(engine.Value), addBytes func(int)) {
	if s.function != nil {
		add(engine.ObjectValue(s.function))
	}
	addBytes(len(s.name) + len(s.file))
}

func (s *errorStacks) stackCallSite(frame engine.StackFrame) errorCallSite {
	// MoeJS marks calls using [[Construct]] in the low bit of Flags.
	site := errorCallSite{function: frame.Fn, constructor: frame.Flags&1 != 0}
	if frame.Fn != nil {
		if name, ok := frame.Fn.GetOwnProperty(engine.StringKey(engine.AtomName)); ok && name.Value.IsString() {
			site.name = name.Value.String()
		}
	}
	if code := frame.Code(); code != nil {
		if code.Source != nil {
			site.file = code.Source.Name
		}
		if site.name == "" && code.Kind == bytecode.KindScript {
			site.name = "<eval>"
		}
		site.line, site.column = code.Position(frame.PC)
		if code.Kind == bytecode.KindScript && site.file == "<codemode>" {
			site.line, site.column = strings.Count(code.Source.Src, "\n")+1, 1
		} else {
			site.line, site.column = s.callStackPosition(code, frame.PC, site.line, site.column)
		}
	} else {
		site.native = true
	}
	return site
}

type constructorSite struct {
	code weak.Pointer[bytecode.Function]
	pc   uint32
}

type stackPosition struct{ line, column int }

func (s *errorStacks) callStackPosition(code *bytecode.Function, pc uint32, line, column int) (int, int) {
	if code.Source == nil || int(pc) >= len(code.Code) {
		return line, column
	}
	op := bytecode.DecodeOp(code.Code[pc])
	switch op {
	case bytecode.Call, bytecode.CallEval, bytecode.CallSpread, bytecode.ApplyArguments,
		bytecode.New, bytecode.NewSpread, bytecode.SuperCall, bytecode.SuperCallSpread:
		if row, col := compiler.CallPosition(code, pc); row != 0 {
			return row, col
		}
	default:
		return line, column
	}
	if op != bytecode.New && op != bytecode.NewSpread {
		return line, column
	}
	site := constructorSite{code: weak.Make(code), pc: pc}
	if position, ok := s.constructorSites[site]; ok {
		return position.line, position.column
	}
	line, column = constructorOperandPosition(code.Source.Src, line, column)
	if s.constructorSites == nil {
		s.constructorSites = make(map[constructorSite]stackPosition)
	} else if len(s.constructorSites) == 128 {
		clear(s.constructorSites)
	}
	s.constructorSites[site] = stackPosition{line, column}
	return line, column
}

func constructorOperandPosition(source string, line, column int) (int, int) {
	// MoeJS points to "new" in rune columns. Report the operand's byte column.
	if line < 1 || column < 1 {
		return line, column
	}
	row, col, start := 1, 1, 0
	operand := -1
	for pos, r := range source {
		if pos == operand {
			return row, pos - start + 1
		}
		if row == line && col == column {
			tail, ok := strings.CutPrefix(source[pos:], "new")
			if !ok {
				return line, column
			}
			operand = len(source) - len(constructorOperand(tail))
		}
		if r == '\r' && pos+1 < len(source) && source[pos+1] == '\n' {
			continue
		}
		if r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029' {
			row, start, col = row+1, pos+utf8.RuneLen(r), 1
		} else {
			col++
		}
	}
	return line, column
}

func constructorOperand(tail string) string {
	operand := skipJSTrivia(tail)
	for strings.HasPrefix(operand, "(") {
		grouped := skipJSTrivia(operand[1:])
		if strings.HasPrefix(grouped, ")") {
			break
		}
		operand = grouped
	}
	return operand
}

func skipJSTrivia(source string) string {
	for {
		source = strings.TrimLeftFunc(source, unicode.IsSpace)
		switch {
		case strings.HasPrefix(source, "/*"):
			if end := strings.Index(source[2:], "*/"); end >= 0 {
				source = source[end+4:]
				continue
			}
		case strings.HasPrefix(source, "//"):
			if end := strings.IndexAny(source, "\r\n\u2028\u2029"); end >= 0 {
				source = source[end:]
				continue
			}
		}
		return source
	}
}

func newCallSitePrototype(r *moejs.Realm) (*engine.Object, error) {
	prototype := r.NewObject()
	number := func(value int) moejs.Value {
		if value <= 0 {
			return moejs.Null()
		}
		return engine.IntValue(value)
	}
	text := func(value string) moejs.Value {
		if value == "" {
			return moejs.Null()
		}
		return moejs.String(value)
	}
	for _, method := range []struct {
		name string
		get  func(*errorCallSite) moejs.Value
	}{
		{"isNative", func(s *errorCallSite) moejs.Value { return engine.Bool(s.native) }},
		{"isConstructor", func(s *errorCallSite) moejs.Value { return engine.Bool(s.constructor) }},
		{"getFileName", func(s *errorCallSite) moejs.Value { return text(s.file) }},
		{"getFunction", func(s *errorCallSite) moejs.Value {
			if s.function == nil {
				return moejs.Null()
			}
			return engine.ObjectValue(s.function)
		}},
		{"getFunctionName", func(s *errorCallSite) moejs.Value { return text(s.name) }},
		{"getColumnNumber", func(s *errorCallSite) moejs.Value { return number(s.column) }},
		{"getLineNumber", func(s *errorCallSite) moejs.Value { return number(s.line) }},
	} {
		fn := r.NewNativeFunction(r.InternGoString(method.name), 0,
			func(r *moejs.Realm, receiver moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				if receiver.IsObject() {
					if site, ok := receiver.AsObject().Internal().(*errorCallSite); ok {
						return method.get(site), nil
					}
				}
				return moejs.Undefined(), r.TypeError("CallSite object expected")
			})
		if err := defineRuntimeProperty(r, prototype, method.name, engine.ObjectValue(fn)); err != nil {
			return nil, err
		}
	}
	symbol, err := r.Global.GetProp(r, r.KeyFromGoString("Symbol"))
	if err != nil {
		return nil, err
	}
	tag, err := symbol.AsObject().GetProp(r, r.KeyFromGoString("toStringTag"))
	if err != nil {
		return nil, err
	}
	desc := engine.DataDescriptor(moejs.String("CallSite"), 0)
	desc.SetConfigurable(true)
	if err := prototype.DefinePropertyOrThrow(r, engine.SymbolKey(tag.AsSymbol()), desc); err != nil {
		return nil, err
	}
	return prototype, nil
}
