package ada

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/miantiao-me/ada/src/wire"
)

const searchLimit = 200

var searchTypes = map[string]string{
	"zig": "*.{zig,zon}", "c": "*.{c,h}", "cpp": "*.{cc,cpp,cxx,hh,hpp,hxx,h}",
	"rust": "*.rs", "rs": "*.rs", "go": "*.go", "py": "*.{py,pyi}", "python": "*.{py,pyi}",
	"js": "*.{js,mjs,cjs,jsx}", "ts": "*.{ts,mts,cts,tsx}", "java": "*.java",
	"kotlin": "*.{kt,kts}", "swift": "*.swift", "rb": "*.rb", "ruby": "*.rb",
	"php": "*.php", "cs": "*.cs", "sh": "*.{sh,bash,zsh,fish}", "md": "*.{md,markdown,mdx}",
	"json": "*.{json,jsonc}", "yaml": "*.{yaml,yml}", "toml": "*.toml",
	"html": "*.{html,htm}", "css": "*.{css,scss,sass,less}", "sql": "*.sql", "lua": "*.lua",
	"ex": "*.{ex,exs}", "hs": "*.hs", "ml": "*.{ml,mli}", "scala": "*.scala",
	"dart": "*.dart", "vue": "*.vue", "svelte": "*.svelte", "proto": "*.proto",
}

type searchFile struct {
	path  string
	label string
	info  os.FileInfo
}

func searchLabel(cwd, path string) string {
	if contained(cwd, path) {
		rel, _ := filepath.Rel(cwd, path)
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}

func compareSearchFiles(a, b searchFile) int {
	return cmp.Or(b.info.ModTime().Compare(a.info.ModTime()), strings.Compare(a.label, b.label))
}

func keepGlobFile(files []searchFile, file searchFile) []searchFile {
	if len(files) == searchLimit {
		if compareSearchFiles(file, files[searchLimit-1]) >= 0 {
			return files
		}
		files = files[:searchLimit-1]
	}
	i, _ := slices.BinarySearchFunc(files, file, compareSearchFiles)
	return slices.Insert(files, i, file)
}

func searchNote(skipped int) string {
	switch skipped {
	case 0:
		return ""
	case 1:
		return "[1 file left out by policy (credential stores, permission rules)]\n"
	default:
		return fmt.Sprintf("[%d files left out by policy (credential stores, permission rules)]\n", skipped)
	}
}

func searchError(tool string, input wire.Object, err error) ToolResult {
	if errors.Is(err, context.Canceled) {
		return failure(errors.New("[cancelled]"))
	}
	path := wire.Str(input["path"])
	if path == "" {
		path = "."
	}
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		// Windows uses ERROR_PATH_NOT_FOUND. Ada's macOS grep stat also reports a missing path here.
		if runtime.GOOS == "windows" || (runtime.GOOS == "darwin" && tool == "grep") {
			err = errors.New("FileNotFound")
		} else {
			err = errors.New("NotDir")
		}
	case errors.Is(err, os.ErrNotExist):
		err = errors.New("FileNotFound")
	case errors.Is(err, os.ErrPermission):
		err = errors.New("AccessDenied")
	}
	return failure(fmt.Errorf("cannot search %s: %w", path, err))
}

type searchRoot struct {
	path  string
	alias string
}

func searchRuleBlocks(s Scope, tool, path string) bool {
	rules := s.Config.Permissions
	call := permissionCall{tool: tool, cwd: s.Session.CWD, path: path, env: s.Config.env}
	return call.matchingRule(rules.Deny, true) != "" || call.matchingRule(rules.Ask, true) != ""
}

