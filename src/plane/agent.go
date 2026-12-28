package plane

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

const agentProfileWhitespace = " \t\r\n"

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
	body := text
	if rest, ok := strings.CutPrefix(strings.TrimLeft(text, agentProfileWhitespace), "---"); ok {
		header, tail, closed := strings.Cut(rest, "\n---")
		if !closed {
			return profile, errors.New("unterminated frontmatter (no closing ---)")
		}
		_, body, _ = strings.Cut(tail, "\n")
		for raw := range strings.SplitSeq(header, "\n") {
			line := strings.Trim(raw, agentProfileWhitespace)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, value, found := strings.Cut(line, ":")
			if !found {
				end := min(len(line), 60)
				for end < len(line) && end > 0 && !utf8.RuneStart(line[end]) {
					end--
				}
				return profile, fmt.Errorf("expected key: value, got %s", quoteAgentProfileDiagnostic(line[:end]))
			}
			key = strings.Trim(key, agentProfileWhitespace)
			value = unquoteProfileValue(strings.Trim(value, agentProfileWhitespace))
			if err := profile.applyField(key, value); err != nil {
				return profile, err
			}
		}
	}
	profile.Prompt = strings.Trim(body, agentProfileWhitespace)
	if !validAgentName(profile.Name) {
		return profile, fmt.Errorf("invalid agent name %s (use [a-z0-9_-])", quoteAgentProfileDiagnostic(profile.Name))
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
		p.Description = value
	case "tools":
		if value == "inherit" || value == "" {
			return nil
		}
		if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
			value = value[1 : len(value)-1]
		}
		p.Tools = []string{}
		for item := range strings.SplitSeq(value, ",") {
			if name := unquoteProfileValue(strings.Trim(item, agentProfileWhitespace)); name != "" {
				p.Tools = append(p.Tools, name)
			}
		}
	case "mode", "permission_mode":
		switch value {
		case "inherit":
		case "ask", "auto", "yolo":
			p.Mode = value
		case "read-only", "readonly", "read_only":
			p.Mode = "read-only"
		default:
			return fmt.Errorf("mode must be inherit, ask, auto, yolo or read-only (got %s)", quoteAgentProfileDiagnostic(value))
		}
	case "model":
		if value != "inherit" {
			p.Model = value
		}
	case "effort":
		if value != "inherit" {
			p.Effort = value
		}
	case "max_steps", "steps":
		digits := value
		negative := strings.HasPrefix(digits, "-")
		if negative || strings.HasPrefix(digits, "+") {
			digits = digits[1:]
		}
		steps, err := strconv.ParseUint(strings.ReplaceAll(digits, "_", ""), 10, 32)
		if err != nil || strings.HasPrefix(digits, "_") || strings.HasSuffix(digits, "_") || negative && steps != 0 {
			return errors.New("max_steps must be a positive integer")
		}
		p.MaxSteps = int(steps)
	case "spawn", "background", "network":
		enabled := false
		switch value {
		case "true", "yes":
			enabled = true
		case "false", "no":
		default:
			return errors.New("expected true or false")
		}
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
		return fmt.Errorf("unknown key %s", quoteAgentProfileDiagnostic(key))
	}
	return nil
}

func quoteAgentProfileDiagnostic(value string) string {
	if strings.ContainsFunc(value, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }) {
		return strconv.Quote(value)
	}
	return "\"" + value + "\""
}

func unquoteProfileValue(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
		return value[1 : len(value)-1]
	}
	return value
}

func validAgentName(name string) bool {
	return len(name) > 0 && len(name) <= 64 && strings.IndexFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-')
	}) < 0
}
