package ada

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

const checkpointFormat = "ada-checkpoint"
const checkpointVersion = 2

var checkpointHTMLEscapes = strings.NewReplacer(`\\`, `\\`, `\u003c`, "<", `\u003e`, ">", `\u0026`, "&")

type CheckpointSession struct {
	Session Session `json:"session"`
	Events  []Event `json:"events"`
}
type Checkpoint struct {
	Format   string              `json:"format"`
	Version  int                 `json:"version"`
	Session  CheckpointSession   `json:"session"`
	Children []CheckpointSession `json:"children"`
	Blobs    map[string]string   `json:"blobs"`
	secrets  *trackedSecrets
}

type checkpointInputSession struct {
	Session json.RawMessage
	Events  json.RawMessage
}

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

type checkpointChange struct {
	After  *string `json:"after"`
	Before *string `json:"before"`
	Path   string  `json:"path"`
	Rel    string  `json:"rel,omitempty"`
}

func snapshotHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func checkpointBlob(hash, encoded string) ([]byte, bool) {
	// Ada requires a single Base64 value. Go's strict decoder still ignores CR and LF.
	if strings.ContainsAny(encoded, "\r\n") {
		return nil, false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	return data, err == nil && snapshotHash(data) == hash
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
	session := checkpointInputSession{Session: fields["session"], Events: fields["events"]}
	if configString(configObject(session.Session)["id"]) == "" {
		return ErrCheckpointSessionID
	}
	var version int
	if json.Unmarshal(fields["version"], &version) != nil || version != checkpointVersion {
		return ErrInvalidCheckpoint
	}
	root, err := session.decode()
	if err != nil {
		return err
	}
	var rows []json.RawMessage
	if raw := fields["children"]; len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &rows); err != nil {
			return err
		}
	}
	children := make([]CheckpointSession, 0, len(rows))
	seen := map[string]bool{root.Session.ID: true}
	for _, row := range rows {
		fields := configObject(row)
		child := checkpointInputSession{Session: fields["session"], Events: fields["events"]}
		id := configString(configObject(child.Session)["id"])
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		x, err := child.decode()
		if err != nil {
			return err
		}
		children = append(children, x)
	}
	var entries map[string]json.RawMessage
	if raw := fields["blobs"]; len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return err
		}
	}
	blobs := make(map[string]string, len(entries))
	for hash, encoded := range entries {
		var value string
		if len(encoded) > 0 && encoded[0] == '"' && json.Unmarshal(encoded, &value) == nil {
			blobs[hash] = value
		}
	}
	*c = Checkpoint{Format: format, Version: checkpointVersion, Session: root, Children: children, Blobs: blobs}
	return nil
}

