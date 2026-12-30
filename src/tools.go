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
	"time"
	"unicode/utf8"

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
	structured      bool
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
	return r.source != "" || !official().byName[name].Access.Summary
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

func withToolTimeout(ctx context.Context, operation string, ms int) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, time.Duration(ms)*time.Millisecond, fmt.Errorf("%s timed out after %d ms", operation, ms))
}

func (k *Kernel) dispatch(ctx context.Context, s Scope, b wire.Block) ToolResult {
	a := b.Input
	pluginScope := s.withPluginSnapshot()
	if tool := s.host.lookup(b.Name); tool != nil {
		input := wire.JSON(a)
		if err := checkOutput(tool.validator, input); err != nil {
			return toolRejected("invalid host tool input: " + err.Error())
		}
		if err := k.authorize(ctx, s, b.Name, input, "", "", true); err != nil {
			return failure(err)
		}
		ctx, cancel := withToolTimeout(ctx, "host tool", s.Config.HostToolTimeout)
		defer cancel()
		return s.host.call(ctx, s.Session.ID, b)
	}
	if plugin := k.plugin(pluginScope, b.Name); plugin != nil {
		return k.callPlugin(ctx, pluginScope, b, plugin)
	}
	if !builtinTool(b.Name) {
		if strings.HasPrefix(b.Name, "mcp__") {
			return k.callMCP(ctx, s, b)
		}
		return unknownTool(b.Name)
	}
	if !s.enabledTool(b.Name) {
		return unavailableTool(b.Name, s.Session.Agent)
	}
	op, args, err := planOperation(b, s.Config.BashTimeout)
	if err != nil {
		return failure(err)
	}
	b.Input = args
	return k.hostOperation(ctx, s, b, op)
}

func (k *Kernel) hostOperation(ctx context.Context, s Scope, b wire.Block, op string) ToolResult {
	a := b.Input
	p := wire.Str(a["path"])
	switch op {
	case "fs.read", "fs.write", "fs.transform":
		if p == "" && op == "fs.read" {
			return failure(errors.New("path is required"))
		}
		path, err := s.Config.env.resolveFileToolPath(s.Session.CWD, p, op)
		if op != "fs.read" {
			return k.changeFile(ctx, s, b, op, path, err)
		}
		if err != nil {
			return failure(err)
		}
		if err = k.authorize(ctx, s, b.Name, p, path.resolved, "", false); err != nil {
			return failure(err)
		}
		_, warning := s.discoverInstructions(path.resolved)
		var result ToolResult
		if name := wire.Str(a["skill"]); name != "" {
			if s.currentPlugin != nil || s.state == nil || a["offset"] != nil || a["limit"] != nil {
				return toolRejected("Load a skill with read using only path and skill.")
			}
			result = s.loadSkill(name, path.resolved)
		} else {
			// Only this read was approved. Keep Ask rules specific to directory
			// entries, including restrictions on aliases and symlink targets.
			if ask := s.Config.Permissions.Ask; len(ask) != 0 {
				call := permissionCall{tool: b.Name, arg: p, cwd: s.Session.CWD, path: path.resolved, env: s.Config.env}
				s.Config.Permissions.Ask = slices.DeleteFunc(slices.Clone(ask), func(rule string) bool {
					return call.matchingRule([]string{rule}, true) != ""
				})
			}
			result = s.readFile(ctx, path.resolved, p, a)
		}
		if warning != "" {
			result.note = strings.TrimSpace(result.note + "\n" + warning)
		}
		return result
	case "fs.list", "fs.search":
		path, err := s.Config.env.resolvePath(s.Session.CWD, p)
		if err != nil {
			return searchError(a, err)
		}
		if err = k.authorize(ctx, s, b.Name, p, path, "", false); err != nil {
			return failure(err)
		}
		_, warning := s.discoverInstructions(path)
		search := globTool
		if op == "fs.search" {
			search = grepTool
		}
		result := search(ctx, s, path, a)
		if warning != "" {
			result.note = strings.TrimSpace(result.note + "\n" + warning)
		}
		return result
	case "process.start":
		cmd := wire.Str(a["command"])
		extra, err := s.extraWriteRoots(wire.Arr(a["write_paths"]))
		if err != nil {
			return failure(err)
		}
		if err = k.authorize(ctx, s, b.Name, cmd, "", "", true, extra...); err != nil {
			return failure(err)
		}
		return k.bash(ctx, s, cmd, extra, wire.Int(a["timeout_ms"]), a["run_in_background"] == true)
	case "process.poll", "process.stop":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["id"])); err != nil {
			return failure(err)
		}
		return k.background(ctx, s, op, a)
	case "http.document":
		return k.webFetch(ctx, s, a)
	case "http.search":
		return k.webSearch(ctx, s, a)
	case "mcp.read":
		server, uri := wire.Str(a["server"]), wire.Str(a["uri"])
		if err := k.authorizeMeta(ctx, s, b.Name, server+" "+uri); err != nil {
			return failure(err)
		}
		return k.readMCPResource(ctx, s, server, uri)
	case "mcp.list":
		server := wire.Str(a["server"])
		if err := k.authorizeMeta(ctx, s, b.Name, server); err != nil {
			return failure(err)
		}
		return k.listMCPResources(ctx, s, server)
	case "user.ask", "task.wait", "agent.message":
		if err := k.authorizeMeta(ctx, s, b.Name, ToolPreview(b)); err != nil {
			return failure(err)
		}
		return k.interact(ctx, s, op, a)
	case "history.query":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["query"])); err != nil {
			return failure(err)
		}
		return k.searchHistory(s, a)
	case "tools.search":
		if err := k.authorizeMeta(ctx, s, b.Name, wire.Str(a["query"])); err != nil {
			return failure(err)
		}
		return k.searchTools(ctx, s, a)
	case "js.evaluate":
		return k.codeMode(ctx, s, wire.Str(a["code"]))
	case "agent.run":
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
	return unknownTool(b.Name)
}

