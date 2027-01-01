package ada

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func ShortID(s string) string {
	if len(s) > 8 {
		return s[len(s)-8:]
	}
	return s
}

func EventSummary(e Event) string {
	return EventSummaryWithLimit(e, 90)
}

func eventPayloadJSON(payload any) string {
	return wire.EscapedJSON(wire.NormalizeJSONNumbers(payload, false))
}

func canonicalJSONPayload(raw json.RawMessage) (json.RawMessage, error) {
	if raw == nil {
		return nil, nil
	}
	var payload any
	decoder := wire.NewExactDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	if len(bytes.Trim(raw[decoder.InputOffset():], " \t\r\n")) != 0 {
		return nil, errors.New("invalid JSON payload")
	}
	return json.RawMessage(eventPayloadJSON(payload)), nil
}

// EventSummaryWithLimit formats an event with the preview size of its destination.
func EventSummaryWithLimit(e Event, limit int) string {
	limit = max(0, limit)
	var payload any
	if !decodeStoredEvent(e.Payload, &payload) {
		return firstLine(string(e.Payload), limit)
	}
	v := wire.Obj(payload)
	switch e.Kind {
	case "user", "steer":
		return firstLine(wire.Str(v["text"]), limit)
	case "assistant":
		var b strings.Builder
		for _, part := range wire.Arr(v["content"]) {
			p := wire.Obj(part)
			if p["type"] == "text" && b.Len() == 0 {
				b.WriteString(firstLine(strings.Trim(wire.Str(p["text"]), " \t\r\n"), limit))
			}
			if p["type"] == "tool_use" {
				tool := wire.Block{Name: wire.Str(p["name"])}
				tool.SetToolInput(p["input"])
				fmt.Fprintf(&b, " [%s %s]", tool.Name, firstLine(ToolPreview(tool), 40))
			}
		}
		return firstLine(b.String(), limit)
	case "tool_result":
		name := wire.Str(v["name"])
		if v["is_error"] == true {
			name += " (error)"
		}
		return name + " → " + firstLine(TaintBody(wire.Str(v["content"])), max(0, limit-20))
	case "compaction":
		return fmt.Sprintf("summary of %d tokens", wire.Int(v["replaced_tokens"]))
	case "model_usage":
		return firstLine(fmt.Sprintf("%s · %s · %d tokens", wire.Str(v["role"]), wire.Str(v["model"]), e.TokensIn+e.TokensOut), limit)
	case "inner_tool_call":
		return wire.Str(v["name"]) + " via " + wire.Str(v["origin"])
	case "plugin_load", "plugin_unload":
		return wire.Str(v["name"])
	case "agent_spawn":
		agent := wire.Str(v["agent"])
		if v["background"] == true {
			agent += " (background)"
		}
		description := agent + " · " + firstLine(wire.Str(v["description"]), 50)
		if child := wire.Str(v["child"]); child != "" {
			description += " → " + child
		}
		return description
	case "agent_report":
		return fmt.Sprintf("%s %s (%s): %s", wire.Str(v["agent"]), wire.Str(v["agent_id"]), wire.Str(v["status"]), firstLine(wire.Str(v["report"]), max(0, limit-50)))
	default:
		return firstLine(string(e.Payload), limit)
	}
}

type SessionTree struct {
	Events   []Event
	OnHead   map[string]bool
	Children []Session
}

func (s *Store) TreeData(session Session) (SessionTree, error) {
	events, err := s.Events(session.ID, false)
	if err != nil {
		return SessionTree{}, err
	}
	// An imported branch can traverse events owned by another session.
	onHead, err := s.eventPathIDs(session.Head)
	if err != nil {
		return SessionTree{}, err
	}
	children, err := s.Children(session.ID)
	if err != nil {
		return SessionTree{}, err
	}
	return SessionTree{events, onHead, children}, nil
}

func (s *Store) Tree(session Session) (string, error) {
	tree, err := s.TreeData(session)
	if err != nil {
		return "", err
	}
	events, onHead, children := tree.Events, tree.OnHead, tree.Children
	var b strings.Builder
	b.WriteString(renderEventTree(session, events, onHead))
	if len(children) > 0 {
		b.WriteString("sub-agents (ada log <id>):\n")
		for _, child := range children {
			padding := strings.Repeat(" ", max(0, 10-len(child.Agent)))
			fmt.Fprintf(&b, "  %s  %s%s %+3d events  %s\n", child.ID, child.Agent, padding, child.Events, firstLine(child.Title, 60))
		}
	}
	return b.String(), nil
}

func renderEventTree(s Session, path []Event, onHead map[string]bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "session %s  %s\n", s.ID, s.Title)
	parents := make(map[string]string, len(path))
	children := map[string][]Event{}
	for _, e := range path {
		parents[e.ID] = e.Parent
	}
	for _, e := range path {
		parent := e.Parent
		if _, owned := parents[parent]; !owned {
			parent = ""
		}
		children[parent] = append(children[parent], e)
	}
	if onHead == nil {
		onHead = make(map[string]bool)
		for id := s.Head; id != "" && !onHead[id]; id = parents[id] {
			onHead[id] = true
		}
	}
	var walk func(Event, int)
	walk = func(e Event, depth int) {
		for {
			marker := "○"
			if e.ID == s.Head {
				marker = "◉"
			} else if onHead[e.ID] {
				marker = "●"
			}
			padding := strings.Repeat(" ", max(0, 11-len(e.Kind)))
			fmt.Fprintf(&b, "%s%s %s %s%s %s\n", strings.Repeat("  ", depth), marker, ShortID(e.ID), e.Kind, padding, EventSummary(e))
			next := children[e.ID]
			if len(next) != 1 {
				for _, child := range next {
					walk(child, depth+1)
				}
				return
			}
			e = next[0]
		}
	}
	for _, root := range children[""] {
		walk(root, 0)
	}
	return b.String()
}
