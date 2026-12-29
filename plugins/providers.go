package plugins

import (
	"fmt"
	"path"
	"sync"
)

type Provider struct {
	Name string
	API  string

	Routes                    map[string][]string
	End, Audio, Fast          string
	PDF, InferAudio           bool
	PDFProviders              []string
	RequireComplete, Decision bool
	load                      func() (program, error)
}

var adapters = loadProviders()

func loadProviders() map[string]*Provider {
	var entries map[string]*Provider
	Load("providers/manifest.json", &entries)
	result := map[string]*Provider{}
	for name, p := range entries {
		p.Name = name
		p.load = sync.OnceValues(func() (program, error) {
			return p.compile("")
		})
		ids := []string{name, p.API}
		for route := range p.Routes {
			if route != p.API {
				ids = append(ids, route)
			}
		}
		for _, id := range ids {
			if result[id] != nil {
				panic("duplicate provider: " + id)
			}
			result[id] = p
		}
	}
	return result
}

func (p *Provider) compile(extension string) (program, error) {
	path := "providers/" + p.Name + ".js"
	return compile(path, extension+"\n"+embedded(path)+"\n"+embedded("providers/bridge.js")+"\nreturn invoke;")
}

func Lookup(api string) *Provider { return adapters[api] }

// DecisionAPI also recognizes decision models served by a chat gateway.
func DecisionAPI(ref, api string) string {
	if p := Lookup(api); p != nil && p.Decision {
		return api
	}
	for name, p := range adapters {
		if !p.Decision || name != p.Name {
			continue
		}
		for route, patterns := range p.Routes {
			for _, pattern := range patterns {
				if matches, _ := path.Match(pattern, ref); matches {
					return route
				}
			}
		}
	}
	return ""
}

func (p *Provider) New() (*Instance, error) {
	if p == nil {
		return nil, fmt.Errorf("unknown model protocol")
	}
	prog, err := p.load()
	if err != nil {
		return nil, err
	}
	return prog.New()
}
