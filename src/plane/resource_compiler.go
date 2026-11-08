package plane

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/syntax"
	"github.com/evanw/esbuild/pkg/api"
)

var resourceScopeBinding = "$adaResourceScope_" + rand.Text()

//go:embed resource_scope.js
var resourceScopeSource string

var compileResourceScope = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("ada:resource scope", strings.Replace(resourceScopeSource, "$__ada_resource_scope", resourceScopeBinding, 1))
})

func installResourceScope(rt *moejs.Runtime) error {
	script, err := compileResourceScope()
	if err != nil {
		return err
	}
	_, err = rt.RunScript(script)
	return err
}

type resourceCompiler struct {
	compiler.Hook
	observePromises bool
}

func init() { engine.SetCompiler(resourceCompiler{observePromises: true}) }

type guestScript func(*moejs.Runtime) (moejs.Value, error)

func guestSyntaxError(err error) error {
	if syntaxErr, ok := errors.AsType[*syntax.Error](err); ok {
		return fmt.Errorf("SyntaxError: %s\nat %s:%d:%d", syntaxErr.Message(), syntaxErr.Name, syntaxErr.Line, syntaxErr.Col)
	}
	return err
}

func (c resourceCompiler) compileGuestScript(name, source string) (guestScript, error) {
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

func (c resourceCompiler) CompileScript(name, src string, stop func() error) (*bytecode.Function, error) {
	code, err := c.Hook.CompileScript(name, src, stop)
	lowered, ok, lowerErr := lowerResources(name, resourceSource{text: src}, err, stop, false)
	if lowerErr != nil {
		return nil, lowerErr
	}
	if !ok {
		return c.adaptExceptionHandlers(code), err
	}
	code, err = c.Hook.CompileScript(name, lowered.text, stop)
	if err != nil {
		return nil, err
	}
	return c.adaptExceptionHandlers(restoreResourceSource(code, lowered, src)), nil
}

func (c resourceCompiler) CompileEval(_ string, src string, scope *bytecode.EvalScope, stop func() error) (*bytecode.Function, error) {
	const name = "<input>"
	code, err := c.Hook.CompileEval(name, src, scope, stop)
	input := resourceSource{text: src}
	lowered, ok, lowerErr := lowerResources(name, input, err, stop, false)
	if lowerErr != nil {
		return nil, lowerErr
	}
	if !ok {
		if err == nil || scope == nil || !strings.Contains(src, "using") ||
			!strings.Contains(src, "super") && !strings.Contains(src, "new.target") {
			return c.adaptEval(code), err
		}
		// The wrapper supplies the grammar for super and new.target during the
		// transform. The real eval still compiles against the caller's scope.
		wrapped := joinResourceSource(input.insertion("class "+resourceEvalCarrier+" extends Object { constructor() {\n", 0),
			input, input.insertion("\n} }", len(src)))
		lowered, ok, lowerErr = lowerResources(name, wrapped, err, stop, true)
		if lowerErr != nil {
			return nil, lowerErr
		}
		if !ok {
			return code, err
		}
		script, parseErr := syntax.ParseScript(name, lowered.text, syntax.Options{Stop: stop})
		if parseErr != nil {
			return nil, parseErr
		}
		body := resourceEvalBody(script.Body)
		if body == nil {
			return code, err
		}
		lowered = lowered.slice(body.Pos+1, body.End-1)
	}
	code, err = c.Hook.CompileEval(name, lowered.text, scope, stop)
	if err != nil {
		return nil, err
	}
	return c.adaptEval(restoreResourceSource(code, lowered, src)), nil
}

func (c resourceCompiler) adaptEval(code *bytecode.Function) *bytecode.Function {
	if code == nil {
		return nil
	}
	frame := *code
	frame.Name = "<eval>"
	return c.adaptExceptionHandlers(&frame)
}

const resourceEvalCarrier = "$adaEvalCarrier"

func resourceEvalBody(statements []syntax.Stmt) *syntax.BlockStmt {
	if len(statements) != 1 {
		return nil
	}
	cl, ok := statements[0].(*syntax.ClassDecl)
	if !ok || cl.Class.Name == nil || cl.Class.Name.Name != resourceEvalCarrier || len(cl.Class.Members) != 1 {
		return nil
	}
	fn, ok := cl.Class.Members[0].Value.(*syntax.Function)
	if !ok || fn.Kind != syntax.FuncClassConstructor {
		return nil
	}
	return fn.Body
}

func (c resourceCompiler) CompileFunction(_ string, params, body string, generator, async bool, stop func() error) (*bytecode.Function, error) {
	const name = "<input>"
	code, err := c.Hook.CompileFunction(name, params, body, generator, async, stop)
	if err == nil || !strings.Contains(body, "using") {
		return c.adaptExceptionHandlers(code), err
	}
	prefix, suffix := "function", ""
	if async {
		prefix = "async " + prefix
	}
	if generator {
		suffix = "*"
	}
	head := prefix + suffix + " anonymous(" + params + "\n) {\n"
	source := resourceSource{text: head + body + "\n}"}
	lowered, ok, lowerErr := lowerResources(name, source, err, stop, false)
	if lowerErr != nil {
		return nil, lowerErr
	}
	if !ok {
		return nil, err
	}
	script, parseErr := syntax.ParseScript(name, lowered.text, syntax.Options{Stop: stop})
	if parseErr != nil {
		return nil, parseErr
	}
	if len(script.Body) != 1 {
		return nil, err
	}
	fn, valid := script.Body[0].(*syntax.FuncDecl)
	if !valid || fn.Func.Body == nil {
		return nil, err
	}
	loweredBody := lowered.slice(fn.Func.Body.Pos+1, fn.Func.Body.End-1)
	code, err = c.Hook.CompileFunction(name, params, loweredBody.text, generator, async, stop)
	if err != nil {
		return nil, err
	}
	generated := joinResourceSource(source.slice(0, len(head)), loweredBody, source.slice(len(head)+len(body), len(source.text)))
	return c.adaptExceptionHandlers(restoreResourceSource(code, generated, source.text)), nil
}

type resourceBlock struct {
	statement          *syntax.TryStmt
	stack, err, failed *syntax.Ident
	entries            []*syntax.CallExpr
	async              bool
}

// Esbuild identifies resource declarations and their lexical exits. The
// generated try/catch/finally regions are kept, with a disposer that awaits
// each async resource directly and follows Oi's suppression rules.
func lowerResources(name string, src resourceSource, compileErr error, stop func() error, evalCarrier bool) (resourceSource, bool, error) {
	if compileErr == nil || !strings.Contains(src.text, "using") {
		return resourceSource{}, false, nil
	}
	if stop != nil {
		if err := stop(); err != nil {
			return resourceSource{}, false, err
		}
	}
	result := transformResources(name, src.text, true)
	if stop != nil {
		if err := stop(); err != nil {
			return resourceSource{}, false, err
		}
	}
	if len(result.Errors) != 0 {
		return resourceSource{}, false, resourceSyntaxError(name, src.text, result.Errors[0])
	}
	generated := mapTransformedResource(src, result)
	source := generated.text
	script, err := syntax.ParseScript(name, source, syntax.Options{Stop: stop})
	if err != nil && resourceForPattern.MatchString(source) {
		normalized, ok := normalizeResourceForLoops(name, src, stop)
		if ok {
			result = transformResources(name, normalized.text, true)
			if len(result.Errors) == 0 {
				generated = mapTransformedResource(normalized, result)
				source = generated.text
				script, err = syntax.ParseScript(name, source, syntax.Options{Stop: stop})
			}
		}
	}
	if err != nil {
		var interrupted *moejs.InterruptedError
		if errors.As(err, &interrupted) {
			return resourceSource{}, false, err
		}
		return resourceSource{}, false, nil
	}
	remove, add, dispose, ok := resourceHelpers(script.Body)
	if !ok {
		return resourceSource{}, false, nil
	}

	edits := []sourceEdit{remove}
	declarations := make(map[*syntax.Binding]*syntax.VarDecl)
	blocks := make(map[*syntax.Binding]*resourceBlock)
	var loops []*syntax.ForInOfStmt
	var entries []*syntax.CallExpr
	syntax.Inspect(script, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.VarDecl:
			if len(node.Decls) == 1 {
				if id, ok := node.Decls[0].Target.(*syntax.Ident); ok {
					declarations[id.Binding] = node
				}
			}
		case *syntax.ForInOfStmt:
			if node.Of {
				loops = append(loops, node)
			}
		case *syntax.TryStmt:
			if block := resourceCleanup(node, dispose); block != nil {
				blocks[block.stack.Binding] = block
			}
		case *syntax.CallExpr:
			id, ok := node.Callee.(*syntax.Ident)
			if ok && id.Binding == add && len(node.Args) >= 2 && len(node.Args) <= 3 {
				entries = append(entries, node)
			}
		}
		return true
	})
	if len(blocks) == 0 || len(entries) == 0 {
		return resourceSource{}, false, nil
	}
	restricted := script.Body
	if evalCarrier {
		first := len(script.Body)
		for i, stmt := range script.Body {
			start, _ := stmt.Range()
			if start >= remove.end {
				first = i
				break
			}
		}
		body := resourceEvalBody(script.Body[first:])
		if body == nil {
			return resourceSource{}, false, nil
		}
		restricted = body.Body
	}
	for _, stmt := range restricted {
		for _, block := range blocks {
			if stmt == block.statement {
				return resourceSource{}, false, &syntax.Error{
					Name: name, Line: 1, Col: 1,
					Msg: "SyntaxError: using declaration is not allowed at the top level of a script",
				}
			}
		}
	}
	for _, entry := range entries {
		id, ok := entry.Args[0].(*syntax.Ident)
		if !ok || blocks[id.Binding] == nil {
			return resourceSource{}, false, nil
		}
		blocks[id.Binding].entries = append(blocks[id.Binding].entries, entry)
	}
	for binding, block := range blocks {
		decl := declarations[binding]
		param, ok := block.statement.Param.(*syntax.Ident)
		if decl == nil || !ok || len(block.entries) == 0 || block.statement.Handler == nil {
			return resourceSource{}, false, nil
		}
		var slots []string
		for index, entry := range block.entries {
			pos, end := entry.Callee.Range()
			edits = append(edits, replaceSource(pos, end, resourceScopeBinding+".register"))
			pos, _ = entry.Args[1].Range()
			edits = append(edits, replaceSource(pos, pos, fmt.Sprintf("%d, ", index)))
			if len(entry.Args) == 3 {
				slots = append(slots, "[true]")
				_, from := entry.Args[1].Range()
				_, to := entry.Args[2].Range()
				edits = append(edits, replaceSource(from, to, ""))
			} else {
				slots = append(slots, "[false]")
			}
		}
		edits = append(edits, replaceSource(decl.Pos, decl.End, fmt.Sprintf("let %s = [%s], %s, %s = false;",
			block.stack.Name, strings.Join(slots, ", "), block.err.Name, block.failed.Name)))
		handler := block.statement.Handler
		edits = append(edits, replaceSource(handler.Pos+1, handler.End-1,
			fmt.Sprintf(" %s = %s; %s = true; ", block.err.Name, param.Name, block.failed.Name)))
		finalizer := block.statement.Finalizer
		edits = append(edits, replaceSource(finalizer.Pos+1, finalizer.End-1, resourceFinally(block)))
	}
	for _, loop := range loops {
		decl, ok := loop.Left.(*syntax.VarDecl)
		body, braced := loop.Body.(*syntax.BlockStmt)
		if !ok || !braced || len(decl.Decls) != 1 || len(body.Body) != 2 || decl.Kind != syntax.DeclVar {
			continue
		}
		loopVar, ok := decl.Decls[0].Target.(*syntax.Ident)
		if !ok {
			continue
		}
		for _, block := range blocks {
			if block.statement == body.Body[1] && len(block.entries) == 1 {
				if arg, ok := block.entries[0].Args[1].(*syntax.Ident); ok && arg.Binding == loopVar.Binding {
					edits = append(edits, replaceSource(decl.Pos, decl.Pos+len("var"), "let"))
				}
				break
			}
		}
	}
	lowered, ok := applyResourceEdits(generated, edits)
	return lowered, ok, nil
}

