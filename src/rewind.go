package ada

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type RewindResult struct {
	Head         string   `json:"head"`
	Restored     []string `json:"restored"`
	Conflicts    []string `json:"conflicts"`
	Failed       []string `json:"failed"`
	previousHead string
}

// Imported event IDs need not be safe to paste into a shell.
var rewindCommandID = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]{3,}$`)

func (r RewindResult) Summary(cwd string) string {
	paths := func(files []string) string {
		names := make([]string, 0, len(files))
		separators := "/"
		if runtime.GOOS == "windows" {
			separators = `/\`
		}
		base := strings.TrimRight(cwd, separators)
		for _, file := range files {
			if suffix, ok := strings.CutPrefix(file, base); cwd != "" && ok && len(suffix) > 1 && os.IsPathSeparator(suffix[0]) {
				file = suffix[1:]
			}
			names = append(names, file)
		}
		return strings.Join(names, " ")
	}
	word := func(n int) string {
		if n == 1 {
			return "file"
		}
		return "files"
	}
	var parts []string
	if n := len(r.Restored); n > 0 {
		parts = append(parts, fmt.Sprintf("restored %d %s: %s", n, word(n), paths(r.Restored)))
	}
	if n := len(r.Conflicts); n > 0 {
		parts = append(parts, fmt.Sprintf("left %d %s alone (changed since Ada wrote them): %s", n, word(n), paths(r.Conflicts)))
	}
	if len(r.Failed) > 0 {
		parts = append(parts, "could not restore: "+paths(r.Failed))
	}
	return strings.Join(parts, "; ")
}

// RetryHint describes the extra history move needed after a partial rewind.
func (r RewindResult) RetryHint(command string) string {
	if len(r.Conflicts) == 0 || !rewindCommandID.MatchString(r.previousHead) || !rewindCommandID.MatchString(r.Head) {
		return ""
	}
	return fmt.Sprintf("The conversation has moved. To overwrite your edits, run `%s %s --no-files` first, then `%s %s --force`.", command, r.previousHead, command, r.Head)
}

func (k *Kernel) Rewind(sid, id string, files, force bool) (RewindResult, error) {
	r := RewindResult{Head: id, Restored: []string{}, Conflicts: []string{}, Failed: []string{}}
	s, err := k.Store.Session(sid)
	if err != nil {
		return r, err
	}
	if k.Store.readOnly {
		return r, errors.New("attempt to write a readonly database")
	}
	k.mu.Lock()
	if k.sessionBusyLocked(s.ID, Prompt{allowQueuedSubagent: true}) || k.ctx.Err() != nil {
		k.mu.Unlock()
		return r, ErrBusy
	}
	unlock, err := k.Store.lockSession(s.ID)
	if err != nil {
		k.mu.Unlock()
		return r, err
	}
	done := make(chan struct{})
	k.rewinds[s.ID] = done
	k.wg.Add(1)
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.rewinds, s.ID)
		unlock()
		k.advanceSessionLocked(s.ID, nil)
		if child := k.agentJobs[s.ID]; child != nil && child.state == agentQueued {
			k.scheduleAgentsLocked(nil, nil)
		}
		close(done)
		k.mu.Unlock()
		k.wg.Done()
	}()
	if id != "" {
		e, err := k.Store.ResolveEvent(id)
		if err != nil {
			return r, err
		}
		if e.Session != s.ID {
			return r, ErrNotFound
		}
		id, r.Head = e.ID, e.ID
	}
	if !files {
		return r, k.moveBranch(s, id)
	}
	from, err := k.Store.Events(s.ID, true)
	if err != nil {
		return r, err
	}
	to, err := k.Store.eventPath(id)
	if err != nil {
		return r, err
	}
	common := 0
	for common < len(from) && common < len(to) && from[common].ID == to[common].ID {
		common++
	}
	workspaces := map[string]string{}
	childTurns := &rewindChildren{calls: make(map[string]map[string][]rewindCall), turns: make(map[string][]Event)}
	defer childTurns.release()
	undo, err := k.rewindChanges(from[common:], workspaces, childTurns)
	if err != nil {
		return r, err
	}
	redo, err := k.rewindChanges(to[common:], workspaces, childTurns)
	if err != nil {
		return r, err
	}
	if len(undo)+len(redo) == 0 {
		return r, k.moveBranch(s, id)
	}

	cwd := k.sessionWorkspace(s.CWD)
	roots := append([]string{cwd}, canonicalFileRoots(k.CWD, k.Config.configuredWriteRoots())...)
	data := rewindDataRoot(k.Config.env.absoluteFilePath(k.CWD, k.Config.env.dataDir()))
	k.files.Lock()
	defer k.files.Unlock()
	targets := map[string]rewindLocation{}
	for _, changes := range [][]Change{undo, redo} {
		for i := range changes {
			path := changes[i].Path
			target, checked := targets[path]
			if !checked {
				target = rewindTarget(cwd, data, roots, path)
				targets[path] = target
			}
			// Preserve edits through directory aliases as separate actions. An
			// undo must restore the ancestor's contents before a redo uses its alias.
			parent := hardLinkNameKey(filepath.Dir(filepath.Clean(path)))
			if target.path != "" && parent == hardLinkNameKey(filepath.Dir(target.path)) {
				if _, known := targets[target.path]; !known {
					targets[target.path] = target
				}
				changes[i].Path = target.path
			}
		}
	}
	insideRoots := func(path string) bool {
		location := rewindTarget(cwd, data, roots, path)
		return location.path == path && !location.parentUnavailable
	}
	groupCaseAliases(undo, redo, targets)
	groupLinkedRewindChanges(undo, redo, roots, insideRoots)
	plan := rewindPlan(undo, redo)
	plannedPaths := map[string][]string{}
	for _, f := range plan {
		if path := targets[f.path].path; path != "" {
			key := strings.ToUpper(path)
			plannedPaths[key] = append(plannedPaths[key], path)
		}
	}
	preserveAlias := func(path string) bool {
		// An in-place write must not also change a name with its own restore action.
		return insideRoots(path) && !slices.ContainsFunc(plannedPaths[strings.ToUpper(path)], func(planned string) bool {
			return path == planned || sameRewindEntry(path, planned)
		})
	}
	for _, f := range plan {
		if f.now.equal(f.target) {
			continue
		}
		location := targets[f.path]
		if location.path == "" {
			r.Failed = append(r.Failed, f.path)
			continue
		}
		f.path = location.path
		matches, err := f.restore(k.Store, force, location.parentUnavailable, roots, preserveAlias)
		switch {
		case err != nil:
			r.Failed = append(r.Failed, location.reportPath)
		case !matches:
			r.Conflicts = append(r.Conflicts, location.reportPath)
			if len(from) > 0 && from[len(from)-1].Session == s.ID {
				r.previousHead = from[len(from)-1].ID
			}
		default:
			r.Restored = append(r.Restored, location.reportPath)
		}
	}
	return r, k.moveBranch(s, id)
}

// A direct prompt can follow a rewind of the parent. Save the most recent
// delegation on that branch now, since the parent can move again before undo.
func (s *Store) parentAgentCall(ctx context.Context, child string) (string, error) {
	var call string
	// Stop at the first matching call. A fork's inherited history belongs to another session.
	err := s.db.QueryRowContext(ctx, `WITH RECURSIVE branch(session,id,call) AS (
		SELECT p.id,p.head,NULL FROM sessions c JOIN sessions p ON c.parent_session=p.id WHERE c.id=?
		UNION SELECT b.session,e.parent_id,
			CASE WHEN e.kind IN ('tool_result','inner_tool_call') AND json_valid(e.payload)
				AND json_extract(e.payload,'$.child')=? THEN e.id END
		FROM branch b JOIN events e ON e.id=b.id AND e.session_id=b.session
		WHERE b.call IS NULL
	) SELECT call FROM branch WHERE call IS NOT NULL`, child, child).Scan(&call)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return call, err
}

type rewindCall struct {
	id, start string
	time      int64
}

type rewindChildren struct {
	calls   map[string]map[string][]rewindCall // parent session → child session → calls
	turns   map[string][]Event                 // parent result event → child events
	unlocks []func()
}

func (c *rewindChildren) release() {
	for _, unlock := range c.unlocks {
		unlock()
	}
}

// Index all calls from this session once, including those on other branches.
// A checkpoint can have arbitrary IDs, equal timestamps and child-first rows.
func (c *rewindChildren) history(s *Store, id string) ([]Event, error) {
	events, err := queryRows(s.db, func(row rowScanner) (Event, error) {
		e := Event{Session: id}
		var payload []byte
		err := row.Scan(&e.ID, &e.Parent, &e.Time, &e.Kind, &payload)
		e.Payload = payload
		return e, err
	}, `SELECT id,COALESCE(parent_id,''),ts_ns,kind,
		CASE WHEN kind IN ('user','tool_result','inner_tool_call','agent_report') THEN payload END
		FROM events WHERE session_id=? ORDER BY ts_ns,id`, id)
	if err != nil {
		return nil, err
	}
	events, err = checkpointEventOrder(events)
	if err != nil {
		return nil, err
	}
	calls := make(map[string][]rewindCall)
	for _, e := range events {
		if e.Kind != "tool_result" && e.Kind != "inner_tool_call" {
			continue
		}
		p := configObject(e.Payload)
		if child := configString(p["child"]); child != "" {
			start := configString(configObject(p["child_range"])["start"])
			calls[child] = append(calls[child], rewindCall{id: e.ID, time: e.Time, start: start})
		}
	}
	c.calls[id] = calls
	return events, nil
}

func (c *rewindChildren) index(s *Store, child Session) error {
	if c.calls[child.ParentSession] == nil {
		if _, err := c.history(s, child.ParentSession); err != nil {
			return err
		}
	}
	calls := c.calls[child.ParentSession][child.ID]
	if len(calls) == 0 {
		return nil
	}
	unlock, err := s.lockIdleSession(child.ID)
	if err != nil {
		return err
	}
	c.unlocks = append(c.unlocks, unlock)
	events, err := c.history(s, child.ID)
	if err != nil {
		return err
	}
	// A background call can return before doing any work. Split at delegated
	// prompts in parent order. A fork starts with a synthetic tool result.
	var prompts []int
	var direct map[string]string
	for j, e := range events {
		if j == 0 && e.Kind == "tool_result" && e.Parent != "" {
			prompts = append(prompts, j)
		}
		if e.Kind != "user" {
			continue
		}
		p := configObject(e.Payload)
		start := rewindPromptStart(events, j, configString(p["turn_start"]))
		if len(p["task_policy"]) == 0 {
			prompts = append(prompts, start)
		} else if call, ok := p["parent_call"]; ok {
			if direct == nil {
				direct = make(map[string]string)
			}
			direct[events[start].ID] = configString(call)
		}
	}
	for i := len(calls) - 1; i > 0; i-- {
		start := len(events)
		if boundary := calls[i].start; boundary != "" {
			// Older recordings can have an explicit range but no prompt.
			if j := slices.IndexFunc(events, func(e Event) bool { return e.Parent == boundary }); j >= 0 {
				start = j
			}
		} else if n := len(prompts); n > 0 {
			j := prompts[n-1]
			// Only consult wall time for an incomplete history, such as a
			// queued call cancelled before its prompt was recorded.
			ts := events[j].Time
			if n > i || ts == 0 || ts >= calls[i-1].time && (calls[i].time == 0 || ts <= calls[i].time) {
				start = j
			}
		}
		c.turns[calls[i].id] = events[start:]
		events = events[:start]
		for len(prompts) > 0 && prompts[len(prompts)-1] >= start {
			prompts = prompts[:len(prompts)-1]
		}
	}
	c.turns[calls[0].id] = events
	if len(direct) != 0 {
		// Direct turns on an earlier branch belong to that branch's last
		// delegation. Keep older recordings with the preceding call.
		turns := make(map[string][]Event, len(calls))
		for _, call := range calls {
			turns[call.id] = nil
		}
		for _, call := range calls {
			owner := call.id
			for _, e := range c.turns[call.id] {
				if target, ok := direct[e.ID]; ok {
					owner = call.id
					if _, valid := turns[target]; valid || target == "" {
						owner = target
					}
				}
				if owner != "" && snapshotChangeEvent(e.Kind) {
					turns[owner] = append(turns[owner], e)
				}
			}
		}
		for id, turn := range turns {
			c.turns[id] = turn
		}
	}
	return nil
}

// Include lifecycle hooks that ran before the prompt. A stale or renamed
// checkpoint ID must not move the boundary past a previous prompt.
func rewindPromptStart(events []Event, prompt int, head string) int {
	for i := prompt; head != ""; i-- {
		if events[i].Parent == head {
			return i
		}
		if i == 0 || events[i-1].Kind == "user" || events[i-1].ID != events[i].Parent {
			break
		}
	}
	return prompt
}

func (k *Kernel) rewindChanges(events []Event, workspaces map[string]string, childTurns *rewindChildren) ([]Change, error) {
	s := k.Store
	var changes []Change
	var collect func([]Event, int) error
	collect = func(events []Event, depth int) error {
		for _, e := range events {
			if !snapshotChangeEvent(e.Kind) || !wire.ValidJSONDocument(e.Payload) {
				continue
			}
			payload := configObject(e.Payload)
			if snapshots := payload["files"]; len(snapshots) != 0 {
				files := fileChanges(snapshots)
				if len(files) > 0 {
					cwd, err := k.rewindWorkspace(e.Session, workspaces)
					if err != nil {
						return err
					}
					for _, file := range files {
						if cwd != "" {
							if rel := file.relativePath(cwd); rel != "" {
								if runtime.GOOS == "windows" && file.Rel != nil {
									file.Path = strings.TrimRight(cwd, `\/`) + `\` + *file.Rel
								} else {
									file.Path = joinPathSpelling(cwd, filepath.FromSlash(rel))
								}
							}
						}
						if file.Path != "" {
							changes = append(changes, file)
						}
					}
				}
			}
			childID := configString(payload["child"])
			if childID == "" || e.Kind == "agent_report" || depth > 8 {
				continue
			}
			if _, indexed := childTurns.turns[e.ID]; !indexed {
				child, err := s.Session(childID)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if child.ID != childID || child.ParentSession != e.Session {
					continue
				}
				if err := childTurns.index(s, child); err != nil {
					return err
				}
			}
			if err := collect(childTurns.turns[e.ID], depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := collect(events, 0); err != nil {
		return nil, err
	}
	return changes, nil
}

func (k *Kernel) rewindWorkspace(id string, cwds map[string]string) (string, error) {
	if cwd, found := cwds[id]; found {
		return cwd, nil
	}
	session, err := k.Store.Session(id)
	if err != nil {
		return "", err
	}
	cwd := ""
	// Ada stores the receiving workspace on the session when it imports a checkpoint.
	// A workspace path from another platform still needs a local override.
	if session.CWD != "" && (filepath.IsAbs(session.CWD) ||
		!strings.HasPrefix(session.CWD, "/") && !windowsCheckpointPath(session.CWD)) {
		cwd = k.sessionWorkspace(session.CWD)
	}
	cwds[id] = cwd
	return cwd, nil
}

type rewindState struct {
	content []byte
	exists  bool
	missing string
}

func (s rewindState) matches(content []byte) bool {
	if s.missing != "" {
		return s.missing == snapshotHash(content)
	}
	return bytes.Equal(s.content, content)
}

func (s rewindState) equal(other rewindState) bool {
	if s.exists != other.exists {
		return false
	}
	if !s.exists {
		return true
	}
	if s.missing != "" && other.missing != "" {
		return s.missing == other.missing
	}
	if other.missing != "" {
		return other.matches(s.content)
	}
	return s.matches(other.content)
}

type rewindFile struct {
	path        string
	now, target rewindState
}

func groupCaseAliases(undo, redo []Change, targets map[string]rewindLocation) {
	names := map[string]string{}
	for _, changes := range [][]Change{undo, redo} {
		for i := range changes {
			path := changes[i].Path
			location := targets[path]
			if location.path != path || location.parentUnavailable {
				continue
			}
			key := strings.ToUpper(path)
			first, seen := names[key]
			if !seen {
				names[key] = path
			} else if first != path && sameRewindEntry(first, path) {
				changes[i].Path = first
			}
		}
	}
}

func sameRewindEntry(first, second string) bool {
	a, errA := os.Lstat(first)
	b, errB := os.Lstat(second)
	if errA != nil || errB != nil || !a.Mode().IsRegular() || !os.SameFile(a, b) {
		return false
	}
	dir, otherDir := filepath.Dir(first), filepath.Dir(second)
	if dir != otherDir {
		a, errA := os.Stat(dir)
		b, errB := os.Stat(otherDir)
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			return false
		}
	}
	aName, bName := filepath.Base(first), filepath.Base(second)
	if aName == bName {
		return true
	}
	// Two separately named hard links share a file ID but keep their own history.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var aExists, bExists bool
	for _, entry := range entries {
		aExists = aExists || entry.Name() == aName
		bExists = bExists || entry.Name() == bName
	}
	return !aExists || !bExists
}

func groupLinkedRewindChanges(undo, redo []Change, roots []string, allowed func(string) bool) {
	// Keep path creation and deletion separate from content changes on a
	// shared inode. Those operations can occur after the links were made.
	structural := map[string]bool{}
	for _, changes := range [][]Change{undo, redo} {
		for _, change := range changes {
			if !change.Existed || change.Deleted {
				structural[change.Path] = true
			}
		}
	}
	representative := map[string]string{}
	for _, changes := range [][]Change{undo, redo} {
		for i := range changes {
			path := changes[i].Path
			if target := representative[path]; target != "" {
				changes[i].Path = target
				continue
			}
			representative[path] = path
			if structural[path] || !allowed(path) {
				continue
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			aliases := findHardLinks(context.Background(), path, info, roots, allowed)
			if slices.ContainsFunc(aliases, func(alias string) bool { return structural[alias] }) {
				continue
			}
			for _, alias := range aliases {
				representative[alias] = path
			}
		}
	}
}

func rewindPlan(undo, redo []Change) []rewindFile {
	var plan []rewindFile
	index := map[string]int{}
	entry := func(c Change) *rewindFile {
		i, ok := index[c.Path]
		if !ok {
			i = len(plan)
			index[c.Path] = i
			before := rewindState{c.Before, c.Existed, c.MissingBefore}
			plan = append(plan, rewindFile{c.Path, before, before})
		}
		return &plan[i]
	}
	for _, c := range undo {
		entry(c).now = rewindState{c.After, !c.Deleted, c.MissingAfter}
	}
	for _, c := range redo {
		entry(c).target = rewindState{c.After, !c.Deleted, c.MissingAfter}
	}
	return plan
}

type rewindLocation struct {
	path              string
	reportPath        string
	parentUnavailable bool
}

// Retain the protected path when a file or an unresolved link blocks the
// data directory. Workspace files elsewhere can still be restored.
func rewindDataRoot(path string) string {
	probe, suffix := path, ""
	for {
		if root, err := resolveWriteTarget(probe); err == nil {
			return filepath.Join(root, suffix)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return path
		}
		suffix = filepath.Join(filepath.Base(probe), suffix)
		probe = parent
	}
}

func rewindTarget(cwd, data string, roots []string, path string) rewindLocation {
	if !filepath.IsAbs(path) || credentialPath(path) {
		return rewindLocation{}
	}
	recorded := path
	path = filepath.Clean(path)
	parent, err := ResolvePath(cwd, filepath.Dir(path))
	_, unavailable := errors.AsType[danglingSymlinkError](err)
	switch {
	case unavailable:
		parent = filepath.Dir(path)
	case err != nil:
		return rewindLocation{}
	}
	// Resolve the parent links but keep the leaf itself for restore's Lstat check.
	path = filepath.Join(parent, filepath.Base(path))
	if !unavailable {
		path = canonicalFileSpelling(path)
	}
	if credentialPath(path) {
		return rewindLocation{}
	}
	if contained(data, path) && !(contained(filepath.Join(data, "worktrees"), cwd) && contained(cwd, path)) &&
		!contained(filepath.Join(data, "uploads"), path) {
		return rewindLocation{}
	}
	if !slices.ContainsFunc(roots, func(root string) bool { return root != path && contained(root, path) }) {
		return rewindLocation{}
	}
	// Keep the archive spelling in the result, including on a conflict or failure.
	return rewindLocation{path: path, reportPath: recorded, parentUnavailable: unavailable}
}

func (f rewindFile) restore(store *Store, force, parentUnavailable bool, roots []string, allowed func(string) bool) (bool, error) {
	// An unresolved parent makes the file absent and cannot be used for a write.
	var info os.FileInfo
	err := os.ErrNotExist
	if !parentUnavailable {
		info, err = os.Lstat(f.path)
	}
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if exists && info.Mode()&os.ModeSymlink != 0 {
		return false, errors.New("rewind target must be a regular file")
	}
	if !force && exists != f.now.exists {
		return false, nil
	}
	if exists && !info.Mode().IsRegular() {
		return false, errors.New("rewind target must be a regular file")
	}
	if !force && exists {
		match, err := f.now.matchesFile(f.path, info.Size())
		if err != nil || !match {
			return false, err
		}
	}
	if f.target.exists {
		if parentUnavailable {
			return false, os.ErrNotExist
		}
		content := f.target.content
		if f.target.missing != "" {
			content, err = store.snapshot(f.target.missing)
			if err != nil {
				return false, err
			}
		}
		if !exists {
			return true, createWorkspaceFile(f.path, content)
		}
		aliases := findHardLinks(context.Background(), f.path, info, roots, allowed)
		return true, replaceWorkspaceFile(f.path, info, aliases, f.now.content, content, !force && f.now.missing == "")
	}
	if !exists {
		return true, nil
	}
	return true, os.Remove(f.path)
}

func (s rewindState) matchesFile(path string, size int64) (bool, error) {
	if s.missing == "" {
		if size != int64(len(s.content)) {
			return false, nil
		}
		content, err := readFileLimited(path, size)
		return err == nil && bytes.Equal(s.content, content), err
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(hash.Sum(nil)) == s.missing, nil
}
