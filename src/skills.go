package ada

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/miantiao-me/ada/src/plane"
)

type SkillOptions struct {
	Shared  *bool    `json:"shared_roots"`
	Exclude []string `json:"exclude"`
	Roots   []string `json:"roots"`
	issues  []skillIssue
	// Read project-configured roots through their validated targets, even if an alias is repointed.
	rootTargets map[string]string
}

func (s *SkillOptions) decodeConfig(data json.RawMessage) error {
	fields := configObject(data)
	if fields == nil {
		return errors.New("skills must be an object")
	}
	switch shared := string(fields["shared_roots"]); shared {
	case "":
	case "true", "false":
		s.Shared = new(shared == "true")
	default:
		return errors.New("skills.shared_roots must be true or false")
	}
	for _, field := range []struct {
		name, items string
		list        *[]string
	}{
		{"exclude", "skill names", &s.Exclude},
		{"roots", "directory paths", &s.Roots},
	} {
		raw := fields[field.name]
		if raw == nil {
			continue
		}
		message := "skills." + field.name + " must be a list of " + field.items
		if configKind(raw) != '[' {
			return errors.New(message)
		}
		for _, item := range configArray(raw) {
			value := configString(item)
			if value == "" {
				return errors.New(message)
			}
			if field.name == "exclude" && slices.Contains(s.Exclude, value) {
				continue
			}
			*field.list = append(*field.list, value)
		}
	}
	return nil
}

type Skill struct {
	Name, Description, Path string
	source, digest          string
}

type skillIssue struct{ path, message string }

type skillRoot struct {
	path, source string
	shared       bool
}

type skillDiscovery struct {
	skills   []Skill
	excluded int
	roots    []string
	issues   []skillIssue
}

func (env environment) writeSkillPrompt(out *strings.Builder, cwd string, skills []Skill) {
	if len(skills) == 0 {
		return
	}
	out.WriteString("\n\n<skills>\nFor a matching skill, call read({path, skill: name}). Follow the next <skill> block within current permissions. Resolve paths relative to its folder.\n")
	home := env.home()
	for _, skill := range skills {
		fmt.Fprintf(out, "- %s: %s (%s)\n", skill.Name, skill.Description, shortSkillPath(skill.Path, cwd, home))
	}
	out.WriteString("</skills>")
}

func SkillStatus(cwd string, c Config, out io.Writer) int {
	d := discoverSkills(cwd, c, nil)
	workspace := c.startupWorkspace(cwd)
	shared := "on"
	if c.Skills.Shared != nil && !*c.Skills.Shared {
		shared = "off"
	}
	fmt.Fprintf(out, "skills      %d loaded", len(d.skills))
	if d.excluded != 0 {
		fmt.Fprintf(out, ", %d excluded", d.excluded)
	}
	if len(d.issues) != 0 {
		fmt.Fprintf(out, ", %d issue(s)", len(d.issues))
	}
	fmt.Fprintf(out, " (shared roots %s)\n", shared)
	home := c.env.home()
	if len(d.roots) != 0 {
		for i, root := range d.roots {
			d.roots[i] = shortSkillPath(root, workspace, home)
		}
		fmt.Fprintln(out, "            roots: "+strings.Join(d.roots, ", "))
	}
	for _, issue := range d.issues {
		fmt.Fprintf(out, "            warn: %s: %s\n", shortSkillPath(issue.path, workspace, home), issue.message)
	}
	return len(d.issues)
}

func shortSkillPath(path, cwd, home string) string {
	for _, root := range []struct{ path, prefix string }{{cwd, ""}, {home, "~/"}} {
		rel, ok := strings.CutPrefix(path, root.path)
		if root.path != "" && ok && len(rel) > 1 && os.IsPathSeparator(rel[0]) {
			return root.prefix + rel[1:]
		}
	}
	return path
}

func skillTildePath(path string) bool {
	return path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\")
}

func (c Config) skillRoots(cwd string) []skillRoot {
	workspace := c.startupWorkspace(cwd)
	home := c.env.home()
	shared := c.Skills.Shared == nil || *c.Skills.Shared
	var roots []skillRoot
	if shared && home != "" {
		path := filepath.Join(home, ".agents", "skills")
		roots = append(roots, skillRoot{path: path, source: path, shared: true})
	}
	path := filepath.Join(c.env.configDir(), "skills")
	roots = append(roots, skillRoot{path: path, source: path})
	if workspace != "" {
		if shared {
			roots = append(roots, skillRoot{
				path:   filepath.Join(workspace, ".agents", "skills"),
				source: filepath.Join(cwd, ".agents", "skills"),
				shared: true,
			})
		}
		roots = append(roots, skillRoot{
			path:   filepath.Join(workspace, ".ada", "skills"),
			source: filepath.Join(cwd, ".ada", "skills"),
		})
	}
	for _, path := range c.Skills.Roots {
		if path == "" {
			continue
		}
		if skillTildePath(path) {
			if home == "" {
				continue
			}
			path = filepath.Join(home, strings.TrimLeft(path[1:], "/\\"))
		}
		if filepath.IsAbs(path) {
			path = filepath.Clean(path)
			roots = append(roots, skillRoot{path: path, source: path})
		} else if workspace != "" {
			roots = append(roots, skillRoot{path: filepath.Join(workspace, path), source: filepath.Join(cwd, path)})
		}
	}
	return roots
}

