package plane

import (
	_ "embed"
	"sync"

	"github.com/MoeForge/moejs"
)

//go:embed disposable_stack.js
var disposableStackSource string

var compileDisposableStacks = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("ada:disposable stacks", disposableStackSource)
})

func installDisposableStacks(rt *moejs.Runtime) error {
	script, err := compileDisposableStacks()
	if err != nil {
		return err
	}
	return installBuiltinScript(rt, script)
}
