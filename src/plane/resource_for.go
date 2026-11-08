package plane

import (
	"regexp"
	"sort"
	"strings"

	"github.com/MoeForge/moejs/syntax"
)

var resourceForPattern = regexp.MustCompile(`\bfor \((?:await )?using[ \t]`)
var resourceDeclPattern = regexp.MustCompile(`(?m)(?:^[ \t]*|\bfor (?:await )?\()(?:await )?using[ \t]+`)

// Esbuild leaves resource declarations in classic for initializers intact.
// Move the declaration to the enclosing loop scope before lowering, keeping
// any continue label on the loop itself.
func normalizeResourceForLoops(name string, input resourceSource, stop func() error) (resourceSource, bool) {
	printed := transformResources(name, input.text, false)
	if len(printed.Errors) != 0 {
		return resourceSource{}, false
	}
	generated := mapTransformedResource(input, printed)
	source := generated.text
	masked := []byte(source)
	declarations := make(map[int]bool)
	for _, match := range resourceDeclPattern.FindAllStringIndex(source, -1) {
		text := source[match[0]:match[1]]
		token := strings.LastIndex(text, "using")
		start, end := match[0]+token, match[0]+token+len("using")
		if strings.HasSuffix(text[:token], "await ") {
			start -= len("await ")
		}
		declarations[start] = true
		copy(masked[start:end], "const"+strings.Repeat(" ", end-start-len("const")))
	}
	script, err := syntax.ParseScript(name, string(masked), syntax.Options{Stop: stop})
	if err != nil {
		return resourceSource{}, false
	}

	type loopScope struct{ start, end, declStart, declEnd int }
	var loops []loopScope
	labels := make(map[*syntax.ForStmt]int)
	syntax.Inspect(script, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.LabeledStmt:
			next := node.Body
			for {
				label, ok := next.(*syntax.LabeledStmt)
				if !ok {
					break
				}
				next = label.Body
			}
			if loop, ok := next.(*syntax.ForStmt); ok {
				if _, exists := labels[loop]; !exists {
					labels[loop] = node.Pos
				}
			}
		case *syntax.ForStmt:
			if decl, ok := node.Init.(*syntax.VarDecl); ok && declarations[decl.Pos] {
				start := node.Pos
				if label, ok := labels[node]; ok {
					start = label
				}
				loops = append(loops, loopScope{start, node.End, decl.Pos, decl.End})
			}
		}
		return true
	})
	if len(loops) == 0 {
		return resourceSource{}, false
	}
	sort.Slice(loops, func(i, j int) bool {
		return loops[i].end-loops[i].start < loops[j].end-loops[j].start
	})
	var edits []sourceEdit
	for _, loop := range loops {
		var inside, outside []sourceEdit
		for _, edit := range edits {
			if edit.start >= loop.declStart && edit.end <= loop.declEnd {
				inside = append(inside, sourceEdit{edit.start - loop.declStart, edit.end - loop.declStart, edit.value})
			} else {
				outside = append(outside, edit)
			}
		}
		decl, ok := applyResourceEdits(generated.slice(loop.declStart, loop.declEnd), inside)
		if !ok {
			return resourceSource{}, false
		}
		edits = append(outside,
			sourceEdit{loop.start, loop.start, joinResourceSource(generated.insertion("{\n", loop.declStart), decl, generated.insertion(";\n", loop.declEnd))},
			replaceSource(loop.declStart, loop.declEnd, ""),
			replaceSource(loop.end, loop.end, "\n}"),
		)
	}
	return applyResourceEdits(generated, edits)
}
