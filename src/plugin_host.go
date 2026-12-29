package ada

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) trackPluginScope(ctx context.Context, s Scope) func() {
	k.mu.Lock()
	k.activePluginScopes[s.Session.ID] = append(k.activePluginScopes[s.Session.ID], runningPluginScope{scope: s, ctx: ctx})
	k.mu.Unlock()
	return func() {
		k.mu.Lock()
		remaining := slices.DeleteFunc(k.activePluginScopes[s.Session.ID], func(active runningPluginScope) bool {
			return active.scope.state == s.state
		})
		if len(remaining) == 0 {
			delete(k.activePluginScopes, s.Session.ID)
		} else {
			k.activePluginScopes[s.Session.ID] = remaining
		}
		k.mu.Unlock()
	}
}

func (k *Kernel) callPlugin(ctx context.Context, s Scope, b wire.Block, p *plane.Isolate) ToolResult {
	if err := k.authorizeMeta(ctx, s, b.Name, ToolPreview(b)); err != nil {
		return failure(err)
	}
	callID := b.ID
	if s.nested {
		callID = ""
	}
	callbacks := plane.HookCallbacks{ScopedTools: s.scopedTools()}
	finish := s.turnWork.observePlugin(&callbacks)
	defer finish()
	out, err := p.InvokeTool(ctx, k.pluginHost(s, p, s.pluginSnapshot.config(p)), b.Name, b.Input, wire.Object{"session_id": s.Session.ID, "agent": s.Session.Agent, "call_id": callID, "execution_id": b.ExecutionID}, callbacks)
	if errors.Is(err, context.Canceled) {
		return failure(errors.New("plugin tool threw: cancelled"))
	}
	if err != nil {
		return failure(fmt.Errorf("plugin tool threw: %w", err))
	}
	return jsResult(out)
}

func jsResult(out json.RawMessage) ToolResult {
	text := string(out)
	if len(out) == 0 || out[0] != '"' && out[0] != '{' || !utf8.Valid(out) || hasLoneJSONSurrogate(text) {
		return ToolResult{Content: text}
	}
	if out[0] == '"' {
		var decoded string
		if json.Unmarshal(out, &decoded) == nil {
			text = decoded
		}
		return ToolResult{Content: text}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(out, &fields) == nil {
		if content := fields["content"]; len(content) != 0 {
			text = string(content)
			var decoded any
			if wire.UnmarshalExact(content, &decoded) == nil {
				if value, ok := decoded.(string); ok {
					text = value
				} else {
					text = wire.EscapedJSON(wire.NormalizeJSONNumbers(decoded, false))
				}
			}
			return ToolResult{Content: text, IsError: string(fields["is_error"]) == "true"}
		}
	}
	return ToolResult{Content: text}
}

// A JSON string can represent a lone UTF-16 surrogate. Ada preserves the raw
// result when decoding would replace that code unit.
func hasLoneJSONSurrogate(text string) bool {
	for {
		i := strings.IndexByte(text, '\\')
		if i < 0 || i+1 == len(text) {
			return false
		}
		text = text[i+1:]
		if text[0] != 'u' || len(text) < 5 {
			text = text[1:]
			continue
		}
		unit, _ := strconv.ParseUint(text[1:5], 16, 16)
		text = text[5:]
		if 0xdc00 <= unit && unit <= 0xdfff {
			return true
		}
		if 0xd800 <= unit && unit <= 0xdbff {
			if len(text) < 6 || text[:2] != `\u` {
				return true
			}
			low, _ := strconv.ParseUint(text[2:6], 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return true
			}
			text = text[6:]
		}
	}
}

type pluginToolResult struct {
	Structured bool               `json:"structured,omitempty"`
	Content    string             `json:"content"`
	IsError    bool               `json:"is_error"`
	Files      []checkpointChange `json:"files,omitempty"`
	Child      string             `json:"child,omitempty"`
	Usage      wire.Object        `json:"usage,omitempty"`
}

type pluginModelResult struct {
	Answers    map[string]string `json:"answers,omitempty"`
	Text       string            `json:"text"`
	StopReason string            `json:"stop_reason"`
	Model      string            `json:"model"`
	Usage      pluginModelUsage  `json:"usage"`
}

type pluginModelUsage struct {
	TokensIn  int     `json:"tokens_in"`
	TokensOut int     `json:"tokens_out"`
	CacheRead int     `json:"cache_read"`
	Cost      float64 `json:"cost_usd"`
}

func (k *Kernel) pluginHost(s Scope, owner *plane.Isolate, cfg PluginConfig) plane.Handler {
	return func(name string, input wire.Object) (plane.HostOperation, error) {
		if s.replay && name != "llm.complete" {
			switch name {
			case "tools.call":
				return func(context.Context) (any, error) {
					return wire.Object{"content": "replay: inner tool calls are not re-executed", "is_error": true}, nil
				}, nil
			default:
				return nil, errors.New("network is unavailable during replay")
			}
		}
		if name == "state" && owner != nil {
			return func(ctx context.Context) (any, error) { return k.stateValue(ctx, s, owner.Path, input) }, nil
		}
		if name == "fetch" {
			request, err := preparePluginFetch(s.Config.Network, cfg, wire.Str(input["url"]), input)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context) (any, error) {
				return s.Config.env.pluginFetch(ctx, k.pluginHTTP, cfg, request)
			}, nil
		}
		call := s
		var activeContext context.Context
		if owner != nil {
			// A scoped plugin cannot escape its tool limits by omitting the session ID.
			session := wire.Str(input["session_id"])
			if name == "tools.call" && s.scopedTools() {
				if session != "" && session != s.Session.ID {
					return nil, errors.New("tool calls must use the active profile session")
				}
			} else if session == "" || session != s.Session.ID {
				set := s.pluginSnapshot
				call = set.base
				if session != "" {
					k.mu.Lock()
					var active runningPluginScope
					if scopes := k.activePluginScopes[session]; len(scopes) != 0 {
						active = scopes[0]
					}
					k.mu.Unlock()
					activeScope := active.scope.withPluginSnapshot()
					if activeScope.pluginSnapshot == set {
						call = activeScope
						activeContext = active.ctx
					}
				}
			}
		}
		var run plane.HostOperation
		switch name {
		case "tools.call":
			run = func(ctx context.Context) (any, error) {
				if call.state == nil {
					return nil, errors.New("tool calls require an active Ada session")
				}
				t := wire.Str(input["name"])
				r, err := k.runInnerTool(ctx, call, owner, t, input["input"])
				if err != nil {
					return nil, err
				}
				content := r.Content
				if owner == nil {
					content = r.withNote(content)
				}
				return pluginToolResult{Structured: r.structured, Content: content, IsError: r.IsError, Files: r.files, Child: r.Child, Usage: r.usage}, nil
			}
		case "llm.complete":
			var err error
			run, err = k.preparePluginModel(call, input)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown host call %s", name)
		}
		if activeContext == nil {
			return run, nil
		}
		return func(ctx context.Context) (any, error) {
			activeCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(activeContext, cancel)()
			return run(activeCtx)
		}, nil
	}
}

