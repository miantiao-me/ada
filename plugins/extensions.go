package plugins

import (
	"context"
	"strconv"
)

type Extension struct {
	file, source string
	code         program
}

func CompileExtension(file, source string) (*Extension, error) {
	prefix := embedded("extensions.js") + "\n;(function(ada){\n" + source + "\n})(ada);\n"
	code, err := compile(file, prefix+"return extension;")
	code.external = true
	return &Extension{file, prefix, code}, err
}

func (e *Extension) Call(ctx context.Context, op, input string) (string, error) {
	vm, err := e.code.New()
	if err != nil {
		return "", err
	}
	return vm.Run(ctx, op, input)
}
func (e *Extension) Protocol(id string) (*Provider, error) {
	code, err := compile(e.file, e.source+"const protocolName="+strconv.Quote(id)+";\n"+embedded("protocol.js")+"\n"+embedded("providers/bridge.js")+"\nreturn invoke;")
	if err != nil {
		return nil, err
	}
	code.external = true
	name := "moejs:" + id
	return &Provider{Name: name, API: name, End: "[DONE]", load: func() (program, error) { return code, nil }}, nil
}

// A protocol belongs to this configuration. Parallel SDK clients can use
// different implementations with the same name.
type protocolKey struct{}

func WithProtocol(ctx context.Context, p *Provider) context.Context {
	return context.WithValue(ctx, protocolKey{}, p)
}
func Protocol(ctx context.Context, name string) *Provider {
	if p, ok := ctx.Value(protocolKey{}).(*Provider); ok && p.API == name {
		return p
	}
	return Lookup(name)
}
