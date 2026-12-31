package ada

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

var checkpointHTMLEscapes = strings.NewReplacer(`\\`, `\\`, `\u003c`, "<", `\u003e`, ">", `\u0026`, "&")

type checkpointExportSession struct {
	ID            string `json:"id"`
	CWD           string `json:"cwd"`
	Head          string `json:"head"`
	Title         string `json:"title"`
	Created       int64  `json:"created_ns"`
	ParentSession string `json:"parent_session"`
	SpawnEvent    string `json:"spawn_event"`
	Agent         string `json:"agent"`
}

type checkpointExportEvent struct {
	ID        string          `json:"id"`
	Parent    string          `json:"parent_id"`
	Time      int64           `json:"ts_ns"`
	Kind      string          `json:"kind"`
	PluginID  string          `json:"plugin_id"`
	TokensIn  int             `json:"tokens_in"`
	TokensOut int             `json:"tokens_out"`
	Tainted   bool            `json:"tainted"`
	Payload   json.RawMessage `json:"payload"`
}

func checkpointEventOrder(events []Event) ([]Event, error) {
	// Ada checks parent references on each insert. Imported events can
	// have equal or non-monotonic timestamps.
	waiting := make(map[string][]Event, len(events))
	for _, event := range events {
		waiting[event.ID] = nil
	}
	ordered := make([]Event, 0, len(events))
	for _, event := range events {
		if pending, ok := waiting[event.Parent]; ok {
			waiting[event.Parent] = append(pending, event)
			continue
		}
		first := len(ordered)
		ordered = append(ordered, event)
		for i := first; i < len(ordered); i++ {
			id := ordered[i].ID
			ordered = append(ordered, waiting[id]...)
			delete(waiting, id)
		}
	}
	if len(waiting) != 0 {
		return nil, errors.New("checkpoint contains an event cycle")
	}
	return ordered, nil
}

func (c Checkpoint) MarshalJSON() ([]byte, error) {
	blobs := make(map[string]string)
	var hashes []string
	ref := func(hash string) error {
		if _, saved := blobs[hash]; saved {
			return nil
		}
		encoded, ok := c.Blobs[hash]
		if !ok {
			return nil
		}
		if content, valid := checkpointBlob(hash, encoded); valid && c.redact(string(content)) == string(content) {
			blobs[hash] = encoded
			hashes = append(hashes, hash)
		}
		return nil
	}

	var doc, value bytes.Buffer
	enc := json.NewEncoder(&value)
	enc.SetEscapeHTML(false)
	writeJSON := func(v any) error {
		value.Reset()
		if err := enc.Encode(v); err != nil {
			return err
		}
		// Stored payloads can already contain Go's HTML-specific escapes.
		text := checkpointHTMLEscapes.Replace(strings.TrimSuffix(value.String(), "\n"))
		doc.WriteString(wire.EscapeJSONControls(text))
		return nil
	}
	writeSession := func(part CheckpointSession) error {
		events, err := checkpointEventOrder(part.Events)
		if err != nil {
			return err
		}
		s := part.Session
		doc.WriteString(`"session":`)
		if err := writeJSON(checkpointExportSession{
			ID: s.ID, CWD: s.CWD, Head: s.Head, Title: s.Title, Created: s.Created,
			ParentSession: s.ParentSession, SpawnEvent: s.SpawnEvent, Agent: s.Agent,
		}); err != nil {
			return err
		}
		doc.WriteString(`,"events":[`)
		for i, event := range events {
			if err := rewriteSnapshotReferences(&event, ref); err != nil {
				return err
			}
			if i > 0 {
				doc.WriteByte(',')
			}
			doc.WriteByte('\n')
			if err := writeJSON(checkpointExportEvent{
				ID: event.ID, Parent: event.Parent, Time: event.Time, Kind: event.Kind,
				PluginID: event.PluginID, TokensIn: event.TokensIn, TokensOut: event.TokensOut,
				Tainted: event.Tainted, Payload: event.Payload,
			}); err != nil {
				return err
			}
		}
		doc.WriteString("\n]")
		return nil
	}

	fmt.Fprintf(&doc, `{"format":%q,"version":%d,`, checkpointFormat, checkpointVersion)
	if err := writeSession(c.Session); err != nil {
		return nil, err
	}
	doc.WriteString(`,"children":[`)
	for i, child := range c.Children {
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString("\n{")
		if err := writeSession(child); err != nil {
			return nil, err
		}
		doc.WriteByte('}')
	}
	doc.WriteString(`],"blobs":{`)
	// Verified hashes and base64 snapshot data are already JSON-safe.
	for i, hash := range hashes {
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString("\n\"" + hash + `":"`)
		doc.WriteString(blobs[hash])
		doc.WriteByte('"')
	}
	doc.WriteString("}}\n")
	return doc.Bytes(), nil
}

