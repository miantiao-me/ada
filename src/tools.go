package ada

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/miantiao-me/ada/src/wire"
)

type Change struct {
	Path          string  `json:"path"`
	Rel           *string `json:"rel,omitempty"`
	Before        []byte  `json:"before"`
	After         []byte  `json:"after"`
	Existed       bool    `json:"existed"`
	Deleted       bool    `json:"deleted,omitempty"`
	MissingBefore string  `json:"missing_before,omitempty"`
	MissingAfter  string  `json:"missing_after,omitempty"`
}

type backgroundStart func(yield func())

type ToolResult struct {
	Media           []wire.Block `json:"-"`
	Content         string       `json:"content"`
	IsError         bool         `json:"is_error"`
	Change          *Change      `json:"-"`
	Child           string       `json:"child,omitempty"`
	files           []checkpointChange
	note            string
	source          string
	usage           wire.Object
	startBackground backgroundStart
	replayed        bool
	rejected        bool
}

type toolResultEvent struct {
	ToolResult
	ID          string
	Nested      bool
	Images      []wire.Attachment
	Attachments []wire.Attachment
}

func decodeStoredToolResult(raw []byte) (toolResultEvent, bool) {
	var payload wire.Object
	if !decodeStoredEvent(raw, &payload) || payload == nil {
		return toolResultEvent{}, false
	}
	return storedToolResult(payload), true
}

func storedToolResult(payload wire.Object) toolResultEvent {
	result := toolResultEvent{
		ID:     wire.Str(payload["tool_use_id"]),
		Nested: payload["nested"] == true,
		ToolResult: ToolResult{
			Content: wire.Str(payload["content"]),
			IsError: payload["is_error"] == true,
			Child:   wire.Str(payload["child"]),
		},
	}
	result.Images = decodeStoredAttachments(wire.Arr(payload["images"]))
	result.Attachments = decodeStoredAttachments(wire.Arr(payload["attachments"]))
	return result
}

func decodeStoredAttachments(items []any) []wire.Attachment {
	var attachments []wire.Attachment
	for _, item := range items {
		fields := wire.Obj(item)
		mimeType, data := wire.Str(fields["media_type"]), wire.Str(fields["data"])
		if mimeType != "" && data != "" {
			attachments = append(attachments, wire.Attachment{MediaType: mimeType, Data: data, Name: wire.Str(fields["name"])})
		}
	}
	return attachments
}

func (r toolResultEvent) message() wire.Block {
	return wire.Block{Type: "tool_result", ToolID: r.ID, Content: escapeStoredTaint(r.Content), IsError: r.IsError,
		Images: r.Images, Attachments: r.Attachments}
}

func (r ToolResult) message(id, name string) wire.Block {
	return wire.ToolResultBlock(id, r.framed(name), r.IsError, r.Media)
}

func (r ToolResult) tainted(name string) bool {
	switch name {
	case "write", "edit", "bash_kill", "tool_search":
		return r.source != ""
	default:
		return true
	}
}

func (r ToolResult) framed(name string) string {
	if r.replayed {
		return r.Content
	}
	text := r.Content
	tainted := r.tainted(name)
	if r.source != "" {
		name = r.source
	}
	if tainted && !r.rejected {
		text = taint(name, text)
	}
	return r.withNote(text)
}

func (r ToolResult) withNote(text string) string {
	if r.note != "" {
		text += "\n" + r.note
	}
	return text
}

func failure(err error) ToolResult {
	_, denied := err.(approvalFailure)
	return ToolResult{Content: err.Error(), IsError: true, rejected: denied}
}

func toolRejected(reason string) ToolResult {
	return ToolResult{Content: reason, IsError: true, rejected: true}
}

func schema(required []string, props map[string]string) wire.Object {
	out := wire.Object{}
	for k, t := range props {
		property := wire.Object{"type": t}
		if t == "array" {
			property["items"] = wire.Object{"type": "string"}
		}
		out[k] = property
	}
	if required == nil {
		required = []string{}
	}
	return wire.Object{"type": "object", "properties": out, "required": required}
}
func tool(name, desc string, required []string, props map[string]string) wire.Tool {
	return wire.Tool{Name: name, Description: desc, Schema: schema(required, props)}
}