const maxFileSnapshot = 16 << 20
const maxEditBytes = 256 << 20
const maxApprovalFileBytes = 8 << 20

type fileToolPath struct {
	resolved string
	recorded string
}

func (env environment) resolveFileToolPath(cwd, label, op string) (fileToolPath, error) {
	path, err := env.resolvePath(cwd, label)
	if err == nil {
		return fileToolPath{resolved: path, recorded: path}, nil
	}
	if link, ok := errors.AsType[danglingSymlinkError](err); ok {
		if op != "fs.write" {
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
	if op == "fs.write" {
		if errors.Is(err, syscall.ENOTDIR) {
			return fileToolPath{}, fileParentError(label, err)
		}
		return fileToolPath{}, FileError("write", label, err)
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

func (k *Kernel) changeFile(ctx context.Context, s Scope, b wire.Block, op string, file fileToolPath, pathErr error) ToolResult {
	a := b.Input
	label := wire.Str(a["path"])
	editing := op == "fs.transform"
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

	if err := ctx.Err(); err != nil {
		return failure(err)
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
			after, message, prepareErr = applyEdit(ctx, before, label, wire.Str(a["old_string"]), wire.Str(a["new_string"]), a["replace_all"] == true)
		}
	}

	if err := ctx.Err(); err != nil {
		return failure(err)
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
		// A small input can expand into millions of lines during replace_all.
		if preview && (!editing || prepareErr == nil && len(after) < maxApprovalFileBytes) {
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
	if current, err := s.Config.env.resolveFileToolPath(s.Session.CWD, label, op); err != nil || current != file {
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
	if err := ctx.Err(); err != nil {
		return failure(err)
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

func (env environment) readPath(cwd, path, label string) ToolResult {
	s := Scope{Session: Session{CWD: cwd}, Config: Config{env: env}}
	return s.readPage(context.Background(), path, label, 0, 0, maxToolOutput)
}

func (s Scope) readPage(ctx context.Context, path, label string, offset, limit, budget int) ToolResult {
	info, err := os.Stat(path)
	if err != nil {
		return fileError("read", label, err)
	}
	if info.IsDir() {
		items, err := os.ReadDir(path)
		if err != nil {
			return fileError("list", label, err)
		}
		protected := s.readGuard()
		blocked := func(p string) bool { return protected(p) || searchRuleBlocks(s, "read", p) }
		requested := s.Config.env.absoluteFilePath(s.Session.CWD, label)
		skipped := 0
		names := make([]string, 0, len(items))
		for _, e := range items {
			if err := ctx.Err(); err != nil {
				return failure(err)
			}
			entry := filepath.Join(path, e.Name())
			if blocked(entry) || requested != path && blocked(filepath.Join(requested, e.Name())) {
				skipped++
				continue
			}
			mode, err := directoryEntryMode(entry, e)
			if err != nil {
				continue
			}
			if mode&os.ModeSymlink != 0 {
				if target, err := ResolveExistingPath(entry); err == nil && blocked(canonicalFileSpelling(target)) {
					skipped++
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
		out.WriteString(searchNote(skipped))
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
	return s.readFilePage(ctx, f, info.Size(), label, offset, limit, budget)
}

func (s Scope) readFilePage(ctx context.Context, f io.Reader, size int64, label string, offset, limit, budget int) ToolResult {
	r := bufio.NewReaderSize(f, mediaProbeBytes)
	if result, handled := readMedia(r, size, label); handled {
		return result
	}
	text, err := readText(ctx, r, offset, limit, budget, s.redact)
	if err != nil {
		return fileError("read", label, err)
	}
	return ToolResult{Content: text}
}

func readText(ctx context.Context, r io.Reader, offset, limit, budget int, redact func(string) string) (string, error) {
	// Leave room for line numbers and the next offset, including on a one-line page.
	readBudget := min(maxToolOutput-1024, budget-96)
	lineLimit := min(2000, max(utf8.UTFMax, readBudget-32))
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
			// A credential clipped first may no longer match the output redactor.
			safe := redact(string(line))
			line = []byte(safe)
			if len(line) > lineLimit {
				line, more = line[:utf8Cut(safe, lineLimit)], "… [line truncated]"
			}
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
		if err := ctx.Err(); err != nil {
			return "", err
		}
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
		// Count the remaining lines only when the final chunk is already in hand.
		if outputDone && (total >= offset+shown || unterminated) {
			fmt.Fprintf(&out, "[showing lines %d-%d; continue with offset=%d]\n", offset, offset+shown-1, offset+shown)
			return out.String(), nil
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