func walkSearch(ctx context.Context, s Scope, start searchRoot, tool string, includes func(string) bool, visit func(searchFile) bool) (int, error) {
	root := start.path
	cwd := s.Session.CWD
	ignores := repoIgnores(root)
	inherited := len(ignores)
	protected := s.readGuard()
	blocked := func(path string) bool { return protected(path) || searchRuleBlocks(s, tool, path) }
	policyBlocks := func(path, rel string) bool {
		return blocked(path) || start.alias != "" && blocked(filepath.Join(start.alias, filepath.FromSlash(rel)))
	}
	skipped := 0
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		for len(ignores) > inherited && !contained(ignores[len(ignores)-1].dir, path) {
			ignores = ignores[:len(ignores)-1]
		}
		mode, err := directoryEntryMode(path, entry)
		if entry.IsDir() && (err != nil || !mode.IsDir()) {
			return filepath.SkipDir
		}
		if err != nil {
			return nil
		}
		if path != root && (entry.Name() == ".git" || ignoredBy(ignores, path, entry.IsDir())) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if strings.Count(rel, "/") >= 63 || protected(path) {
				return filepath.SkipDir
			}
			if path != root && policyBlocks(path, rel) {
				skipped++
				return filepath.SkipDir
			}
			if rules := loadIgnore(filepath.Join(path, ".gitignore")); len(rules) > 0 {
				ignores = append(ignores, ignoreFile{dir: path, rules: rules})
			}
			return nil
		}
		if !includes(rel) {
			return nil
		}
		target := path
		if mode&os.ModeSymlink != 0 {
			target, err = ResolveExistingPath(path)
			if err != nil {
				return nil
			}
			target = canonicalFileSpelling(target)
		}
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if policyBlocks(path, rel) || target != path && blocked(target) {
			skipped++
			return nil
		}
		if !visit(searchFile{path: target, label: searchLabel(cwd, path), info: info}) {
			return filepath.SkipAll
		}
		return nil
	})
	return skipped, err
}

func globTool(ctx context.Context, s Scope, root string, input wire.Object) ToolResult {
	pattern := wire.Str(input["pattern"])
	if pattern == "" {
		return failure(errors.New("pattern is required"))
	}
	pattern = strings.TrimPrefix(relativeGlobPattern(root, pattern), "./")
	if !doublestar.ValidatePattern(pattern) {
		return failure(doublestar.ErrBadPattern)
	}
	start, pattern, blocked, err := globWalkRoot(s, root, pattern)
	if err != nil {
		return searchError("glob", input, err)
	}
	if start.path == "" {
		return searchEmpty("No files found", searchNote(blocked))
	}
	info, err := os.Stat(start.path)
	if err != nil {
		return searchError("glob", input, err)
	}
	if !info.IsDir() {
		return searchError("glob", input, errors.New("NotDir"))
	}
	var files []searchFile
	total := 0
	skipped, err := walkSearch(ctx, s, start, "glob", func(path string) bool {
		return doublestar.MatchUnvalidated(pattern, path)
	}, func(file searchFile) bool {
		total++
		files = keepGlobFile(files, file)
		return true
	})
	if err != nil {
		return searchError("glob", input, err)
	}
	note := searchNote(skipped)
	if len(files) == 0 {
		return searchEmpty("No files found", note)
	}
	var out strings.Builder
	for _, file := range files {
		out.WriteString(file.label + "\n")
	}
	if total > searchLimit {
		fmt.Fprintf(&out, "[%d more files; narrow the pattern]\n", total-searchLimit)
	}
	out.WriteString(note)
	return ToolResult{Content: out.String()}
}

func relativeGlobPattern(root, pattern string) string {
	if !filepath.IsAbs(pattern) || len(pattern) < len(root) {
		return pattern
	}
	prefix, rest := pattern[:len(root)], pattern[len(root):]
	if rest != "" && !os.IsPathSeparator(rest[0]) && !os.IsPathSeparator(root[len(root)-1]) {
		return pattern
	}
	prefix, root = filepath.ToSlash(prefix), filepath.ToSlash(root)
	if prefix != root && !(runtime.GOOS == "windows" && strings.EqualFold(prefix, root)) {
		return pattern
	}
	return strings.TrimLeft(rest, "/\\")
}