func toolFields(t wire.Tool, fields map[string]wire.Object) wire.Tool {
	properties := wire.Obj(t.Schema["properties"])
	for name, details := range fields {
		property := wire.Obj(properties[name])
		for key, value := range details {
			property[key] = value
		}
	}
	return t
}

var builtinTools = []wire.Tool{
	tool("read", "Read a text file (returns numbered lines), view an image, PDF or audio file, or list a directory. Use offset/limit (1-based lines) for large files.", []string{"path"}, map[string]string{"path": "string", "offset": "integer", "limit": "integer"}),
	tool("write", "Create or overwrite a file with the given content. Parent directories are created.", []string{"path", "content"}, map[string]string{"path": "string", "content": "string"}),
	tool("edit", "Replace an exact string in a file. old_string must match exactly once unless replace_all is true. Read the file first.", []string{"path", "old_string", "new_string"}, map[string]string{"path": "string", "old_string": "string", "new_string": "string", "replace_all": "boolean"}),
	toolFields(tool("bash", "Run a shell command in the workspace. Returns combined stdout/stderr and the exit code. When the OS sandbox is on (see <env>), writes are limited to the workspace and temp dirs: list any other existing directory the command must write to in write_paths (the call is then reviewed like a write there). Set run_in_background for servers and watchers: it returns a shell id at once; read its output with bash_output and stop it with bash_kill.", []string{"command"}, map[string]string{
		"command": "string", "write_paths": "array", "run_in_background": "boolean", "timeout_ms": "integer",
	}), map[string]wire.Object{"write_paths": {"description": "directories outside the workspace the command writes to"}}),
	toolFields(tool("grep", "Search file contents with a regex (Rust syntax). Respects .gitignore, skips binary files.", []string{"pattern"}, map[string]string{
		"pattern": "string", "path": "string", "glob": "string", "type": "string", "output_mode": "string",
		"case_insensitive": "boolean", "context": "integer", "multiline": "boolean", "head_limit": "integer", "offset": "integer",
	}), map[string]wire.Object{
		"glob":        {"description": "file filter, e.g. *.zig or src/**/*.ts"},
		"type":        {"description": "file type: zig, c, rust, go, py, js, ts, md, ..."},
		"output_mode": {"enum": []string{"files_with_matches", "content", "count"}},
	}),
	tool("glob", "Find files by glob, newest first: ** spans directories, {a,b} alternates (e.g. **/*.zig). Respects .gitignore.", []string{"pattern"}, map[string]string{"pattern": "string", "path": "string"}),
	toolFields(tool("agent", "Delegate a self-contained task to a sub-agent (sees only `task`, returns one report; parallel within a turn). Use for broad searches or independent work; do small lookups yourself. Parallel writers need disjoint files or isolation \"worktree\". background reports arrive later. Follow up: {to, task} or {to, stop: true}.", []string{"task"}, map[string]string{
		"type": "string", "task": "string", "description": "string", "background": "boolean", "to": "string",
		"stop": "boolean", "isolation": "string", "context": "string", "effort": "string", "output_schema": "object",
	}), map[string]wire.Object{
		"description":   {"description": "3-6 words for the user"},
		"task":          {"description": "complete instructions: goal, paths, constraints, what to report"},
		"effort":        {"enum": effortLevels},
		"context":       {"enum": []string{"fresh", "fork"}, "description": "fork: start from this whole conversation"},
		"isolation":     {"enum": []string{"none", "worktree"}},
		"output_schema": {"description": "JSON Schema for a structured report"},
	}),
	toolFields(tool("tool_search", "Find more tools: web_fetch and web_search, plugin and MCP tools are not loaded up front. Returns matching tools; they become callable on your next turn.", []string{"query"}, map[string]string{
		"query": "string", "limit": "integer",
	}), map[string]wire.Object{"query": {"description": "keywords, e.g. 'github issues' or 'database query'"}}),
	toolFields(tool("codemode", "", []string{"code"}, map[string]string{"code": "string"}), map[string]wire.Object{
		"code": {"description": "body of an async function"},
	}),
}
var deferredTools = slices.Concat(shellTools, webTools, []wire.Tool{
	tool("history_search", "Search earlier messages and results on the current branch, including before compaction. Pass query or an event id and byte offset.", nil, map[string]string{"query": "string", "id": "string", "offset": "integer"}),
	{
		Name:        "list_mcp_resources",
		Description: "List the resources (files, records, docs) that MCP servers expose. Read one with read_mcp_resource.",
		Schema: wire.Object{"type": "object", "properties": wire.Object{
			"server": wire.Object{"type": "string", "description": "one server (default: all)"},
		}},
	},
	tool("read_mcp_resource", "Read a resource from an MCP server by URI (see list_mcp_resources).", []string{"server", "uri"}, map[string]string{"server": "string", "uri": "string"}),
})