func transformResources(name, source string, lower bool) api.TransformResult {
	return api.Transform(source, api.TransformOptions{
		Sourcefile: name,
		Loader:     api.LoaderJS,
		Target:     api.ESNext,
		Charset:    api.CharsetUTF8,
		Supported:  map[string]bool{"using": !lower},
		LogLevel:   api.LogLevelSilent,
		Sourcemap:  api.SourceMapExternal,
	})
}

func resourceSyntaxError(name, source string, issue api.Message) error {
	location := issue.Location
	if location == nil || issue.Text != `"using" declarations are not allowed here` {
		return nil
	}
	lineStart := 0
	for range location.Line - 1 {
		next := strings.IndexByte(source[lineStart:], '\n')
		if next < 0 {
			return nil
		}
		lineStart += next + 1
	}
	offset := lineStart + location.Column
	if !strings.HasPrefix(source[offset:], "using") {
		return nil
	}
	masked := source[:offset] + "const" + source[offset+len("using"):]
	script, err := syntax.ParseScript(name, masked, syntax.Options{})
	if err != nil {
		return nil
	}
	var inLoop bool
	syntax.Inspect(script, func(node syntax.Node) bool {
		if loop, ok := node.(*syntax.ForInOfStmt); ok && !loop.Of {
			if decl, ok := loop.Left.(*syntax.VarDecl); ok && decl.Pos == offset {
				inLoop = true
			}
		}
		return !inLoop
	})
	if !inLoop {
		return nil
	}
	return &syntax.Error{Name: name, Pos: offset, Line: location.Line, Col: location.Column + 1,
		Msg: "SyntaxError: using declaration not allowed in for-in"}
}

