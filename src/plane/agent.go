package plane

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	"go.yaml.in/yaml/v3"
)

type AgentProfile struct {
	Extend, Minimal                                                            bool
	Name, Description, Model, Mode, Effort, Prompt, Context, Isolation, Source string
	Tools                                                                      []string
	MaxSteps                                                                   int
	Background                                                                 bool
	Network                                                                    bool
	Spawn                                                                      bool
}

func defaultAgentProfile(name string) AgentProfile {
	return AgentProfile{Name: name, Context: "fresh", Network: true, MaxSteps: 50}
}

func ParseAgentProfile(name, text string) (AgentProfile, error) {
	profile := defaultAgentProfile(name)
	fields, body, err := ParseFrontmatter(text)
	if err != nil {
		return profile, err
	}
	for key, value := range fields {
		if key == "tools" {
			if value.Kind == yaml.ScalarNode && value.Value == "inherit" {
				continue
			}
			if value.Kind != yaml.SequenceNode {
				return profile, errors.New("tools must be a list or inherit")
			}
			profile.Tools = make([]string, 0, len(value.Content))
			for _, tool := range value.Content {
				if tool.Kind != yaml.ScalarNode || tool.Value == "" {
					return profile, errors.New("expected a tool name or glob")
				}
				profile.Tools = append(profile.Tools, tool.Value)
			}
			continue
		}
		if value.Kind != yaml.ScalarNode {
			return profile, fmt.Errorf("expected a scalar for %q", key)
		}
		if err := profile.applyField(key, value.Value); err != nil {
			return profile, err
		}
	}
	profile.Prompt = body
	if !validAgentName(profile.Name) {
		return profile, fmt.Errorf("invalid agent name %q (use [a-z0-9_-])", profile.Name)
	}
	if profile.Description == "" {
		return profile, errors.New("description is required")
	}
	return profile, nil
}

func parseAgentSpec(spec wire.Object) (AgentProfile, error) {
	name := wire.Str(spec["name"])
	profile := defaultAgentProfile(name)
	if !validAgentName(name) {
		return profile, errors.New("registerAgent: name must match [a-z0-9_-]+")
	}
	profile.Description = wire.Str(spec["description"])
	if profile.Description == "" {
		return profile, errors.New("registerAgent: description is required")
	}
	profile.Prompt = wire.Str(spec["prompt"])
	for _, key := range []string{"mode", "model", "effort", "context", "isolation"} {
		if value := wire.Str(spec[key]); value != "" {
			if err := profile.applyField(key, value); err != nil {
				return profile, err
			}
		}
	}
	if values, ok := spec["tools"].([]any); ok {
		profile.Tools = make([]string, 0, len(values))
		for _, value := range values {
			if tool, ok := value.(string); ok {
				profile.Tools = append(profile.Tools, tool)
			}
		}
	}
	if steps := wire.IntOr(spec["max_steps"], 0); steps > 0 {
		profile.MaxSteps = int(min(steps, 10_000))
	}
	profile.Spawn = spec["spawn"] == true
	profile.Background = spec["background"] == true
	profile.Network = spec["network"] != false
	return profile, nil
}

func (p *AgentProfile) applyField(key, value string) error {
	switch key {
	case "name":
		p.Name = value
	case "description":
		p.Description = strings.TrimRight(value, "\n")
	case "mode":
		switch value {
		case "inherit":
		case "ask", "auto", "yolo", "read-only":
			p.Mode = value
		default:
			return fmt.Errorf("mode must be inherit, ask, auto, yolo or read-only (got %q)", value)
		}
	case "model":
		if value != "inherit" {
			p.Model = value
		}
	case "effort":
		if value != "inherit" {
			p.Effort = value
		}
	case "max_steps":
		steps, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return errors.New("max_steps must be a nonnegative integer")
		}
		p.MaxSteps = int(steps)
	case "spawn", "background", "network":
		if value != "true" && value != "false" {
			return errors.New("expected true or false")
		}
		enabled := value == "true"
		switch key {
		case "spawn":
			p.Spawn = enabled
		case "background":
			p.Background = enabled
		case "network":
			p.Network = enabled
		}
	case "context":
		if value != "fresh" && value != "fork" {
			return errors.New("context must be fresh or fork")
		}
		p.Context = value
	case "isolation":
		switch value {
		case "worktree":
			p.Isolation = value
		case "none":
		default:
			return errors.New("isolation must be none or worktree")
		}
	default:
		return fmt.Errorf("unknown key %q", key)
	}
	return nil
}

func validAgentName(name string) bool {
	return len(name) > 0 && len(name) <= 64 && strings.IndexFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-')
	}) < 0
}
