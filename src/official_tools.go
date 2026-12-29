package ada

import (
	"encoding/json"
	"errors"
	"sync"
	"unicode/utf8"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

type toolRegistration struct {
	wire.Tool
	Group  string
	module *plugins.Module
	Access struct {
		Writes                                                    bool
		Replay, Files, Key, Field, Policy, Preview, Context, Kind string
		Summary                                                   bool
	}
}

type toolCatalog struct {
	byName          map[string]toolRegistration
	eager, deferred []wire.Tool
}

// Commands that never use tools do not need to start the nine JS runtimes.
var official = sync.OnceValue(func() toolCatalog {
	catalog := map[string]toolRegistration{}
	var eager, deferred []wire.Tool
	for group, module := range plugins.ToolModules {
		raw, err := module.Call("catalog", "{}")
		if err != nil {
			panic(err)
		}
		var entries []toolRegistration
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			panic(err)
		}
		for _, t := range entries {
			t.Group, t.module = group, module
			if t.Name == "" || catalog[t.Name].Name != "" {
				panic("invalid official tool: " + t.Name)
			}
			catalog[t.Name] = t
			if t.Deferred {
				deferred = append(deferred, t.Tool)
			} else {
				eager = append(eager, t.Tool)
			}
		}
	}
	return toolCatalog{catalog, eager, deferred}
})

func (s Scope) enabledTool(name string) bool {
	t, ok := official().byName[name]
	if !ok {
		return true
	}
	flag := s.Config.Plugins["builtin."+t.Group].Enabled
	return flag == nil || *flag
}

func (s Scope) profileTools(p AgentProfile) []string {
	if p.Source != "builtin" || !p.Extend {
		return p.Tools
	}
	allowed := append([]string{}, p.Tools...)
	if len(s.Config.Plugins) > 0 {
		for name, t := range official().byName {
			if flag := s.Config.Plugins["builtin."+t.Group].Enabled; flag != nil && *flag {
				allowed = append(allowed, name)
			}
		}
	}
	for _, plugin := range s.plugins() {
		if flag := s.pluginSet().config(plugin).Enabled; flag != nil && *flag {
			for name := range plugin.Tools() {
				allowed = append(allowed, name)
			}
		}
	}
	return allowed
}

func (s Scope) codeOnly() bool {
	return s.Config.Plugins["builtin.codemode"].Options["only"] == true
}

func (k *Kernel) describeTool(s Scope, t wire.Tool) wire.Tool {
	args := wire.Object{"name": t.Name}
	entry := official().byName[t.Name]
	switch entry.Access.Context {
	case "profiles":
		args["followup"] = s.toolOrigin() == "codemode"
		profiles := []wire.Object{}
		for _, p := range s.agentProfiles() {
			profiles = append(profiles, wire.Object{"name": p.Name, "description": firstLine(p.Description, 160)})
		}
		args["explicit"], args["profiles"] = s.Config.Subagents == "explicit", profiles
	case "timeout":
		args["timeout"] = s.Config.BashTimeout
	case "skills":
		if len(s.skills()) == 0 {
			return t
		}
	case "discovery":
		args["hints"] = k.discoveryHints(*s.promptScope())
	case "isolate":
		args["discovery"] = s.canOfferTool("tool_search")
		if s.codeOnly() && args["discovery"] == true {
			inner := *s.promptScope()
			inner.nested = true
			args["hints"] = k.discoveryHints(inner)
		}
		args["memory"], args["duration"] = s.Config.CodemodeMemory, shortDuration(s.Config.CodemodeTimeout)
	default:
		return t
	}
	raw, err := entry.module.Call("describe", wire.JSON(args))
	var rendered wire.Tool
	if err != nil || json.Unmarshal([]byte(raw), &rendered) != nil {
		return t
	}
	return rendered
}

func planOperation(b wire.Block, timeout int) (string, wire.Object, error) {
	raw, err := official().byName[b.Name].module.Call(b.Name, wire.JSON(wire.Object{"input": b.Input, "timeout": timeout}))
	if err != nil {
		return "", nil, err
	}
	args := wire.ParseExact([]byte(raw))
	op := wire.Str(args["op"])
	delete(args, "op")
	return op, args, nil
}

func (t toolRegistration) applyEdit(before []byte, label, old, replacement string, all bool) ([]byte, string, error) {
	if !utf8.Valid(before) {
		return nil, "", errors.New("cannot edit a non-UTF-8 file")
	}
	raw, err := t.module.Call("fs.transform", wire.JSON(wire.Object{
		"before": string(before), "path": label, "old_string": old, "new_string": replacement, "replace_all": all,
	}))
	if err != nil {
		return nil, "", err
	}
	var edited struct{ Content, Message, Error string }
	if err := json.Unmarshal([]byte(raw), &edited); err != nil {
		return nil, "", err
	}
	if edited.Error != "" {
		return nil, "", errors.New(edited.Error)
	}
	return []byte(edited.Content), edited.Message, nil
}