func resourceHelpers(body []syntax.Stmt) (sourceEdit, *syntax.Binding, *syntax.Binding, bool) {
	for len(body) != 0 {
		directive, ok := body[0].(*syntax.ExprStmt)
		if !ok {
			break
		}
		if _, ok := directive.X.(*syntax.StringLit); !ok {
			break
		}
		body = body[1:]
	}
	prefix := [...]string{"__knownSymbol", "__typeError", "__using", "__callDispose"}
	if len(body) < len(prefix) {
		return sourceEdit{}, nil, nil, false
	}
	var ids [len(prefix)]*syntax.Ident
	for index, name := range prefix {
		decl, ok := body[index].(*syntax.VarDecl)
		if !ok || len(decl.Decls) != 1 {
			return sourceEdit{}, nil, nil, false
		}
		id, ok := decl.Decls[0].Target.(*syntax.Ident)
		if !ok || !strings.HasPrefix(id.Name, name) || id.Binding == nil {
			return sourceEdit{}, nil, nil, false
		}
		ids[index] = id
	}
	start, _ := body[0].Range()
	_, end := body[len(prefix)-1].Range()
	return replaceSource(start, end, ""), ids[2].Binding, ids[3].Binding, true
}

func resourceCleanup(stmt *syntax.TryStmt, dispose *syntax.Binding) *resourceBlock {
	if stmt.Finalizer == nil || len(stmt.Finalizer.Body) == 0 || len(stmt.Finalizer.Body) > 2 {
		return nil
	}
	var call *syntax.CallExpr
	switch head := stmt.Finalizer.Body[0].(type) {
	case *syntax.ExprStmt:
		call, _ = head.X.(*syntax.CallExpr)
	case *syntax.VarDecl:
		if len(head.Decls) == 1 {
			call, _ = head.Decls[0].Init.(*syntax.CallExpr)
		}
	}
	if call == nil || len(call.Args) != 3 {
		return nil
	}
	id, ok := call.Callee.(*syntax.Ident)
	stack, stackOK := call.Args[0].(*syntax.Ident)
	err, errOK := call.Args[1].(*syntax.Ident)
	failed, failedOK := call.Args[2].(*syntax.Ident)
	if !ok || id.Binding != dispose || !stackOK || !errOK || !failedOK {
		return nil
	}
	return &resourceBlock{stmt, stack, err, failed, nil, len(stmt.Finalizer.Body) == 2}
}

func resourceFinally(block *resourceBlock) string {
	var output strings.Builder
	fmt.Fprintf(&output, "\nfor (let i = %s.length - 1; i >= 0; --i) {\n  try {\n", block.stack.Name)
	fmt.Fprintf(&output, "    const entry = %s[i];\n    const result = %s.disposeOne(entry);\n",
		block.stack.Name, resourceScopeBinding)
	if block.async {
		// Oi awaits every disposer in a scope with await using, including
		// synchronous siblings and declarations that did not initialize.
		output.WriteString("    await result;\n")
	}
	fmt.Fprintf(&output, "  } catch (caught) {\n    %s = %s ? %s.suppress(caught, %s) : caught;\n    %s = true;\n  }\n}\nif (%s) throw %s;\n",
		block.err.Name, block.failed.Name, resourceScopeBinding, block.err.Name, block.failed.Name, block.failed.Name, block.err.Name)
	return output.String()
}
