package ada

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/miantiao-me/ada/src/wire"
)

var rpcModes = []struct{ id, name, description string }{
	{"ask", "Ask", "Reads run; writes, shell and MCP ask"},
	{"auto", "Auto", "A reviewer model checks shell, MCP and web calls first"},
	{"yolo", "Yolo", "Every call runs, unreviewed"},
	{"read-only", "Read-only", "Writes, shell and MCP are denied"},
}

func (r *rpcSession) activePermissionMode() string {
	if selected := r.mode.Load(); selected != nil {
		return *selected
	}
	return ""
}

func (session *rpcSession) permissionOptions(key string) []wire.Object {
	options := make([]wire.Object, 0, len(rpcModes))
	for _, m := range rpcModes {
		if session.base.PermissionMode == "read-only" && m.id != "read-only" {
			continue
		}
		options = append(options, wire.Object{key: m.id, "name": m.name, "description": m.description})
	}
	return options
}

func (r *rpc) options(session *rpcSession) []wire.Object {
	cfg := session.base.WithModelCatalog()
	p := session.config
	spec := ModelDetails(cfg, p.Model)
	key := "configId"
	if r.protocol == 1 {
		key = "id"
	}
	efforts := make([]wire.Object, 0, len(effortLevels))
	for _, level := range effortLevels {
		efforts = append(efforts, wire.Object{"value": level, "name": level})
	}
	mode := cmp.Or(session.activePermissionMode(), cfg.PermissionMode)
	out := []wire.Object{
		{key: "model", "name": "Model", "category": "model", "type": "select", "currentValue": p.Model, "options": r.modelChoices(cfg, p.Model, spec.Name)},
		{key: "mode", "name": "Permissions", "category": "mode", "type": "select", "currentValue": mode, "options": session.permissionOptions("value")},
		{key: "effort", "name": "Effort", "category": "thought_level", "type": "select", "currentValue": p.Effort, "options": efforts},
	}
	if spec.Fast.Tier != "" {
		value := "off"
		if *p.Fast {
			value = "on"
		}
		out = append(out, wire.Object{key: "fast", "name": "Fast mode", "description": "Faster output at premium pricing",
			"type": "select", "currentValue": value, "options": []wire.Object{{"value": "off", "name": "Off"}, {"value": "on", "name": "On"}}})
	}
	return out
}

func (r *rpc) modelChoices(cfg Config, current, name string) []wire.Object {
	key := "groupId"
	if r.protocol == 1 {
		key = "group"
	}
	rows := modelProviders(cfg, current, false)
	slices.SortStableFunc(rows, func(a, b ProviderInfo) int {
		return cmp.Compare(providerRank(a.ID), providerRank(b.ID))
	})
	// An explicitly selected model need not be in the catalog.
	selected, _ := SplitModel(current)
	active := []wire.Object{{"value": current, "name": cmp.Or(name, current)}}
	groups := []wire.Object{{key: selected, "name": selected}}
	for _, p := range rows {
		var choices []wire.Object
		if p.ID == selected {
			choices = active
		}
		for _, id := range p.provider.orderedModelIDs() {
			ref := p.ID + "/" + id
			spec := p.provider.modelSpec(p.ID, id)
			if ref != current && cfg.modelEnabled(p.ID, spec.API) {
				choices = append(choices, wire.Object{"value": ref, "name": cmp.Or(spec.Name, id)})
			}
		}
		if p.ID == selected {
			active, groups[0]["name"] = choices, p.Name
		} else if len(choices) != 0 {
			groups = append(groups, wire.Object{key: p.ID, "name": p.Name, "options": choices})
		}
	}
	if len(groups) == 1 {
		return active
	}
	groups[0]["options"] = active
	return groups
}

func rpcModels(cfg Config) []wire.Object {
	cfg = cfg.WithModelCatalog()
	providers := slices.Concat(builtinProviderOrder, cfg.catalogOrder, cfg.providerOrder, providerIDs(cfg))
	seen := make(map[string]bool, len(providers))
	models := make([]wire.Object, 0)
	for _, id := range providers {
		if seen[id] {
			continue
		}
		seen[id] = true
		p := providerConfig(cfg, id)
		for _, name := range p.orderedModelIDs() {
			spec := p.modelSpec(id, name)
			api := cmp.Or(spec.API, p.API)
			if supportedWireAPI(api) {
				models = append(models, wire.Object{"modelId": id + "/" + name, "name": spec.Name,
					"api": api, "context": spec.Context})
			}
		}
	}
	return models
}

func (r *rpc) sessionInfo(id string) wire.Object {
	session := r.sessions[id]
	out := wire.Object{"sessionId": id, "configOptions": r.options(session)}
	if r.k.Interrupted(id) {
		out["_meta"] = wire.Object{"interrupted": true}
	} else if current, err := r.readStore().Session(id); err == nil && current.Head != "" {
		if e, err := r.readStore().waitEvent(current.Head); err == nil && e.Kind == "waiting" {
			v := wire.ParseExact(e.Payload)
			out["_meta"] = wire.Object{"waiting": wire.Object{"reason": v["reason"], "until": v["until"], "questions": v["questions"]}}
		}
	}
	if r.protocol == 1 {
		mode := cmp.Or(session.activePermissionMode(), session.base.PermissionMode)
		out["modes"] = wire.Object{"currentModeId": mode, "availableModes": session.permissionOptions("id")}
	}
	return out
}

func (r *rpc) setConfigOption(id any, sid string, session *rpcSession, method string, p wire.Object) {
	key, value := wire.Str(p["configId"]), wire.Str(p["value"])
	if method == "session/set_mode" {
		key, value = "mode", wire.Str(p["modeId"])
	}
	switch key {
	case "mode":
		mode := ParsePermissionMode(value)
		if mode == "" {
			name := "mode"
			if method == "session/set_mode" {
				name = "modeId"
			}
			r.fail(id, -32602, name+" must be ask, auto, yolo or read-only", nil)
			return
		}
		if session.base.PermissionMode == "read-only" && mode != "read-only" {
			r.fail(id, -32602, "Ada was started in read-only mode", nil)
			return
		}
		value = mode
		session.mode.Store(&mode)
	case "model":
		cfg := session.base.WithModelCatalog()
		ref, ok := resolveModel(cfg, value)
		if !ok {
			r.fail(id, -32602, fmt.Sprintf("unknown model %q", value), nil)
			return
		}
		if _, err := cfg.selectModel(value, ref, true); err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		session.config.Model = ref
	case "effort":
		if !ValidEffort(value) {
			r.fail(id, -32602, "unknown effort level", nil)
			return
		}
		session.config.Effort = value
	case "fast":
		if value != "on" && value != "off" {
			r.fail(id, -32602, "fast must be on or off", nil)
			return
		}
		fast := value == "on"
		session.config.Fast = &fast
	default:
		r.fail(id, -32602, "unknown configId", nil)
		return
	}
	options := r.options(session)
	if method == "session/set_mode" {
		r.result(id, wire.Object{})
		r.update(sid, wire.Object{"sessionUpdate": "config_option_update", "configOptions": options})
		return
	}
	if key == "mode" && r.protocol == 1 {
		r.update(sid, wire.Object{"sessionUpdate": "current_mode_update", "currentModeId": value})
	}
	r.result(id, wire.Object{"configOptions": options})
}
