package plane

import (
	"errors"
	"fmt"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/syntax"
)

type guestCompiler struct {
	compiler.Hook
	observePromises bool
}

func init() { engine.SetCompiler(guestCompiler{observePromises: true}) }

type guestScript func(*moejs.Runtime) (moejs.Value, error)

func guestSyntaxError(err error) error {
	if syntaxErr, ok := errors.AsType[*syntax.Error](err); ok {
		return fmt.Errorf("SyntaxError: %s\nat %s:%d:%d", syntaxErr.Message(), syntaxErr.Name, syntaxErr.Line, syntaxErr.Col)
	}
	return err
}

func (c guestCompiler) compileGuestScript(name, source string) (guestScript, error) {
	code, err := c.CompileScript(name, source, nil)
	if err != nil {
		return nil, guestSyntaxError(err)
	}
	// Keep the module loader's ordinary script referrer for the instrumented
	// bytecode template.
	referrer, err := moejs.CompileScript(name, "")
	if err != nil {
		return nil, err
	}
	return func(rt *moejs.Runtime) (moejs.Value, error) {
		run := rt.Function("", 0, func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			if err := r.SetHostDefined(code, referrer); err != nil {
				return moejs.Undefined(), err
			}
			return r.RunScript(code)
		})
		return rt.CallFunction(run, moejs.Undefined())
	}, nil
}

func (c guestCompiler) CompileScript(name, src string, stop func() error) (*bytecode.Function, error) {
	code, err := c.Hook.CompileScript(name, src, stop)
	return c.adaptExceptionHandlers(code), err
}

func (c guestCompiler) CompileEval(_ string, src string, scope *bytecode.EvalScope, stop func() error) (*bytecode.Function, error) {
	code, err := c.Hook.CompileEval("<input>", src, scope, stop)
	if code == nil {
		return nil, err
	}
	frame := *code
	frame.Name = "<eval>"
	return c.adaptExceptionHandlers(&frame), err
}

func (c guestCompiler) CompileFunction(_ string, params, body string, generator, async bool, stop func() error) (*bytecode.Function, error) {
	code, err := c.Hook.CompileFunction("<input>", params, body, generator, async, stop)
	return c.adaptExceptionHandlers(code), err
}
