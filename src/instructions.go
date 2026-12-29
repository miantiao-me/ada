package ada

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const instructionLimit = 32 << 10
const directoryBudget = 128 << 10

type directoryInstruction struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Text   string `json:"text"`
}

// A tool in the same batch cannot assume that the model has seen another tool's discoveries.
type directoryInstructions struct {
	mu      sync.Mutex
	seen    map[string]string
	pending map[string]directoryInstruction
	bytes   int
}

func (d *directoryInstructions) queue(v directoryInstruction) {
	if d.pending == nil {
		d.pending = make(map[string]directoryInstruction)
	}
	d.pending[v.Path] = v
}

func (d *directoryInstructions) restore(path []Event) {
	start, _, _ := visibleContext(path)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen, d.pending, d.bytes = nil, nil, 0
	for _, e := range path[start:] {
		if e.Kind != "context" {
			continue
		}
		var v directoryInstruction
		if !decodeStoredEvent(e.Payload, &v) || v.Source != "agents-md" && v.Source != "skill" {
			continue
		}
		if d.seen == nil {
			d.seen = make(map[string]string)
		}
		d.seen[v.Path] = v.Text
		if v.Source == "agents-md" {
			d.bytes += max(0, len(v.Text)-len(instructionText(v.Path, "")))
		}
	}
}

func instructionText(name, body string) string {
	return fmt.Sprintf("Directory instructions for %q and its descendants. Existing permissions still apply.\n<agents-md path=%q>\n%s\n</agents-md>", filepath.Dir(name), name, body)
}

func (s Scope) discoverInstructions(target string) (bool, string) {
	if s.state == nil || s.Session.CWD == "" {
		return false, ""
	}
	cwd, err := ResolveExistingPath(s.Session.CWD)
	if err != nil {
		return false, ""
	}
	dir := filepath.Dir(target)
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		dir = target
	}
	rel, err := filepath.Rel(cwd, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return false, ""
	}
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return false, ""
	}
	defer root.Close()
	d := &s.state.instructions
	d.mu.Lock()
	defer d.mu.Unlock()
	found := false
	var warning string
	// Reserve space for the most specific rules first. Flush in parent-to-child order.
	for folder := rel; folder != "."; folder = filepath.Dir(folder) {
		name := filepath.Join(folder, "AGENTS.md")
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || s.Config.env.protectedWorkspacePath(cwd, filepath.Join(cwd, name)) {
			continue
		}
		call := permissionCall{tool: "read", arg: name, cwd: cwd, path: filepath.Join(cwd, name), env: s.Config.env}
		if decision, err := s.Config.Permissions.decide(call, permissionAllow); err != nil || decision != permissionAllow {
			continue
		}
		file, err := root.Open(name)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(file, instructionLimit+1))
		file.Close()
		if err != nil {
			continue
		}
		if len(data) > instructionLimit {
			if warning == "" {
				warning = fmt.Sprintf("%q exceeds the 32 KiB directory instruction limit. Ask the user to shorten it before editing.", name)
			}
			data = data[:instructionLimit]
		}
		body := s.redact(strings.ToValidUTF8(string(data), "�"))
		if d.seen[name] == instructionText(name, body) {
			continue
		}
		size := d.bytes - len(d.pending[name].Text) + len(body)
		if size > directoryBudget {
			if warning == "" {
				warning = fmt.Sprintf("Could not load %q within the 128 KiB directory instruction budget. Compact the conversation or shorten the instructions before editing.", name)
			}
			continue
		}
		d.bytes = size
		d.queue(directoryInstruction{"agents-md", name, body})
		found = true
	}
	return found, warning
}

func (k *Kernel) flushInstructions(ctx context.Context, s Scope) error {
	d := &s.state.instructions
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(d.pending)) {
		v := d.pending[name]
		if v.Source == "agents-md" {
			v.Text = instructionText(name, v.Text)
		}
		if _, err := k.Store.Append(ctx, s.Session.ID, "context", v, 0, 0, false); err != nil {
			return err
		}
	}
	d.pending = nil
	return nil
}
