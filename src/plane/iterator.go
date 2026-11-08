package plane

import (
	_ "embed"
	"sync"

	"github.com/MoeForge/moejs"
)

//go:embed iterator.js
var iteratorSource string

var compileIterator = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("ada:Iterator", iteratorSource)
})

func installIterator(rt *moejs.Runtime) error {
	script, err := compileIterator()
	if err != nil {
		return err
	}
	return installBuiltinScript(rt, script)
}