func discoverSkills(cwd string, c Config, emit func(Update)) skillDiscovery {
	report := func(path, message string) {
		if emit != nil {
			emit(Update{Kind: "error", Text: fmt.Sprintf("skill %s: %s", path, message), IsError: true})
		}
	}
	exclude := map[string]bool{}
	for _, name := range c.Skills.Exclude {
		exclude[name] = true
	}
	found := map[string]Skill{}
	skipped := map[string]bool{}
	d := skillDiscovery{issues: slices.Clone(c.Skills.issues)}
	seen := map[string]bool{}
	for _, root := range c.skillRoots(cwd) {
		path, isShared := root.path, root.shared
		if seen[path] {
			continue
		}
		seen[path] = true
		target := cmp.Or(c.Skills.rootTargets[root.source], root.source)
		entries, err := os.ReadDir(target)
		if err != nil {
			if issue, ok := skillRootIssue(path, target, err, isShared); ok {
				d.issues = append(d.issues, issue)
			}
			continue
		}
		d.roots = append(d.roots, path)
		entryLinkHint := "remove the dead symlink or restore its target"
		if isShared {
			entryLinkHint = "remove the dead symlink, restore its target"
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") || !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
				continue
			}
			dir := filepath.Join(path, e.Name())
			sourceDir := filepath.Join(target, e.Name())
			var dirLink string
			if e.Type()&os.ModeSymlink != 0 {
				dirLink, _ = os.Readlink(sourceDir)
				info, err := os.Stat(sourceDir)
				if err != nil {
					d.issues = append(d.issues, skillLinkIssue(dir, dirLink, err, entryLinkHint, "check permissions on the symlink target", isShared))
					continue
				}
				if !info.IsDir() {
					continue
				}
			}
			p := filepath.Join(dir, "SKILL.md")
			source := filepath.Join(sourceDir, "SKILL.md")
			info, err := os.Lstat(source)
			if err != nil {
				switch {
				case errors.Is(err, os.ErrNotExist):
					d.issues = append(d.issues, skillIssue{dir, "missing SKILL.md (add a SKILL.md with name and description frontmatter, or remove the folder)"})
				case dirLink != "":
					d.issues = append(d.issues, unreadableSkill(dir, dirLink, err, "check permissions on the symlink target"))
				default:
					d.issues = append(d.issues, unreadableSkill(p, "", err, "check permissions on the skill directory"))
				}
				continue
			}
			var fileLink string
			if info.Mode()&os.ModeSymlink != 0 {
				fileLink, _ = os.Readlink(source)
				info, err = os.Stat(source)
				if err != nil {
					d.issues = append(d.issues, skillLinkIssue(p, fileLink, err, "remove or fix the broken SKILL.md symlink", "check permissions on the SKILL.md symlink target", isShared))
					continue
				}
			}
			if info.IsDir() {
				d.issues = append(d.issues, unreadableSkill(p, fileLink, syscall.EISDIR, "SKILL.md is a directory; expected a Markdown file"))
				continue
			}
			if !info.Mode().IsRegular() {
				d.issues = append(d.issues, skillIssue{p, "unreadable (expected a Markdown file)"})
				continue
			}
			data, err := readFileLimited(source, promptMarkdownLimit)
			if err != nil {
				hint := "check permissions on SKILL.md"
				if errors.Is(err, errFileTooBig) {
					err = errors.New("StreamTooLong")
					hint = "SKILL.md exceeds the 1 MiB size limit"
				}
				d.issues = append(d.issues, unreadableSkill(p, fileLink, err, hint))
				continue
			}
			meta, _, err := frontmatter(string(data))
			if err != nil {
				d.issues = append(d.issues, skillIssue{p, err.Error() + " (add a closing --- line to the YAML frontmatter)"})
				report(p, err.Error())
				continue
			}
			name, ok := meta["name"]
			if !ok {
				name = e.Name()
			}
			if exclude[name] {
				skipped[name] = true
				continue
			}
			desc := meta["description"]
			var problem string
			switch {
			case !plane.ValidCommandName(name):
				problem = fmt.Sprintf("invalid name %s (set a lowercase name using [a-z0-9_:-] in SKILL.md frontmatter)", quotePromptName(name))
			case name == compactCommand.Name:
				problem = fmt.Sprintf("reserved name %q (choose a name that does not conflict with a built-in command)", name)
			case desc == "":
				problem = "missing description (add a description field to SKILL.md frontmatter)"
			}
			if problem != "" {
				d.issues = append(d.issues, skillIssue{p, problem})
				report(p, "needs a name of [a-z0-9_-] and a description")
				continue
			}
			found[name] = Skill{Name: name, Description: firstLine(desc, 1024), Path: p, source: source, digest: snapshotHash(data)}
		}
	}
	d.skills = make([]Skill, 0, len(found))
	for _, name := range slices.Sorted(maps.Keys(found)) {
		d.skills = append(d.skills, found[name])
	}
	d.excluded = len(skipped)
	return d
}