func (k *Kernel) dispatch(ctx context.Context, s Scope, b wire.Block) ToolResult {
	a := b.Input
	p := wire.Str(a["path"])
	pluginScope := s.withPluginSnapshot()
	if s.host != nil && s.host.defs[b.Name].Name != "" {
		if err := checkOutput(s.host.validators[b.Name], wire.JSON(a)); err != nil {
			return toolRejected("invalid host tool input: " + err.Error())
		}
		if err := k.authorize(ctx, s, b.Name, wire.JSON(a), "", "", true); err != nil {
			return failure(err)
		}
		return s.host.call(ctx, s.Session.ID, b)
	}
	if isMCPResourceTool(b.Name) {
		if plugin := k.plugin(pluginScope, b.Name); plugin != nil {
			return k.callPlugin(ctx, pluginScope, b, plugin)
		}
	}
	switch b.Name {
	case "read", "write", "edit":
		if p == "" && b.Name == "read" {
			return failure(errors.New("path is required"))
		}
		path, err := s.Config.env.resolveFileToolPath(s.Session.CWD, p, b.Name)
		if b.Name == "edit" || b.Name == "write" {
			return k.changeFile(ctx, s, b, path, err)
		}
		if err != nil {
			return failure(err)
		}
		if err = k.authorize(ctx, s, b.Name, p, path.resolved, "", false); err != nil {
			return failure(err)
		}
		_, warning := s.discoverInstructions(path.resolved)
		result := s.readFile(path.resolved, p, a)
		if warning != "" {
			result.note = strings.TrimSpace(result.note + "\n" + warning)
		}
		return result
	case "glob", "grep":
		path, err := s.Config.env.resolvePath(s.Session.CWD, p)
		if err != nil {
			return searchError(b.Name, a, err)
		}
		if err = k.authorize(ctx, s, b.Name, p, path, "", false); err != nil {
			return failure(err)
		}
		_, warning := s.discoverInstructions(path)
		search := globTool
		if b.Name == "grep" {
			search = grepTool
		}
		result := search(ctx, s, path, a)
		if warning != "" {
			result.note = strings.TrimSpace(result.note + "\n" + warning)
		}
		return result
	case "bash":
		cmd := wire.Str(a["command"])
		extra, err := s.extraWriteRoots(wire.Arr(a["write_paths"]))
		if err != nil {
			return failure(err)
		}
		if err = k.authorize(ctx, s, b.Name, cmd, "", "", true, extra...); err != nil {
			return failure(err)
		}
		timeout := wire.IntOr(a["timeout_ms"], int64(s.Config.BashTimeout))
		return k.bash(ctx, s, cmd, extra, int(min(max(timeout, 1000), 1_800_000)), a["run_in_background"] == true)
	case "bash_output", "bash_kill":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["id"])); err != nil {
			return failure(err)
		}
		return k.background(ctx, s, b.Name, a)
	case "web_fetch":
		return k.webFetch(ctx, s, a)
	case "web_search":
		return k.webSearch(ctx, s, a)
	case "read_mcp_resource":
		server, uri := wire.Str(a["server"]), wire.Str(a["uri"])
		if err := k.authorizeMeta(ctx, s, b.Name, server+" "+uri); err != nil {
			return failure(err)
		}
		result, err := k.readMCPResource(ctx, s, server, uri)
		if err != nil {
			return failure(err)
		}
		return result
	case "list_mcp_resources":
		server := wire.Str(a["server"])
		if err := k.authorizeMeta(ctx, s, b.Name, server); err != nil {
			return failure(err)
		}
		return k.listMCPResources(ctx, s, server)
	case "history_search":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["query"])); err != nil {
			return failure(err)
		}
		return k.searchHistory(s, a)
	case "tool_search":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["query"])); err != nil {
			return failure(err)
		}
		return k.searchTools(ctx, s, a)
	case "codemode":
		return k.codeMode(ctx, s, wire.Str(a["code"]))
	case "agent":
		if err := k.authorizeMeta(ctx, s, b.Name, ToolPreview(b)); err != nil {
			return failure(err)
		}
		if s.toolOrigin() == "codemode" && wire.Str(a["to"]) == "" {
			return failure(errors.New("sub-agents can only be started by the agent loop or a plugin, not from codemode"))
		}
		if s.Session.ID == "" {
			return failure(errors.New("ada.agents.spawn needs the session_id of a running session"))
		}
		return k.agent(ctx, s, b)
	}
	if plugin := k.plugin(pluginScope, b.Name); plugin != nil {
		return k.callPlugin(ctx, pluginScope, b, plugin)
	}
	if strings.HasPrefix(b.Name, "mcp__") {
		return k.callMCP(ctx, s, b)
	}
	return unknownTool(b.Name)
}