func (s checkpointInputSession) decode() (CheckpointSession, error) {
	var v CheckpointSession
	fields := configObject(s.Session)
	v.Session = Session{
		ID:            configString(fields["id"]),
		CWD:           configString(fields["cwd"]),
		Title:         configString(fields["title"]),
		Head:          configString(fields["head"]),
		Created:       configInt(fields["created_ns"], 0),
		ParentSession: configString(fields["parent_session"]),
		SpawnEvent:    configString(fields["spawn_event"]),
		Agent:         configString(fields["agent"]),
	}
	rows := configArray(s.Events)
	v.Events = make([]Event, 0, len(rows))
	for _, row := range rows {
		fields := configObject(row)
		event := Event{
			ID:        configString(fields["id"]),
			Parent:    configString(fields["parent_id"]),
			Session:   v.Session.ID,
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
		if err := normalizeCheckpointSnapshots(&event, v.Session.CWD); err != nil {
			return CheckpointSession{}, err
		}
		v.Events = append(v.Events, event)
	}
	return v, nil
}

func snapshotChangeEvent(kind string) bool {
	return kind == "tool_result" || kind == "inner_tool_call" || kind == "agent_report"
}

func transformSnapshots(event *Event, transform func(json.RawMessage) (any, error)) error {
	var payload map[string]json.RawMessage
	if json.Unmarshal(event.Payload, &payload) != nil {
		return nil
	}
	files := bytes.TrimSpace(payload["files"])
	if len(files) == 0 || files[0] != '[' {
		return nil
	}
	changes, err := transform(files)
	if err != nil || changes == nil {
		return err
	}
	if payload["files"], err = json.Marshal(changes); err != nil {
		return err
	}
	event.Payload, err = json.Marshal(payload)
	return err
}

func normalizeCheckpointSnapshots(event *Event, cwd string) error {
	if !snapshotChangeEvent(event.Kind) {
		return nil
	}
	return transformSnapshots(event, func(raw json.RawMessage) (any, error) {
		files := configArray(raw)
		normalized := make([]any, 0, len(files))
		for _, item := range files {
			fields := configObject(item)
			filePath, rel := configString(fields["path"]), configString(fields["rel"])
			if filePath == "" && rel == "" {
				normalized = append(normalized, item)
				continue
			}
			// A Windows source path records the separator convention even after import.
			if !windowsCheckpointPath(filePath) {
				sourceWindows := !strings.HasPrefix(filePath, "/") && windowsCheckpointPath(cwd)
				cleanRel := normalizeSnapshotRelativePath(fields, rel, sourceWindows)
				if strings.HasPrefix(cwd, "/") && strings.ContainsRune(cleanRel, '\\') &&
					(len(fields["path"]) == 0 || string(fields["path"]) == `""` || string(fields["path"]) == "null") {
					// Preserve a literal POSIX backslash across imports into Windows.
					fields["path"] = json.RawMessage(wire.JSON(path.Join(cwd, cleanRel)))
				}
			}
			normalized = append(normalized, fields)
		}
		return normalized, nil
	})
}

func rewriteSnapshotReferences(event *Event, reference func(string) error) error {
	if !snapshotChangeEvent(event.Kind) {
		// Extension events can own snapshots even when rewind ignores their file list.
		if bytes.Contains(event.Payload, []byte(`"files"`)) {
			for _, item := range configArray(configObject(event.Payload)["files"]) {
				if err := visitSnapshotHashes(configObject(item), reference); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return transformSnapshots(event, func(raw json.RawMessage) (any, error) {
		files := configArray(raw)
		changed := false
		for i, item := range files {
			fields := configObject(item)
			if fields == nil {
				continue
			}
			filePath, rel := configString(fields["path"]), configString(fields["rel"])
			if err := visitSnapshotHashes(fields, reference); err != nil {
				return nil, err
			}
			if clean := normalizeSnapshotRelativePath(fields, rel, windowsCheckpointPath(filePath)); clean != "" && clean != rel {
				var err error
				files[i], err = json.Marshal(fields)
				if err != nil {
					return nil, err
				}
				changed = true
			}
		}
		// Collecting existing blobs does not change the stored event.
		if !changed {
			return nil, nil
		}
		return files, nil
	})
}

func visitSnapshotHashes(fields map[string]json.RawMessage, reference func(string) error) error {
	for _, key := range []string{"before", "after"} {
		if hash := configString(fields[key]); hash != "" {
			if err := reference(hash); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeSnapshotRelativePath(fields map[string]json.RawMessage, rel string, sourceWindows bool) string {
	clean := checkpointRelativePath(rel, sourceWindows)
	if clean != "" && clean != rel {
		fields["rel"] = json.RawMessage(wire.JSON(clean))
	}
	return clean
}

func (f checkpointChange) change() Change {
	change := Change{Path: f.Path, Rel: &f.Rel, Existed: f.Before != nil, Deleted: f.After == nil}
	if f.Before != nil {
		change.MissingBefore = *f.Before
	}
	if f.After != nil {
		change.MissingAfter = *f.After
	}
	return change
}

func (c Change) relativePath(cwd string) string {
	rel := c.portableRelativePath(cwd)
	// Ada uses the recorded absolute path when the relative path contains "..".
	if strings.Contains(rel, "..") {
		return ""
	}
	// Once the archive separators are normalized, a remaining backslash is part of the filename.
	if runtime.GOOS == "windows" && strings.ContainsRune(rel, '\\') || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return ""
	}
	return rel
}

func (c Change) portableRelativePath(cwd string) string {
	if c.Rel != nil {
		return checkpointRelativePath(*c.Rel, windowsCheckpointPath(c.Path))
	}
	rel, err := filepath.Rel(cwd, c.Path)
	if err != nil || !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

func checkpointRelativePath(rel string, sourceWindows bool) string {
	// A Windows checkpoint can keep its original absolute path after Ada
	// imports it into a Unix workspace. Use that path to interpret rel.
	if sourceWindows {
		if len(rel) >= 2 && rel[1] == ':' {
			return ""
		}
		rel = strings.ReplaceAll(rel, `\`, "/")
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
		return ""
	}
	return rel
}

func windowsCheckpointPath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	if len(path) < 3 || path[1] != ':' || path[2] != '/' && path[2] != '\\' {
		return false
	}
	drive := path[0] | 0x20
	return 'a' <= drive && drive <= 'z'
}

func (s *Store) Checkpoint(id string) (Checkpoint, error) {
	return s.checkpoint(context.Background(), id)
}

func (s *Store) checkpoint(ctx context.Context, id string) (Checkpoint, error) {
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Children: []CheckpointSession{}, Blobs: map[string]string{}, secrets: s.secrets}
	// The head, descendants, events and snapshots must come from the same committed state.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return cp, err
	}
	defer tx.Rollback()
	root, err := lookupSession(tx, id)
	if err != nil {
		return cp, err
	}
	readHashes := make(map[string]bool)
	collectSnapshot := func(hash string) error {
		if readHashes[hash] {
			return nil
		}
		readHashes[hash] = true
		data, err := readSnapshot(tx, hash)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if text := string(data); cp.redact(text) == text {
			cp.Blobs[hash] = base64.StdEncoding.EncodeToString(data)
		}
		return nil
	}
	var collect func(Session) error
	collect = func(info Session) error {
		events, err := s.sessionEvents(tx, info.ID)
		if err != nil {
			return err
		}
		for i, e := range events {
			if !wire.ValidJSONDocument(e.Payload) {
				// Keep the event as a branch anchor even if its contents are unreadable.
				events[i].Payload = json.RawMessage("null")
				continue
			}
			// Keep references in the events so repeated edits share one blob in the bundle.
			if err := rewriteSnapshotReferences(&e, collectSnapshot); err != nil {
				return err
			}
			// Decode JSON escapes before looking for credentials that export would otherwise reveal.
			payload, _ := canonicalJSONPayload(e.Payload)
			canonical := string(payload)
			text := cp.redact(canonical)
			if text == "" || text != canonical && !wire.ValidJSONDocument([]byte(text)) {
				text = "null"
			} else if stored := string(e.Payload); text == canonical && stored != canonical && cp.redact(stored) == stored {
				text = stored
			}
			events[i].Payload = json.RawMessage(text)
		}
		data := CheckpointSession{info, events}
		if info.ID == root.ID {
			cp.Session = data
		} else {
			cp.Children = append(cp.Children, data)
		}
		children, err := childSessions(tx, info.ID)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := collect(child); err != nil {
				return err
			}
		}
		return nil
	}
	err = collect(root)
	return cp, err
}

func (c Checkpoint) redact(text string) string {
	return Redact(c.secrets.redact(text))
}

func (s *Store) Import(ctx context.Context, cp Checkpoint) (string, error) {
	return s.ImportAt(ctx, cp, "")
}

var (
	ErrInvalidCheckpoint   = errors.New("not an Ada checkpoint")
	ErrCheckpointSessionID = errors.New("checkpoint has no session id")
)

func (s *Store) ImportAt(ctx context.Context, cp Checkpoint, cwd string) (string, error) {
	if cp.Format != checkpointFormat || cp.Version != checkpointVersion {
		return "", ErrInvalidCheckpoint
	}
	if cp.Session.Session.ID == "" {
		return "", ErrCheckpointSessionID
	}
	data := append([]CheckpointSession{cp.Session}, cp.Children...)
	if err := checkCheckpointSessions(data); err != nil {
		return "", err
	}
	// The exported session may have been a child in a different store.
	data[0].Session.ParentSession = ""
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// Ada's store has an event-parent foreign key. A checkpoint can list a child first.
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return "", err
	}
	imported := make([]CheckpointSession, 0, len(data))
	for i, d := range data {
		v := d.Session
		v.originalCWD = nil
		if cwd != "" {
			v.CWD = cwd
		}
		// Ada creates local session records when it imports a checkpoint.
		v.Created = time.Now().UnixNano()
		inserted, err := s.insertSession(ctx, tx, v, true)
		if err != nil {
			return "", err
		}
		if !inserted {
			if i == 0 {
				return "", errors.New("that session already exists in this store")
			}
			continue
		}
		imported = append(imported, d)
	}
	// The bundle can supply snapshots for sub-agents already in this store.
	for hash, encoded := range cp.Blobs {
		if raw, valid := checkpointBlob(hash, encoded); valid {
			if err := putSnapshot(ctx, tx, hash, raw); err != nil {
				return "", err
			}
		}
	}
	eventParents := make(map[string]string)
	for _, d := range imported {
		for _, e := range d.Events {
			if e.Session == "" {
				e.Session = d.Session.ID
			}
			if e.ID == "" {
				return "", errors.New("missing checkpoint event ID")
			}
			if e.Session != d.Session.ID || !json.Valid(e.Payload) {
				return "", errors.New("invalid checkpoint event")
			}
			e.Payload, err = canonicalJSONPayload(e.Payload)
			if err != nil {
				return "", err
			}
			inserted, err := s.insertEvent(ctx, tx, e, true)
			if err != nil {
				return "", err
			}
			// A repeated ID keeps its stored parent. Only newly inserted events can introduce a cycle.
			if inserted {
				eventParents[e.ID] = e.Parent
			}
		}
	}
	if err := checkCheckpointCycles(eventParents); err != nil {
		return "", err
	}
	// A fork's head can refer to a later import. Its stored events must already have their parents.
	for _, d := range imported {
		var orphaned bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM events AS child
			WHERE child.session_id=? AND child.parent_id<>''
				AND NOT EXISTS (SELECT 1 FROM events AS parent WHERE parent.id=child.parent_id)
		)`, d.Session.ID).Scan(&orphaned)
		if err != nil {
			return "", err
		}
		if orphaned {
			return "", errors.New("checkpoint event references a missing parent")
		}
	}
	return cp.Session.Session.ID, tx.Commit()
}

func checkCheckpointSessions(data []CheckpointSession) error {
	sessions := make(map[string]string, len(data))
	for _, d := range data {
		if _, ok := sessions[d.Session.ID]; ok || d.Session.ID == "" {
			return errors.New("duplicate or missing checkpoint session ID")
		}
		sessions[d.Session.ID] = d.Session.ParentSession
	}
	return checkCheckpointCycles(sessions)
}

func checkCheckpointCycles(parents map[string]string) error {
	done := map[string]bool{}
	for id := range parents {
		current := map[string]bool{}
		for id != "" && !done[id] {
			if current[id] {
				return errors.New("checkpoint contains a session or event cycle")
			}
			current[id] = true
			id = parents[id]
		}
		for id := range current {
			done[id] = true
		}
	}
	return nil
}

func writeJSONFile(name string, v any) error {
	p, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(name, append(p, '\n'), os.FileMode(0600))
}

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