func skillRootIssue(path, source string, err error, shared bool) (skillIssue, bool) {
	target, _ := os.Readlink(source)
	if target != "" {
		return skillLinkIssue(path, target, err, "remove or fix the broken root symlink", "check permissions on the skill root target", shared), true
	}
	if errors.Is(err, os.ErrNotExist) {
		if runtime.GOOS != "windows" {
			return skillIssue{}, false
		}
		// Windows can report a missing path when enumerating a regular file.
		info, statErr := os.Stat(source)
		if statErr != nil || info.IsDir() {
			return skillIssue{}, false
		}
		err = syscall.ENOTDIR
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return unreadableSkill(path, "", errors.New("NotDir"), "expected a directory for the skill root"), true
	}
	return unreadableSkill(path, "", err, "check permissions on the skill root"), true
}

func skillLinkIssue(path, target string, err error, brokenHint, unreadableHint string, shared bool) skillIssue {
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		return unreadableSkill(path, target, err, unreadableHint)
	}
	if shared {
		brokenHint += ", or set skills.shared_roots to false"
	}
	if errors.Is(err, syscall.ELOOP) {
		brokenHint = "symlink loop; " + brokenHint
	}
	message := "broken symlink"
	if target != "" {
		message += " -> " + target
	}
	return skillIssue{path, message + " (" + brokenHint + ")"}
}

func unreadableSkill(path, target string, err error, hint string) skillIssue {
	message := "unreadable"
	if target != "" {
		message += " target -> " + target
	}
	return skillIssue{path, message + " (" + FileErrorReason(err).Error() + "; " + hint + ")"}
}

func (s Scope) loadSkill(name, path string) ToolResult {
	for _, skill := range s.skills() {
		if skill.Name != name {
			continue
		}
		source, err := s.Config.env.resolvePath(s.Session.CWD, skill.source)
		if err != nil || source != path {
			break
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			break
		}
		// A file replaced after discovery must not become instructions.
		data, err := readFileLimited(path, promptMarkdownLimit)
		if err != nil || snapshotHash(data) != skill.digest {
			return toolRejected("Skill changed or could not be read. Reload skills before using it.")
		}
		text := s.redact(skill.instructions(data))
		d := &s.state.instructions
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.seen[path] != text {
			d.queue(directoryInstruction{"skill", path, text})
		}
		return ToolResult{Content: "Loaded skill " + name + "."}
	}
	return toolRejected("Use the name and SKILL.md path of a listed skill.")
}

func (s Skill) render(task string) string {
	instruction := "\n\nUse this skill now."
	if task != "" {
		instruction = "\n\nUse this skill for: " + task
	}
	source := cmp.Or(s.source, s.Path)
	info, err := os.Stat(source)
	if err != nil || !info.Mode().IsRegular() {
		return instruction
	}
	data, err := readFileLimited(source, promptMarkdownLimit)
	if err != nil {
		return instruction
	}
	var out strings.Builder
	out.WriteString(s.instructions(data))
	var files []string
	// Keep the files collected before a directory could not be read.
	_ = listSkillFiles(filepath.Dir(source), "", 0, &files)
	if len(files) > 1 {
		slices.Sort(files)
		out.WriteString("\nFiles in this skill's folder (read them with paths under the dir above when the instructions call for it):\n")
		for _, file := range files[:min(len(files), 200)] {
			fmt.Fprintf(&out, "- %s\n", file)
		}
		if len(files) > 200 {
			fmt.Fprintf(&out, "… %d more\n", len(files)-200)
		}
	}
	out.WriteString(instruction)
	return out.String()
}

func (s Skill) instructions(data []byte) string {
	_, body, err := frontmatter(string(data))
	if err != nil {
		body = string(data)
	}
	return fmt.Sprintf("<skill name=\"%s\" dir=\"%s\">\n%s\n</skill>", s.Name, filepath.Dir(s.Path), body)
}

func listSkillFiles(dir, relative string, depth int, files *[]string) error {
	if depth > 6 || len(*files) > 1000 {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	entries, readErr := d.ReadDir(-1)
	d.Close()
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(relative, entry.Name())
		if entry.IsDir() {
			if err := listSkillFiles(filepath.Join(dir, entry.Name()), path, depth+1, files); err != nil {
				return err
			}
		} else {
			*files = append(*files, filepath.ToSlash(path))
		}
	}
	return readErr
}