const maxFileSnapshot = 16 << 20
const maxEditBytes = 256 << 20
const maxApprovalFileBytes = 8 << 20

type fileToolPath struct {
	resolved string
	recorded string
}

func (env environment) resolveFileToolPath(cwd, label, tool string) (fileToolPath, error) {
	path, err := env.resolvePath(cwd, label)
	if err == nil {
		return fileToolPath{resolved: path, recorded: path}, nil
	}
	if link, ok := errors.AsType[danglingSymlinkError](err); ok {
		if tool != "write" {
			return fileToolPath{}, FileError("read", label, os.ErrNotExist)
		}
		if link.hasChild {
			return fileToolPath{}, fileParentError(label, syscall.ENOTDIR)
		}
		parent, err := env.resolvePath(cwd, filepath.Dir(link.path))
		if err != nil {
			return fileToolPath{}, FileError("write", label, err)
		}
		alias := filepath.Join(parent, filepath.Base(link.path))
		path, err = env.resolveDanglingTarget(alias)
		if err != nil {
			return fileToolPath{}, FileError("write", label, err)
		}
		// Ada records a dangling alias even when the write creates its target.
		return fileToolPath{resolved: path, recorded: alias}, nil
	}
	if tool == "write" {
		if errors.Is(err, syscall.ENOTDIR) {
			return fileToolPath{}, fileParentError(label, err)
		}
		return fileToolPath{}, FileError("write", label, err)
	}
	// Ada's macOS read stat reports an invalid path component as missing.
	if tool == "read" && runtime.GOOS == "darwin" && errors.Is(err, syscall.ENOTDIR) {
		err = os.ErrNotExist
	}
	return fileToolPath{}, FileError("read", label, err)
}

func (env environment) resolveDanglingTarget(link string) (string, error) {
	for range 255 {
		target, err := os.Readlink(link)
		if err != nil {
			return "", err
		}
		dir, name := filepath.Split(target)
		if name == "" {
			if runtime.GOOS == "linux" {
				return "", syscall.EISDIR
			}
			return "", os.ErrNotExist
		}
		if !filepath.IsAbs(target) {
			if filepath.VolumeName(target) != "" {
				return "", os.ErrNotExist
			}
			if os.IsPathSeparator(target[0]) {
				dir = filepath.VolumeName(link) + dir
			} else {
				// Resolve the parent before interpreting any '..' in the link target.
				dir = filepath.Dir(link) + string(filepath.Separator) + dir
			}
		}
		parent, err := ResolveExistingPath(dir)
		if err != nil {
			return "", err
		}
		path, err := env.resolvePath(parent, filepath.Join(parent, name))
		if next, ok := errors.AsType[danglingSymlinkError](err); ok && !next.hasChild {
			link = next.path
			continue
		}
		return path, err
	}
	return "", syscall.ELOOP
}

