package ada

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

// Routing decisions persist across tool steps, including a successful fallback.
type turnModels struct {
	scope, owner *Scope
	result       *Result
	spec         ModelSpec
	primary      string
	router       *turnRouter
	fallbacks    []string
	tried        map[string]bool
}

type turnRouter struct {
	id, previous string
	quotas       map[string]wire.Object
}

func newTurnModels(s, owner *Scope, result *Result, path []Event) turnModels {
	cfg := s.Config
	m := turnModels{scope: s, owner: owner, result: result, spec: modelSettings(cfg, cfg.Model),
		primary: cfg.Model, fallbacks: cfg.Routes.Fallback}
	if provider, id := SplitModel(m.primary); provider == "router" && cfg.routers[id] != nil {
		m.router = &turnRouter{id: id, quotas: map[string]wire.Object{}}
		for _, event := range slices.Backward(path) {
			if event.Kind == "assistant" {
				m.router.previous = wire.Str(wire.ParseExact(event.Payload)["selected_model"])
				break
			}
		}
	}
	return m
}

func (m *turnModels) selectModel(next string) {
	m.scope.Config.Model, m.owner.Config.Model, m.result.Model = next, next, next
	m.spec = modelSettings(m.scope.Config, next)
	if m.tried != nil {
		m.tried[next] = true
	}
}

func (m *turnModels) selectVision(ctx context.Context, k *Kernel, messages []wire.Message) {
	s := m.scope
	if m.router != nil || m.tried != nil || s.Config.Routes.Vision == "" {
		return
	}
	next := m.primary
	if hasImages(messages) {
		next = s.Config.Routes.Vision
	}
	if s.Config.Model != next {
		s.sessionModel = cmp.Or(s.sessionModel, m.primary)
		m.selectModel(next)
		k.lifecycle(ctx, *s, "model_changed", wire.Object{"model": next, "reason": "vision"})
	}
}

func (m *turnModels) route(ctx context.Context, k *Kernel, req wire.Request) error {
	router := m.router
	if router == nil || m.tried != nil {
		return nil
	}
	s := m.scope
	next, reason, err := s.Config.route(ctx, router.id, router.previous, req, s.task.snapshot(), router.quotas)
	if err != nil {
		return err
	}
	s.sessionModel = m.primary
	if next != s.Config.Model {
		k.lifecycle(ctx, *s, "model_changed", wire.Object{"model": next, "reason": reason})
		s.Update(Update{Kind: "notice", Text: "Selected " + next + " · " + reason})
	}
	router.previous, s.routeReason = next, reason
	m.selectModel(next)
	return nil
}

func (m *turnModels) canSwitch(next string, req wire.Request) bool {
	cfg := m.scope.Config
	if m.tried[next] || next == cfg.Model {
		return false
	}
	if m.router == nil {
		provider, _ := SplitModel(next)
		return cfg.modelEnabled(provider, ModelDetails(cfg, next).API)
	}
	if !slices.Contains(cfg.Routes.Allowed, next) {
		return false
	}
	_, ok := cfg.routeCandidate(next, hasImages(req.Messages), len(req.Tools) > 0)
	return ok
}

func (m *turnModels) fallback(ctx context.Context, k *Kernel, req wire.Request) bool {
	s := m.scope
	for len(m.fallbacks) > 0 {
		if m.tried == nil {
			m.tried = map[string]bool{s.Config.Model: true}
		}
		next := canonicalModelRef(s.Config, strings.TrimSpace(m.fallbacks[0]))
		m.fallbacks = m.fallbacks[1:]
		if !m.canSwitch(next, req) {
			continue
		}
		s.sessionModel = cmp.Or(s.sessionModel, m.primary)
		s.routeReason = "fallback"
		m.selectModel(next)
		k.lifecycle(ctx, *s, "model_changed", wire.Object{"model": next, "reason": "fallback"})
		s.Update(Update{Kind: "notice", Text: "Switching to fallback model " + next})
		return true
	}
	return false
}

type modelStep struct {
	first, structured bool
	messageID         string
	emitted           bool
}

func (step *modelStep) emitter(ctx context.Context, k *Kernel, s *Scope) wire.Emit {
	return func(kind, text string) {
		part := kind == "text" || kind == "thinking"
		if part && text != "" {
			step.emitted = true
		}
		if step.structured && kind == "text" || !k.canAdvancePrompt(ctx, *s) {
			return
		}
		u := Update{Kind: kind, Text: s.redact(text)}
		if part {
			u.MessageID = step.messageID
		}
		s.Update(u)
	}
}