func (k *Kernel) runInnerTool(ctx context.Context, s Scope, owner *plane.Isolate, name string, input any) (ToolResult, error) {
	s.currentPlugin = owner
	s.nested = true
	s.turnWork = nil
	return k.runTool(ctx, s, wire.Block{ID: NewID("call"), Name: name, Input: wire.Obj(input)}, input)
}

func (k *Kernel) preparePluginModel(s Scope, input wire.Object) (plane.HostOperation, error) {
	k.mu.Lock()
	defaults := k.modelDefaults
	k.mu.Unlock()
	if s.Session.ID == "" {
		s.Config = s.Config.WithModelCatalog()
		if defaults.Model != "" {
			s.Config.Model = defaults.Model
		}
	}
	ref := wire.Str(input["model"])
	var request wire.Request
	if decision := wire.Obj(input["decision"]); decision != nil {
		ref = canonicalModelRef(s.Config, cmp.Or(ref, s.Config.Routes.Decision, s.Config.AutoReview.Model))
		if ref == "" || plugins.DecisionAPI(ref, ModelDetails(s.Config, ref).API) == "" {
			return nil, errors.New("a decision model is required")
		}
		questions := wire.Obj(decision["questions"])
		if len(questions) == 0 {
			return nil, errors.New("at least one choice question is required")
		}
		for key, raw := range questions {
			q := wire.Obj(raw)
			if key == "" || q["type"] != "choice" || len(wire.Obj(q["criteria"])) == 0 {
				return nil, errors.New("expected named choice questions with criteria")
			}
		}
		request.Decision = decision
	} else {
		switch ref {
		case "":
			ref = s.Config.Model
		case "small":
			ref = smallModel(s.Config, s.Config.Model)
		default:
			resolved, ok := resolveModel(s.Config, ref)
			if !ok {
				return nil, fmt.Errorf("unknown model %q", ref)
			}
			ref = resolved
		}
		var err error
		request, err = plane.PluginModelRequest(input, ModelDetails(s.Config, ref).Reasoning)
		if err != nil {
			return nil, err
		}
	}
	session := wire.Str(input["session_id"])
	charged := session != "" && session == s.Session.ID && s.state != nil
	if charged {
		request.Session = session
	}
	request.PromptCache = s.Config.PromptCache
	request.Fast = s.Config.FastMode()
	if (s.Session.ID == "" || s.Config.Fast == nil) && defaults.Fast != nil {
		request.Fast = *defaults.Fast
	}
	return func(ctx context.Context) (any, error) {
		var res wire.Response
		var err error
		if s.replay {
			res = wire.Response{
				Content: []wire.Block{{Type: "text", Text: "[replay: plugin model call]"}},
				Stop:    "end_turn",
			}
		} else {
			res, err = k.llm.Complete(ctx, s.Config, ref, "plugin", request, nil)
		}
		if charged {
			s.addResponseUsage(res)
		}
		if err != nil {
			return nil, err
		}
		if request.Decision != nil && !s.replay {
			for key, raw := range wire.Obj(request.Decision["questions"]) {
				if _, ok := wire.Obj(wire.Obj(raw)["criteria"])[res.Answers[key]]; !ok {
					return nil, fmt.Errorf("invalid answer for %q", key)
				}
			}
		}
		var text strings.Builder
		for _, block := range res.Content {
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
		return pluginModelResult{
			Answers: res.Answers, Text: text.String(), StopReason: res.Stop, Model: res.Model,
			Usage: pluginModelUsage{TokensIn: res.InputTokens, TokensOut: res.OutputTokens, CacheRead: res.CacheRead, Cost: res.Cost},
		}, nil
	}, nil
}
