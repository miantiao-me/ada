package plane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/miantiao-me/ada/plugins"
)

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
}

func (run *codeRun) writeLog(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	// Ada checks the byte limit before appending a complete log entry.
	if run.log.Len() < 30_000 {
		run.log.WriteString(moejs.Arg(args, 1).String())
		run.log.WriteByte('\n')
	}
	return moejs.Undefined(), nil
}

func (v *Isolate) observeCodeHeap() {
	stats := v.rt.Stats()
	v.code.peakHeapBytes = max(v.code.peakHeapBytes, stats.LiveBytes+stats.RequestAllocatedBytes)
}

func (v *Isolate) Code(ctx context.Context, code string, timeout time.Duration, handler Handler) (CodeResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if ctx.Err() != nil {
		return CodeResult{}, errors.New("cancelled")
	}
	v.code = &codeRun{}
	defer func() { v.code = nil }()
	prelude, err := plugins.CodemodePrelude()
	if err != nil {
		return v.code.CodeResult, err
	}
	init, err := v.rt.RunScript(prelude)
	if err != nil {
		return v.code.CodeResult, err
	}
	then, err := v.rt.CallFunction(init, moejs.Undefined(), v.rt.Function("log", 2, v.code.writeLog), v.rt.Function("call", 2, v.hostCall))
	v.observeCodeHeap()
	if err != nil {
		return v.code.CodeResult, err
	}
	script, err := moejs.CompileScript("<codemode>", "(async () => {\n"+code+"\n})()")
	if err != nil {
		return v.code.CodeResult, err
	}
	resolve, reject := v.codeCallback(false), v.codeCallback(true)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v.context, v.handle = runCtx, handler
	stop := v.interruptOnCancel(runCtx)
	done := v.loop.Hold()
	err = v.loop.Run(func(rt *moejs.Runtime) error {
		defer v.observeCodeHeap()
		realm := rt.Realm()
		realm.HoldJobs()
		result, err := rt.RunScript(script)
		if err == nil {
			v.code.evaluated = true
			_, err = rt.CallFunction(then, result, resolve, reject)
		}
		return realm.ReleaseJobs(err)
	})
	done(nil)
	stop()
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

func (v *Isolate) codeCallback(rejected bool) moejs.Value {
	return v.rt.Function("", 1, func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		value := moejs.Arg(args, 0)
		if rejected {
			v.code.err = scriptError(r, value)
		} else {
			out, err := v.stringifyValue(value)
			v.code.value, v.code.err = string(out), err
		}
		v.code.settled = true
		v.observeCodeHeap()
		v.loop.StopNoWait()
		return moejs.Undefined(), nil
	})
}
