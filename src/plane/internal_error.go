package plane

import (
	"errors"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/engine"
)

// Keep the flag on the instance even if JavaScript replaces its prototype.
// A private WeakSet keeps it out of reflection and does not retain the error.
type internalErrorBrand struct {
	set, add, has moejs.Value
}

func newInternalErrorBrand(r *moejs.Realm) (internalErrorBrand, error) {
	constructor, err := r.Global.GetProp(r, r.KeyFromGoString("WeakSet"))
	if err != nil {
		return internalErrorBrand{}, err
	}
	set, err := r.Construct(constructor, nil, constructor.AsObject())
	if err != nil {
		return internalErrorBrand{}, err
	}
	add, err := set.AsObject().GetProp(r, r.KeyFromGoString("add"))
	if err != nil {
		return internalErrorBrand{}, err
	}
	has, err := set.AsObject().GetProp(r, r.KeyFromGoString("has"))
	return internalErrorBrand{set: set, add: add, has: has}, err
}

func (b internalErrorBrand) mark(r *moejs.Realm, value moejs.Value) error {
	_, err := r.Call(b.add, b.set, []moejs.Value{value})
	return err
}

func (b internalErrorBrand) contains(r *moejs.Realm, value moejs.Value) (bool, error) {
	if !value.IsObject() || value.AsObject().ErrorData() == nil {
		return false, nil
	}
	found, err := r.Call(b.has, b.set, []moejs.Value{value})
	return err == nil && found.AsBool(), err
}

type internalThrow struct {
	value moejs.Value
}

func (e *internalThrow) Error() string {
	return (&engine.Exception{Value: e.value}).Error()
}

func (v *Isolate) dispatchException(r *moejs.Realm, value moejs.Value) (moejs.Value, error) {
	s := v.stacks
	found, err := s.internal.contains(r, value)
	if err != nil {
		return moejs.Undefined(), err
	}
	if found {
		return v.routeInternalThrow(r, value)
	}
	return moejs.Undefined(), s.adaptImplicit(r, value)
}

func (v *Isolate) routeInternalThrow(r *moejs.Realm, value moejs.Value) (moejs.Value, error) {
	frames, err := v.stacks.captureFrames(r, 0, true)
	if err != nil {
		return moejs.Undefined(), err
	}
	thrown := &internalThrow{value: value}
	interrupt := &moejs.InterruptedError{Value: thrown}
	var oldest engine.StackFrame
	guest, async := 0, 0
	for _, frame := range frames {
		if frame.Fn == v.stacks.promiseConstructor {
			// The Promise constructor turns its executor's abrupt return
			// into a rejection. The bytecode bypasses guest handlers on
			// the way to that native boundary.
			return moejs.Bool(true), nil
		}
		if code := frame.Code(); code != nil {
			if code.Async && code.Generator {
				// Async generators reject the current iterator request
				// themselves when their body exits with an exception.
				return moejs.Bool(true), nil
			}
			oldest = frame
			guest++
			if code.Async {
				async++
			}
		}
	}
	jobs := v.code != nil && v.code.evaluated || v.plugin != nil && !v.plugin.invoking
	if code := oldest.Code(); jobs && v.internalCallbacks == 0 && code != nil && !code.Generator &&
		(async == 1 && code.Async || async == 0 && v.drainingJobs &&
			code.Kind != bytecode.KindScript && code.Kind != bytecode.KindModule) {
		if guest > 1 {
			return moejs.Bool(true), nil
		}
		if canLeavePending(code, int(oldest.PC)) {
			// An async resumption adopts a thenable that never settles.
			// A synchronous thenable job returns without calling its
			// resolvers. Neither aborts the rest of the queue.
			v.reportInternalJob(r, thrown)
			return v.internalPending, nil
		}
	}
	return moejs.Undefined(), interrupt
}

func canLeavePending(code *bytecode.Function, pc int) bool {
	next := pc + 1
	if next >= len(code.Code) {
		return false
	}
	if word := code.Code[next]; bytecode.Op(word) == bytecode.JmpT {
		next += 1 + int(int16(word>>16))
	}
	return bytecode.Op(code.Code[next]) == bytecode.JmpTypeofIs
}

func (v *Isolate) releaseJobs(r *moejs.Realm, err error) error {
	v.drainingJobs = true
	defer func() { v.drainingJobs = false }()
	if err == nil {
		err = v.queueFinalizers(r)
	}
	return r.ReleaseJobs(err)
}

type guestError struct {
	message string
	cause   error
}

func (e *guestError) Error() string { return e.message }
func (e *guestError) Unwrap() error { return e.cause }

func (v *Isolate) finishGuestThrow(r *moejs.Realm, err error) error {
	if thrown, ok := errors.AsType[*internalThrow](err); ok {
		return errors.New(v.javascriptErrorText(r, thrown.value))
	}
	if exception, ok := errors.AsType[*engine.Exception](err); ok {
		return &guestError{message: v.javascriptErrorText(r, exception.Value), cause: exception.Unwrap()}
	}
	return err
}

func (v *Isolate) reportInternalJob(r *moejs.Realm, thrown *internalThrow) {
	v.reportJobMessage(v.javascriptErrorLine(r, thrown.value))
}

func (v *Isolate) reportJobMessage(line string) {
	message := "unhandled error in job: " + line
	if v.code != nil && v.code.notice != nil {
		v.code.notice("codemode: " + message)
	} else if v.plugin != nil && v.plugin.log != nil {
		v.plugin.log(message)
	} else if v.plugin != nil && v.plugin.report != nil {
		v.plugin.report(errors.New(message))
	}
}