// A literal directory prefix selects the walk root. A named symlink may
// resolve to a directory, so check both the requested and resolved paths.
func globWalkRoot(s Scope, root, pattern string) (searchRoot, string, int, error) {
	requested, actual := root, root
	base, rest := doublestar.SplitPattern(pattern)
	if filepath.IsAbs(base) || hasParentComponent(base) {
		return searchRoot{path: root}, pattern, 0, nil
	}
	protected := s.readGuard()
	for part := range strings.SplitSeq(base, "/") {
		if part == "." || part == "" {
			continue
		}
		requested = filepath.Join(requested, part)
		if protected(requested) {
			return searchRoot{}, "", 0, nil
		}
		if searchRuleBlocks(s, "glob", requested) {
			return searchRoot{}, "", 1, nil
		}
		resolved, err := ResolveExistingPath(requested)
		if err != nil {
			return searchRoot{}, "", 0, err
		}
		resolved = canonicalFileSpelling(resolved)
		if resolved != requested {
			for dir := resolved; dir != root && dir != actual; dir = filepath.Dir(dir) {
				if dir != resolved && !contained(s.Session.CWD, dir) && !contained(root, dir) {
					break
				}
				if protected(dir) {
					return searchRoot{}, "", 0, nil
				}
				if searchRuleBlocks(s, "glob", dir) {
					return searchRoot{}, "", 1, nil
				}
				if dir == filepath.Dir(dir) {
					break
				}
			}
		}
		actual = resolved
	}
	start := searchRoot{path: actual}
	if requested != actual {
		start.alias = requested
	}
	return start, rest, 0, nil
}

func searchEmpty(message, note string) ToolResult {
	if note != "" {
		message += "\n" + note
	}
	return ToolResult{Content: message}
}

func searchInt(input wire.Object, name string, fallback int) int {
	return int(min(max(wire.IntOr(input[name], int64(fallback)), 0), 1_000_000))
}

type grepOutput struct {
	body      strings.Builder
	produced  int
	offset    int
	limit     int
	truncated bool
}

func (o *grepOutput) line(format string, args ...any) {
	defer func() { o.produced++ }()
	if o.produced < o.offset {
		return
	}
	if o.produced >= o.offset+o.limit {
		o.truncated = true
		return
	}
	fmt.Fprintf(&o.body, format+"\n", args...)
}

func grepTool(ctx context.Context, s Scope, root string, input wire.Object) ToolResult {
	pattern := wire.Str(input["pattern"])
	if pattern == "" {
		return failure(errors.New("pattern is required"))
	}
	mode, ok := input["output_mode"].(string)
	if !ok {
		mode = "files_with_matches"
	}
	if mode != "files_with_matches" && mode != "content" && mode != "count" {
		return failure(errors.New("output_mode must be files_with_matches, content or count"))
	}
	multiline := input["multiline"] == true
	re, err := compileSearchRegex(pattern, input["case_insensitive"] == true, multiline)
	if err != nil {
		return failure(err)
	}
	glob := wire.Str(input["glob"])
	if !doublestar.ValidatePattern(glob) {
		return failure(doublestar.ErrBadPattern)
	}
	var typeGlob string
	if kind := wire.Str(input["type"]); kind != "" {
		typeGlob = searchTypes[ASCIILower(kind)]
		if typeGlob == "" {
			return failure(fmt.Errorf("unknown file type \"%s\"; use glob instead", kind))
		}
	}
	includes := func(rel string) bool {
		if glob == "" && typeGlob == "" {
			return true
		}
		subject := rel
		if !strings.Contains(glob, "/") {
			subject = filepath.Base(rel)
		}
		return glob != "" && doublestar.MatchUnvalidated(glob, subject) ||
			typeGlob != "" && doublestar.MatchUnvalidated(typeGlob, filepath.Base(rel))
	}

	contextLines := searchInt(input, "context", 0)
	before, after := searchInt(input, "before", contextLines), searchInt(input, "after", contextLines)
	out := grepOutput{offset: searchInt(input, "offset", 0), limit: max(searchInt(input, "head_limit", searchLimit), 1)}
	var files []searchFile
	matchedFiles, total := 0, 0
	visit := func(file searchFile) bool {
		data := readSearchText(file)
		if len(data) == 0 {
			return true
		}
		switch mode {
		case "files_with_matches":
			if multiline && re.match(data) || !multiline && anyMatchLine(re, data) {
				files = append(files, file)
				matchedFiles++
			}
		case "count":
			n := countMatches(re, data, multiline)
			if n > 0 {
				matchedFiles++
				total += n
				out.line("%s:%d", file.label, n)
			}
		case "content":
			if grepContent(&out, re, data, file.label, multiline, before, after) {
				matchedFiles++
			}
		}
		return !out.truncated
	}

	info, err := os.Stat(root)
	if err != nil {
		return searchError("grep", input, err)
	}
	skipped := 0
	if info.IsDir() {
		skipped, err = walkSearch(ctx, s, searchRoot{path: root}, "grep", includes, visit)
		if err != nil {
			return searchError("grep", input, err)
		}
	} else if info.Mode().IsRegular() {
		visit(searchFile{path: root, label: searchLabel(s.Session.CWD, root), info: info})
	}
	note := searchNote(skipped)
	if matchedFiles == 0 {
		return searchEmpty("No matches found", note)
	}
	if mode == "files_with_matches" {
		slices.SortFunc(files, compareSearchFiles)
		for _, file := range files {
			out.line("%s", file.label)
			if out.truncated {
				break
			}
		}
	}
	if out.truncated {
		unit := "entries"
		if mode == "content" {
			unit = "lines"
		}
		fmt.Fprintf(&out.body, "[output truncated at %d %s; use offset/head_limit or narrow the search]\n", out.limit, unit)
	} else if mode == "count" {
		fmt.Fprintf(&out.body, "[%d matching lines in %d files]\n", total, matchedFiles)
	}
	out.body.WriteString(note)
	return ToolResult{Content: out.body.String()}
}