// Approval can name a target that cannot be opened, but this path must not be used for the write.
func (env environment) fileApprovalPath(cwd, label string) string {
	path := env.absoluteFilePath(cwd, label)
	for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(parent) {
		if resolved, err := env.resolvePath(cwd, parent); err == nil {
			rel, _ := filepath.Rel(parent, path)
			return filepath.Join(resolved, rel)
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	return path
}

func (k *Kernel) changeFile(ctx context.Context, s Scope, b wire.Block, file fileToolPath, pathErr error) ToolResult {
	a := b.Input
	label := wire.Str(a["path"])
	editing := b.Name == "edit"
	path := file.resolved
	if pathErr != nil {
		path = s.Config.env.fileApprovalPath(s.Session.CWD, label)
	}
	if s.Config.env.protectedWorkspacePath(s.Session.CWD, path) {
		return failure(fmt.Errorf("writing %s is blocked by policy (credential store)", path))
	}
	if label == "" {
		pathErr = errors.New("path is required")
	}

	content, hasContent := a["content"].(string)
	after := []byte(content)
	var info os.FileInfo
	var before []byte
	var fileErr error
	if pathErr == nil {
		info, before, fileErr = fileBeforeChange(path, label, editing, s.Approve != nil, len(after))
	}
	exists := info != nil
	loaded := before != nil
	var message string
	prepareErr := pathErr
	if prepareErr == nil {
		switch {
		case !editing && !hasContent:
			prepareErr = errors.New("content (string) is required")
		case fileErr != nil:
			prepareErr = fileErr
		case editing:
			after, message, prepareErr = applyEdit(before, label, wire.Str(a["old_string"]), wire.Str(a["new_string"]), a["replace_all"] == true)
		}
	}

	snapshot := (!exists || loaded) && len(before) <= maxFileSnapshot && len(after) <= maxFileSnapshot
	previewPath := searchLabel(s.Session.approvalCWD(), path)
	if previewPath == "." {
		previewPath = filepath.ToSlash(path)
	}
	approvalLabel := label
	relativeCWD := s.Session.relativeWorkspacePath()
	if relativeCWD != "" {
		approvalLabel = previewPath
	}
	diff := ""
	if s.Approve != nil {
		if file.recorded != "" && file.recorded != path {
			previewPath = searchLabel(s.Session.approvalCWD(), file.recorded)
		}
		preview := loaded && fileErr == nil && len(before) < maxApprovalFileBytes
		if preview && (!editing || prepareErr == nil) {
			diff = approvalDiff(previewPath, before, after, true)
		} else if !editing {
			diff = approvalDiff(previewPath, nil, after, false)
		}
	}
	roots := canonicalFileRoots(s.Session.CWD, s.Config.WriteRoots)
	var aliases []string
	if exists && info.Mode().IsRegular() {
		aliases = findHardLinks(ctx, path, info, roots, func(alias string) bool {
			return !s.Config.env.protectedWorkspacePath(s.Session.CWD, alias)
		})
	}
	reviewRoots := roots
	if relativeCWD != "" && len(s.Config.WriteRoots) > 0 && s.Config.WriteRoots[0] == s.Session.CWD {
		// Ada resolves the recorded relative root from the session directory when reviewing a write.
		reviewRoots = canonicalFileRoots(s.Session.CWD, append([]string{relativeCWD}, s.Config.WriteRoots[1:]...))
	}
	risky := fileWriteRisk(reviewRoots, path) || slices.ContainsFunc(aliases, func(alias string) bool { return fileWriteRisk(reviewRoots, alias) })
	if err := k.authorizeTool(ctx, s, b.Name, approvalLabel, path, diff, false, risky, aliases); err != nil {
		return failure(err)
	}
	if prepareErr != nil {
		return failure(prepareErr)
	}
	found, warning := s.discoverInstructions(path)
	if warning != "" {
		return toolRejected("No changes made. " + warning)
	}
	if found {
		return toolRejected("No changes made. Review the new directory AGENTS.md instructions, then issue the change again if appropriate.")
	}
	k.files.Lock()
	defer k.files.Unlock()
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	if current, err := s.Config.env.resolveFileToolPath(s.Session.CWD, label, b.Name); err != nil || current != file {
		return failure(errors.New("target changed before update"))
	}
	current, err := os.Stat(path)
	if exists && (err != nil || !sameFileVersion(info, current)) ||
		!exists && !errors.Is(err, os.ErrNotExist) {
		return failure(errors.New("file changed before update"))
	}
	if loaded {
		now, err := readFileLimited(path, int64(len(before)))
		if err != nil || !bytes.Equal(now, before) {
			return failure(errors.New("file changed before update"))
		}
	}
	if exists {
		err = replaceWorkspaceFile(path, current, aliases, before, after, loaded)
	} else {
		err = createWorkspaceFile(path, after)
	}
	if err != nil {
		if step, ok := errors.AsType[*os.PathError](err); !editing && ok && step.Op == "mkdir" {
			return failure(fileParentError(label, err))
		}
		return fileError("write", label, err)
	}
	if !editing {
		action := "Created"
		if exists {
			action = "Overwrote"
		}
		message = fmt.Sprintf("%s %s (%d bytes, %d lines)", action, label, len(after), bytes.Count(after, []byte{'\n'})+1)
	}
	result := ToolResult{Content: message}
	if snapshot && Redact(string(before)) == string(before) && Redact(string(after)) == string(after) {
		result.Change = &Change{Path: file.recorded, Before: before, After: after, Existed: exists}
	}
	return result
}

func fileBeforeChange(path, label string, editing, approvals bool, newSize int) (os.FileInfo, []byte, error) {
	verb, limit := "write", int64(maxFileSnapshot)
	if editing {
		verb, limit = "read", maxEditBytes
	}
	info, err := os.Stat(path)
	if !editing && errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	switch {
	case err != nil:
		return nil, nil, FileError(verb, label, err)
	case info.IsDir():
		return info, nil, FileError(verb, label, syscall.EISDIR)
	case !info.Mode().IsRegular():
		return info, nil, FileError(verb, label, errors.New("target must be a regular file"))
	}
	snapshot := info.Size() <= maxFileSnapshot && newSize <= maxFileSnapshot
	preview := approvals && info.Size() < maxApprovalFileBytes
	if !editing && !snapshot && !preview {
		return info, nil, nil
	}
	// Ada's limited file reader rejects a file whose size equals the limit.
	before, err := readFileLimited(path, limit-1)
	if err != nil {
		if !editing && !snapshot {
			return info, nil, nil
		}
		return info, nil, FileError(verb, label, err)
	}
	return info, before, nil
}

func createWorkspaceFile(path string, data []byte) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0777); err != nil {
		return err
	}
	// Stage in a private directory so the kernel can apply the process umask to the file.
	dir, err := os.MkdirTemp(parent, ".ada-*")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	file := filepath.Join(dir, "file")
	defer os.Remove(file)
	if err := os.WriteFile(file, data, 0666); err != nil {
		return err
	}
	return os.Rename(file, path)
}

