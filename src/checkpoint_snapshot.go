package ada

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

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
