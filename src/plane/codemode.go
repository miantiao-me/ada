package plane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	"github.com/miantiao-me/ada/src/wire"
)

const codemodePrelude = `(function (sync, call) {
  "use strict";
  const fmt = (a) => a.map((x) => {
    if (typeof x === "string") return x;
    try { return JSON.stringify(x, null, 2); } catch { return String(x); }
  }).join(" ");
  const log = (...a) => sync("log", fmt(a));
  globalThis.console = Object.freeze({ log, info: log, warn: log, error: log, debug: log });
  globalThis.print = log;
  const invoke = async (name, input) => {
    const r = await call("tool.call", JSON.stringify({ name: String(name), input: input ?? {} }));
    if (r.is_error) { const e = new Error(r.content); e.toolResult = r; throw e; }
    return r.content;
  };
  // tools.read({path}), tools.bash({command}), tools["mcp__srv__x"]({...}), tools.call(name, input)
  globalThis.tools = new Proxy(Object.create(null), {
    get: (_, name) => name === "call" ? invoke : (typeof name === "string" && name !== "then" ? (input) => invoke(name, input) : undefined),
  });
})(__host_sync, __host_call);
delete globalThis.__host_sync; delete globalThis.__host_call;
delete globalThis.setTimeout; delete globalThis.clearTimeout;
delete globalThis.setInterval; delete globalThis.clearInterval;
(() => {
  const then = Function.prototype.call.bind(Promise.prototype.then);
  const stringify = JSON.stringify;
  return (promise, resolve, reject) => then(promise, (value) => {
    let text;
    try { text = stringify(value); } catch (error) {
      resolve(undefined, error);
      return;
    }
    resolve(text);
  }, reject);
})()
`

type CodeResult struct {
	value         string
	logs          string
	toolCalls     int
	peakHeapBytes int64
}

func (result CodeResult) Format(err error) string {
	var b strings.Builder
	b.WriteString(result.logs)
	switch {
	case err != nil:
		if len(result.logs) != 0 {
			b.WriteByte('\n')
		}
		b.WriteString("error: " + err.Error())
	case result.value != "":
		if len(result.logs) != 0 {
			b.WriteByte('\n')
		}
		b.WriteString("→ " + result.value)
	case len(result.logs) == 0:
		b.WriteString("(no output: use console.log or return a value)")
	}
	calls := "tool calls"
	if result.toolCalls == 1 {
		calls = "tool call"
	}
	fmt.Fprintf(&b, "\n[codemode: %d %s, peak heap ~%d KiB]", result.toolCalls, calls, result.peakHeapBytes/1024)
	return b.String()
}

type codeRun struct {
	CodeResult
	log       strings.Builder
	evaluated bool
	settled   bool
	err       error
	notice    func(string)
}

func (run *codeRun) writeLog(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	// Oi checks the byte limit before appending a complete log entry.
	if run.log.Len() < 30_000 {
		run.log.WriteString(jsOutputText(moejs.Arg(args, 1)))
		run.log.WriteByte('\n')
	}
	return moejs.Undefined(), nil
}

func (v *Isolate) observeCodeHeap() {
	stats := v.rt.Stats()
	v.code.peakHeapBytes = max(v.code.peakHeapBytes, stats.LiveBytes+stats.RequestAllocatedBytes)
}

func (v *Isolate) Code(ctx context.Context, code string, timeout time.Duration, handler Handler) (CodeResult, error) {
	return v.CodeWithNotice(ctx, code, timeout, handler, nil)
}

