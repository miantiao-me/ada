// Package plugins embeds the official JavaScript modules in the Ada binary.
package plugins

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

//go:embed extensions.js protocol.js tools/*.js tools/*.json providers/*.js providers/*.json profiles.json prompts/*.md
var files embed.FS

var (
	TitlePrompt   = strings.TrimSpace(embedded("prompts/title.md"))
	CompactPrompt = strings.TrimSpace(embedded("prompts/compact.md"))
)

var CodemodePrelude = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("<prelude>", embedded("tools/codemode-runtime.js"))
})

// A program shares compiled bytecode only. Each invocation or stream owns its realm.
type program struct {
	external bool
	script   *moejs.Script
}

func embedded(path string) string {
	data, err := files.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func Load(path string, target any) {
	if err := json.Unmarshal([]byte(embedded(path)), target); err != nil {
		panic(err)
	}
}

func compile(name, source string) (program, error) {
	script, err := moejs.CompileScript(name, "(function(){'use strict';\n"+source+"\n})()")
	return program{script: script}, err
}

type Instance struct {
	external bool
	rt       *moejs.Runtime
	fn       moejs.Value
}

func (p program) New() (*Instance, error) {
	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 256 << 20, DisableDynamicCode: true})
	if p.external {
		timer := time.AfterFunc(2*time.Second, func() { rt.Interrupt(context.DeadlineExceeded) })
		defer timer.Stop()
	}
	fn, err := rt.RunScript(p.script)
	if err != nil {
		return nil, err
	}
	return &Instance{p.external, rt, fn}, nil
}

// Call transfers JSON, never Go objects or ambient filesystem/network access.
func (i *Instance) Call(op, raw string) (string, error) {
	if i.external {
		timer := time.AfterFunc(2*time.Second, func() { i.rt.Interrupt(context.DeadlineExceeded) })
		defer timer.Stop()
	}
	out, err := i.rt.CallFunction(i.fn, moejs.Undefined(), moejs.String(op), moejs.String(raw))
	if err != nil {
		return "", fmt.Errorf("plugin %s: %w", op, err)
	}
	if !out.IsString() {
		return "", fmt.Errorf("plugin %s did not return JSON", op)
	}
	return out.String(), nil
}

// Run bounds synchronous guest work. No instance can be executing on two goroutines.
func (i *Instance) Run(ctx context.Context, op, raw string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { i.rt.Interrupt(ctx.Err()) })
	defer stop()
	return i.Call(op, raw)
}

// Stateless modules can reuse a realm between calls. Never hold it while doing I/O.
type Module struct {
	mu      sync.Mutex
	program program
	vm      *Instance
}

// ToolModules returns the official groups in prompt order, with isolated state.
func ToolModules(yield func(string, *Module) bool) {
	var groups []string
	Load("tools/manifest.json", &groups)
	bridge := embedded("tools/catalog.js")
	for _, group := range groups {
		path := "tools/" + group + ".js"
		p, err := compile(path, bridge+"\n"+embedded(path)+"\nreturn invoke;")
		if err != nil {
			panic(err)
		}
		if !yield(group, &Module{program: p}) {
			return
		}
	}
}

func (m *Module) Call(op, raw string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.vm == nil {
		vm, err := m.program.New()
		if err != nil {
			return "", err
		}
		m.vm = vm
	}
	out, err := m.vm.Call(op, raw)
	if err != nil {
		m.vm = nil
	} else {
		// Keep compiled code between calls without retaining the previous request.
		m.vm.rt.ReleaseCallData()
	}
	return out, err
}