func (c *Checkpoint) UnmarshalJSON(data []byte) error {
	if !ValidJSONDocument(data) {
		return ErrInvalidCheckpoint
	}
	fields := configObject(data)
	format := configString(fields["format"])
	if format != checkpointFormat {
		return ErrInvalidCheckpoint
	}
	session := checkpointSessionHeader(fields["session"])
	if session.ID == "" {
		return ErrCheckpointSessionID
	}
	var version int
	if json.Unmarshal(fields["version"], &version) != nil || version != checkpointVersion {
		return ErrInvalidCheckpoint
	}
	root, err := decodeCheckpointSession(session, fields["events"])
	if err != nil {
		return err
	}
	rows := configArray(fields["children"])
	children := make([]CheckpointSession, 0, len(rows))
	seen := map[string]bool{root.Session.ID: true}
	for _, row := range rows {
		fields := configObject(row)
		header := checkpointSessionHeader(fields["session"])
		if header.ID == "" || seen[header.ID] {
			continue
		}
		seen[header.ID] = true
		child, err := decodeCheckpointSession(header, fields["events"])
		if err != nil {
			return err
		}
		children = append(children, child)
	}
	entries := configObject(fields["blobs"])
	blobs := make(map[string]string, len(entries))
	for hash, encoded := range entries {
		if configKind(encoded) == '"' {
			blobs[hash] = configString(encoded)
		}
	}
	*c = Checkpoint{Format: format, Version: checkpointVersion, Session: root, Children: children, Blobs: blobs}
	return nil
}

func checkpointSessionHeader(raw json.RawMessage) Session {
	fields := configObject(raw)
	return Session{
		ID:            configString(fields["id"]),
		CWD:           configString(fields["cwd"]),
		Title:         configString(fields["title"]),
		Head:          configString(fields["head"]),
		Created:       configInt(fields["created_ns"], 0),
		ParentSession: configString(fields["parent_session"]),
		SpawnEvent:    configString(fields["spawn_event"]),
		Agent:         configString(fields["agent"]),
	}
}

func decodeCheckpointSession(session Session, data json.RawMessage) (CheckpointSession, error) {
	rows := configArray(data)
	v := CheckpointSession{Session: session, Events: make([]Event, 0, len(rows))}
	for _, row := range rows {
		fields := configObject(row)
		event := Event{
			ID:        configString(fields["id"]),
			Parent:    configString(fields["parent_id"]),
			Session:   session.ID,
			Time:      configInt(fields["ts_ns"], 0),
			Kind:      configString(fields["kind"]),
			PluginID:  configString(fields["plugin_id"]),
			TokensIn:  int(configInt(fields["tokens_in"], 0)),
			TokensOut: int(configInt(fields["tokens_out"], 0)),
			Tainted:   string(fields["tainted"]) == "true",
			Payload:   fields["payload"],
		}
		if len(event.Payload) == 0 {
			event.Payload = json.RawMessage("null")
		}
		if err := normalizeCheckpointSnapshots(&event, session.CWD); err != nil {
			return CheckpointSession{}, err
		}
		v.Events = append(v.Events, event)
	}
	return v, nil
}