var errFileTooBig = errors.New("FileTooBig")
var errStreamTooLong = errors.New("StreamTooLong")

func readFileLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	}
	if info.Size() > limit {
		return nil, errFileTooBig
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, errFileTooBig
	}
	return data, err
}

func applyEdit(before []byte, label, old, replacement string, all bool) ([]byte, string, error) {
	if old == "" {
		return nil, "", errors.New("old_string must not be empty (use write to create files)")
	}
	if old == replacement {
		return nil, "", errors.New("old_string and new_string are identical")
	}
	oldBytes := []byte(old)
	first := bytes.Index(before, oldBytes)
	if first < 0 {
		return nil, "", fmt.Errorf("old_string not found in %s. Read the file and copy the exact text, including whitespace", label)
	}
	n := 1 + bytes.Count(before[first+len(oldBytes):], oldBytes)
	if n > 1 && !all {
		return nil, "", fmt.Errorf("old_string matches %d places in %s; add surrounding context to make it unique or set replace_all", n, label)
	}
	line := 1 + bytes.Count(before[:first], []byte{'\n'})
	replacements := "replacement"
	if n > 1 {
		replacements += "s"
	}
	return bytes.Replace(before, oldBytes, []byte(replacement), n),
		fmt.Sprintf("Edited %s: %d %s (first at line %d)", label, n, replacements, line), nil
}

func fileError(action, label string, err error) ToolResult {
	return failure(FileError(action, label, err))
}

func fileParentError(label string, err error) error {
	// On Windows ENOTDIR shares the system error code for a missing path.
	if errors.Is(err, syscall.ENOTDIR) {
		err = errors.New("NotDir")
	}
	return FileError("create parent of", label, err)
}

func FileError(action, label string, err error) error {
	return fmt.Errorf("cannot %s %s: %w", action, label, FileErrorReason(err))
}