func readSearchText(file searchFile) string {
	const maxBytes = 64 << 20
	const probeBytes = 8192
	if file.info.Size() == 0 || file.info.Size() > maxBytes {
		return ""
	}
	f, err := os.Open(file.path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [probeBytes]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF || bytes.IndexByte(buf[:n], 0) >= 0 {
		return ""
	}
	if n < len(buf) {
		return string(buf[:n])
	}
	var out strings.Builder
	out.Grow(int(file.info.Size()))
	out.Write(buf[:n])
	_, _ = io.Copy(&out, io.LimitReader(f, maxBytes-int64(n)))
	return out.String()
}

func anyMatchLine(re *searchRegex, data string) bool {
	for line := range strings.SplitSeq(data, "\n") {
		if re.match(line) {
			return true
		}
	}
	return false
}

func countMatches(re *searchRegex, data string, multiline bool) int {
	n := 0
	if multiline {
		re.eachMatch(data, func(_, _ int) { n++ })
		return n
	}
	for line := range strings.SplitSeq(data, "\n") {
		if re.match(line) {
			n++
		}
	}
	return n
}

func grepContent(out *grepOutput, re *searchRegex, data, label string, multiline bool, before, after int) bool {
	if multiline && !re.match(data) || !multiline && !anyMatchLine(re, data) {
		return false
	}
	lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
	hits := make([]bool, len(lines))
	matched := false
	if multiline {
		starts := make([]int, len(lines))
		for i := 1; i < len(lines); i++ {
			starts[i] = starts[i-1] + len(lines[i-1]) + 1
		}
		lineAt := func(pos int) int {
			return sort.Search(len(starts), func(i int) bool { return starts[i] > pos }) - 1
		}
		re.eachMatch(data, func(start, end int) {
			matched = true
			first, last := lineAt(start), lineAt(max(start, end-1))
			for i := first; i <= last; i++ {
				hits[i] = true
			}
		})
	} else {
		for i, line := range lines {
			hits[i] = re.match(strings.TrimRight(line, "\r"))
			matched = matched || hits[i]
		}
	}
	lastShown := -1
	for i := 0; i < len(lines) && !out.truncated; i++ {
		if !hits[i] {
			continue
		}
		end := i + after
		for j := i + 1; j < len(lines) && j <= end+1; j++ {
			if hits[j] {
				end = max(end, j+after)
			}
		}
		end = min(end, len(lines)-1)
		start := max(i-before, lastShown+1)
		if lastShown != -1 && start > lastShown+1 {
			out.line("--")
		}
		for j := start; j <= end && !out.truncated; j++ {
			line := strings.TrimRight(lines[j], "\r")
			line = line[:utf8Cut(line, 500)]
			if hits[j] {
				out.line("%s:%d:%s", label, j+1, line)
			} else {
				out.line("%s-%d-%s", label, j+1, line)
			}
		}
		i, lastShown = end, end
	}
	return matched
}