// CodeWithNotice streams job diagnostics alongside a Codemode call.
func (v *Isolate) CodeWithNotice(ctx context.Context, code string, timeout time.Duration, handler Handler, notice func(string)) (CodeResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if ctx.Err() != nil {
		return CodeResult{}, errors.New("cancelled")
	}
	v.code = &codeRun{notice: notice}
	defer func() { v.code = nil }()
	if err := v.bindHostFunction("__host_call", 2, v.hostCall); err != nil {
		return v.code.CodeResult, err
	}
	if err := v.bindHostFunction("__host_sync", 2, v.code.writeLog); err != nil {
		return v.code.CodeResult, err
	}
	prelude, err := moejs.CompileScript("<prelude>", codemodePrelude)
	if err != nil {
		return v.code.CodeResult, err
	}
	settle, err := v.rt.RunScript(prelude)
	v.observeCodeHeap()
	if err != nil {
		return v.code.CodeResult, err
	}
	script, err := (resourceCompiler{}).compileGuestScript("<codemode>", "(async () => {\n"+code+"\n})()")
	if err != nil {
		return v.code.CodeResult, err
	}
	resolve, err := v.rt.FromGo(moejs.NativeFunc(v.resolveCode))
	if err != nil {
		return v.code.CodeResult, err
	}
	reject, err := v.rt.FromGo(moejs.NativeFunc(v.rejectCode))
	if err != nil {
		return v.code.CodeResult, err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v.context, v.handle = runCtx, handler
	interrupted := make(chan struct{})
	stop := context.AfterFunc(runCtx, func() {
		v.loop.Interrupt(runCtx.Err())
		close(interrupted)
	})
	done := v.loop.Hold()
	err = v.loop.Run(func(rt *moejs.Runtime) error {
		defer v.observeCodeHeap()
		realm := rt.Realm()
		realm.HoldJobs()
		result, err := script(rt)
		if err == nil {
			v.code.evaluated = true
			_, err = rt.CallFunction(settle, moejs.Undefined(), result, resolve, reject)
		}
		return v.releaseJobs(realm, v.adaptThrown(realm, err))
	})
	for {
		thrown, internal := errors.AsType[*internalThrow](err)
		if !internal {
			break
		}
		if !v.code.evaluated {
			err = v.finishGuestThrow(v.rt.Realm(), err)
			break
		}
		v.reportInternalJob(v.rt.Realm(), thrown)
		if v.code.settled || runCtx.Err() != nil {
			err = runCtx.Err()
			break
		}
		err = v.loop.Run(nil)
	}
	done(nil)
	if !stop() {
		<-interrupted
	}
	v.rt.ClearInterrupt()
	v.context, v.handle = nil, nil
	v.code.logs = v.code.log.String()
	v.observeCodeHeap()
	if v.code.settled || v.code.err != nil {
		err = v.code.err
	}
	switch {
	case err == nil && !v.code.settled:
		err = errors.New("JavaScript call did not settle")
	case errors.Is(err, moejs.ErrMemoryLimit):
		message := "InternalError: out of memory"
		if limit, ok := errors.AsType[*moejs.MemoryLimitError](err); ok {
			v.code.peakHeapBytes = max(v.code.peakHeapBytes, limit.Live+limit.Allocated)
			if stack := strings.TrimSpace(limit.Stack); stack != "" {
				message += "\n" + stack
			}
		}
		err = errors.New(message)
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		err = errors.New("cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		if v.code.evaluated {
			err = fmt.Errorf("timed out after %d ms (wall clock, including awaited tool calls)", timeout.Milliseconds())
		} else {
			err = errors.New("interrupted: deadline exceeded")
		}
	}
	return v.code.CodeResult, err
}

func (v *Isolate) resolveCode(realm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	if result := moejs.Arg(args, 0); result.IsString() {
		v.code.value = jsOutputText(result)
	} else if err := moejs.Arg(args, 1); !err.IsUndefined() {
		v.code.value = wire.JSON(wire.Object{"error": v.javascriptErrorText(realm, err)})
	}
	v.code.settled = true
	v.observeCodeHeap()
	v.loop.StopNoWait()
	return moejs.Undefined(), nil
}

func (v *Isolate) rejectCode(realm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	v.code.err = errors.New(v.javascriptErrorText(realm, moejs.Arg(args, 0)))
	v.code.settled = true
	v.observeCodeHeap()
	v.loop.StopNoWait()
	return moejs.Undefined(), nil
}

func (v *Isolate) javascriptErrorText(realm *moejs.Realm, value moejs.Value) string {
	_ = v.stacks.adaptImplicit(realm, value)
	text, err := realm.ToString(value)
	if err != nil {
		return "InternalError: out of memory"
	}
	message := text.GoString()
	if message == "InternalError: interrupted" {
		if v.context != nil && errors.Is(v.context.Err(), context.Canceled) {
			return "cancelled"
		}
		return "interrupted: deadline exceeded"
	}
	if !value.IsObject() {
		return message
	}
	object := value.AsObject()
	trace, err := object.GetProp(realm, v.stacks.stackKey)
	if err != nil || !trace.IsString() {
		return message
	}
	stack := trace.String()
	// The VM's own error accessor still includes the V8-style message header.
	if desc, own := object.GetOwnProperty(v.stacks.stackKey); own && desc.Get == v.stacks.get {
		stack = strings.TrimPrefix(stack, message)
	}
	stack = strings.Trim(stack, " \t\r\n")
	if stack == "" {
		return message
	}
	return message + "\n" + stack
}

func (v *Isolate) javascriptErrorLine(realm *moejs.Realm, value moejs.Value) string {
	line, _, _ := strings.Cut(v.javascriptErrorText(realm, value), "\n")
	end := min(len(line), 300)
	for end > 0 && end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end]
}