func FileErrorReason(err error) error {
	switch {
	case errors.Is(err, errFileTooBig):
		return errStreamTooLong
	case errors.Is(err, os.ErrNotExist):
		return errors.New("FileNotFound")
	case errors.Is(err, os.ErrPermission):
		return errors.New("AccessDenied")
	case errors.Is(err, syscall.ENOTDIR):
		return errors.New("NotDir")
	case errors.Is(err, syscall.EISDIR):
		return errors.New("IsDir")
	case errors.Is(err, syscall.ENAMETOOLONG):
		return errors.New("NameTooLong")
	case errors.Is(err, syscall.ELOOP), err != nil && err.Error() == "EvalSymlinks: too many links":
		return errors.New("SymLinkLoop")
	case errors.Is(err, syscall.EROFS):
		return errors.New("ReadOnlyFileSystem")
	case errors.Is(err, syscall.ENOSPC):
		return errors.New("NoSpaceLeft")
	}
	return err
}

func (env environment) readPath(cwd, path, label string, offset, limit int) ToolResult {
	info, err := os.Stat(path)
	if err != nil {
		return fileError("read", label, err)
	}
	if info.IsDir() {
		items, err := os.ReadDir(path)
		if err != nil {
			return fileError("list", label, err)
		}
		names := make([]string, 0, len(items))
		for _, e := range items {
			entry := filepath.Join(path, e.Name())
			if env.protectedWorkspacePath(cwd, entry) {
				continue
			}
			mode, err := directoryEntryMode(entry, e)
			if err != nil {
				continue
			}
			if mode&os.ModeSymlink != 0 {
				if target, err := ResolveExistingPath(entry); err == nil && env.protectedWorkspacePath(cwd, target) {
					continue
				}
			}
			name := e.Name()
			if mode.IsDir() {
				name += "/"
			}
			names = append(names, name)
		}
		slices.Sort(names)
		var out strings.Builder
		for _, name := range names {
			out.WriteString(name + "\n")
		}
		return ToolResult{Content: out.String()}
	}
	if !info.Mode().IsRegular() {
		return fileError("read", label, errors.New("path is not a regular file"))
	}
	f, err := os.Open(path)
	if err != nil {
		return fileError("read", label, err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, mediaProbeBytes)
	if result, handled := readMedia(r, info.Size(), label); handled {
		return result
	}
	text, err := readText(r, offset, limit)
	if err != nil {
		return fileError("read", label, err)
	}
	return ToolResult{Content: text}
}

func readText(r io.Reader, offset, limit int) (string, error) {
	const lineLimit = 2000
	const readBudget = maxToolOutput - 1024
	offset = max(offset, 1)
	if limit <= 0 {
		limit = 2000
	}
	var out strings.Builder
	total, shown := 0, 0
	outputDone := false
	writeLine := func(line []byte) {
		total++
		if outputDone || total < offset {
			return
		}
		line = bytes.TrimRight(line, "\r")
		more := ""
		if len(line) > lineLimit {
			n := lineLimit
			for n > 0 && line[n]&0xc0 == 0x80 {
				n--
			}
			line, more = line[:n], "… [line truncated]"
		}
		if shown > 0 && out.Len()+len(line)+32 > readBudget {
			outputDone = true
			return
		}
		fmt.Fprintf(&out, "%6d\t%s%s\n", total, line, more)
		shown++
		outputDone = shown == limit
	}
	var chunk [64 << 10]byte
	prefix := make([]byte, 0, 2048)
	newline := []byte{'\n'}
	unterminated := false
	for size := mediaProbeBytes; ; size = len(chunk) {
		n, err := io.ReadFull(r, chunk[:size])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return "", err
		}
		if n == 0 {
			break
		}
		unterminated = chunk[n-1] != '\n'
		for data := chunk[:n]; len(data) > 0; {
			if outputDone {
				total += bytes.Count(data, newline)
				break
			}
			line, rest, complete := bytes.Cut(data, newline)
			// Ada retains only a prefix of lines that cross its probe or stream chunks.
			if !complete || len(prefix) != 0 {
				prefix = append(prefix, line[:min(len(line), cap(prefix)-len(prefix))]...)
				line = prefix
			}
			if !complete {
				break
			}
			writeLine(line)
			prefix = prefix[:0]
			data = rest
		}
		if err != nil {
			break
		}
	}
	if unterminated {
		writeLine(prefix)
	}
	if offset-1 < total-shown {
		fmt.Fprintf(&out, "[showing lines %d-%d of %d; continue with offset=%d]\n", offset, offset+shown-1, total, offset+shown)
	}
	if total == 0 {
		out.WriteString("[empty file]\n")
	}
	return out.String(), nil
}
