package ada

import (
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

type permissionRule struct {
	text    string
	tool    string
	pattern string
}

func parsePermissionRule(raw string) (permissionRule, bool) {
	text := strings.Trim(raw, " \t\r\n")
	tool, pattern, hasPattern := strings.Cut(text, "(")
	if tool == "" {
		return permissionRule{}, false
	}
	for _, c := range tool {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '*') {
			return permissionRule{}, false
		}
	}
	if hasPattern {
		var closed bool
		pattern, closed = strings.CutSuffix(pattern, ")")
		if !closed {
			return permissionRule{}, false
		}
		pattern = strings.Trim(pattern, " \t\r\n")
	}
	return permissionRule{text: text, tool: tool, pattern: pattern}, true
}

func (r permissionRule) matchesTool(tool string) bool {
	return matchGlob(r.tool, tool) ||
		r.tool == "edit" && tool == "write" ||
		r.tool == "read" && (tool == "glob" || tool == "grep")
}

type permissionCall struct {
	tool string
	arg  string
	cwd  string
	path string
	env  environment
}

func (c permissionCall) matchingRule(rules []string, restrictive bool) string {
	var requested string
	if restrictive && c.path != "" && c.arg != "" {
		// A deny or ask on the explicitly named path also covers its alias.
		// An allow rule only grants access to the resolved target.
		requested = c.env.absoluteFilePath(c.cwd, c.arg)
		if requested == c.path {
			requested = ""
		}
	}
	for _, text := range rules {
		rule, ok := parsePermissionRule(text)
		if !ok || !rule.matchesTool(c.tool) {
			continue
		}
		if rule.pattern == "" {
			return rule.text
		}
		if c.path != "" {
			pattern := c.env.absoluteRulePattern(c.cwd, rule.pattern)
			if pattern != "" && (matchRulePath(pattern, c.path, restrictive) ||
				requested != "" && matchRulePath(pattern, requested, restrictive)) {
				return rule.text
			}
			continue
		}
		if c.matchesArgument(rule.pattern) {
			return rule.text
		}
	}
	return ""
}

func matchRulePath(pattern, path string, restrictive bool) bool {
	path = filepath.ToSlash(path)
	// A different spelling may address the same file on case-insensitive volumes.
	if restrictive && (runtime.GOOS == "darwin" || runtime.GOOS == "windows") {
		return matchGlob(pattern, path) || matchGlob(strings.ToLower(pattern), strings.ToLower(path))
	}
	return matchGlob(pattern, path)
}

func (c permissionCall) matchesArgument(pattern string) bool {
	if c.tool == "bash" {
		if shellPatternMatches(pattern, c.arg) {
			return true
		}
		if parts := reusableShellParts(c.arg); len(parts) > 0 {
			return slices.ContainsFunc(parts, func(part shellPart) bool { return shellPatternMatches(pattern, part.text) })
		}
		return slices.ContainsFunc(shellChain.Split(c.arg, -1), func(part string) bool { return shellPatternMatches(pattern, part) })
	}
	if host, ok := strings.CutPrefix(pattern, "domain:"); ok {
		return domainMatch(c.arg, host)
	}
	return matchGlob(pattern, c.arg)
}

func (env environment) absoluteRulePattern(cwd, pattern string) string {
	pattern = filepath.ToSlash(pattern)
	if rest, homeRelative := strings.CutPrefix(pattern, "~/"); homeRelative {
		home := env.home()
		if home == "" {
			return ""
		}
		return strings.TrimRight(literalRulePath(home), "/") + "/" + rest
	}
	if filepath.IsAbs(pattern) {
		return pattern
	}
	return strings.TrimRight(literalRulePath(cwd), "/") + "/" + strings.TrimPrefix(pattern, "./")
}

func anchorPermissionRule(cwd, text string) string {
	rule, ok := parsePermissionRule(text)
	if ok && rule.pattern != "" && !strings.HasPrefix(filepath.ToSlash(rule.pattern), "~/") {
		switch rule.tool {
		case "read", "write", "edit", "grep", "glob":
			return rule.tool + "(" + environment(nil).absoluteRulePattern(cwd, rule.pattern) + ")"
		}
	}
	return text
}

var pathRuleEscapes = strings.NewReplacer(
	`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`, `{`, `\{`, `}`, `\}`,
)

func literalRulePath(path string) string {
	return pathRuleEscapes.Replace(filepath.ToSlash(path))
}

type shellPart struct {
	text   string
	prefix string
}

var shellProgram = regexp.MustCompile(`^(?::|[A-Za-z0-9_./-]+)$`)
var shellSubcommand = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9_:-]*$`)

// Reusable rules apply to literal commands connected by shell operators.
// When the shell has to compute a command or introduces file redirections,
// keep the normal approval path.
func reusableShellParts(command string) []shellPart {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	var parts []shellPart
	for _, stmt := range file.Stmts {
		if !appendShellParts(&parts, command, stmt) {
			return nil
		}
	}
	return parts
}

func appendShellParts(parts *[]shellPart, command string, stmt *syntax.Stmt) bool {
	if stmt.Negated || stmt.Coprocess || stmt.Disown {
		return false
	}
	switch call := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return len(stmt.Redirs) == 0 && appendShellParts(parts, command, call.X) && appendShellParts(parts, command, call.Y)
	case *syntax.CallExpr:
		if len(call.Assigns) != 0 || len(call.Args) == 0 || !shellProgram.MatchString(call.Args[0].Lit()) {
			return false
		}
		safe := true
		syntax.Walk(stmt, func(node syntax.Node) bool {
			switch node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst:
				safe = false
			}
			return safe
		})
		if !safe {
			return false
		}
		end := call.End().Offset()
		for _, redirect := range stmt.Redirs {
			target := redirect.Word.Lit()
			switch redirect.Op.String() {
			case ">&":
				if target != "1" && target != "2" {
					return false
				}
			case ">", ">>":
				if target != "/dev/null" {
					return false
				}
			default:
				return false
			}
			end = max(end, redirect.End().Offset())
		}
		first := call.Args[0]
		start, prefixEnd := call.Pos().Offset(), first.End().Offset()
		if command[start:prefixEnd] != first.Lit() {
			return false
		}
		if len(call.Args) > 1 && shellSubcommand.MatchString(call.Args[1].Lit()) {
			prefixEnd = call.Args[1].End().Offset()
		}
		*parts = append(*parts, shellPart{text: command[start:end], prefix: command[start:prefixEnd]})
		return true
	default:
		return false
	}
}

func shellPatternMatches(pattern, command string) bool {
	pattern, command = strings.TrimSpace(pattern), strings.TrimSpace(command)
	if prefix, ok := strings.CutSuffix(pattern, ":*"); ok {
		return command == prefix || strings.HasPrefix(command, prefix+" ")
	}
	if prefix, ok := strings.CutSuffix(pattern, " *"); ok && command == prefix {
		return true
	}
	expr := strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, "(?s:.*)")
	matches, _ := regexp.MatchString("^"+expr+"$", command)
	return matches
}

func reusableShellPrefix(prefix string) bool {
	words := strings.Fields(prefix)
	if len(words) == 0 || !shellProgram.MatchString(words[0]) {
		return false
	}
	program := strings.TrimSuffix(strings.ToLower(filepath.Base(words[0])), ".exe")
	subcommand := ""
	if len(words) > 1 {
		subcommand = words[1]
	}
	switch program {
	case "git", "docker", "podman", "kubectl", "make":
		return shellSubcommand.MatchString(subcommand) && subcommand != "exec" && subcommand != "run"
	case "npm", "pnpm", "yarn", "bun", "cargo", "go", "uv", "poetry", "pdm", "mise":
		return shellSubcommand.MatchString(subcommand) && !slices.Contains([]string{"run", "exec", "dlx"}, subcommand)
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "pwsh", "powershell", "cmd", "python", "python3", "python2",
		"node", "deno", "ruby", "perl", "php", "lua", "tclsh", "osascript", "env", "sudo", "doas", "su", "xargs", "find",
		"eval", "exec", "source", ".", "command", "builtin", "nohup", "time", "timeout", "nice", "ionice", "watch", "ssh", "script",
		"busybox", "npx", "pnpx", "bunx", "uvx", "pipx", "awk", "gawk", "sed", "parallel", "strace", "gdb", "chroot", "unshare",
		"flock", "stdbuf", "setsid", "systemd-run", "just", "task":
		return false
	default:
		return true
	}
}

func shellAllowed(rules []string, command string) bool {
	parts := reusableShellParts(command)
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		allowed := slices.ContainsFunc(rules, func(text string) bool {
			rule, ok := parsePermissionRule(text)
			if !ok || rule.pattern == "" || !rule.matchesTool("bash") {
				return false
			}
			pattern := rule.pattern
			if i := strings.IndexByte(pattern, '*'); i >= 0 {
				prefix := strings.TrimSpace(strings.TrimSuffix(pattern[:i], ":"))
				if !reusableShellPrefix(prefix) || !reusableShellPrefix(part.prefix) {
					return false
				}
			}
			return shellPatternMatches(pattern, part.text)
		})
		if !allowed {
			return false
		}
	}
	return true
}

func alwaysRules(name, arg, path, cwd string) []string {
	switch name {
	case "read", "grep", "glob", "edit", "write":
		tool := name
		if name == "write" {
			tool = "edit"
		}
		if path == "" {
			return []string{tool + "(*)"}
		}
		if relative, err := filepath.Rel(cwd, path); err == nil && relative != "." && contained(cwd, path) {
			path = relative
		}
		dir := filepath.Dir(path)
		if dir == "." {
			return []string{tool + "(*)"}
		}
		return []string{tool + "(" + strings.TrimSuffix(literalRulePath(dir), "/") + "/**)"}
	case "bash":
		var rules []string
		for _, part := range reusableShellParts(arg) {
			if !reusableShellPrefix(part.prefix) {
				return nil
			}
			rule := "bash(" + part.prefix + " *)"
			if !slices.Contains(rules, rule) {
				rules = append(rules, rule)
			}
		}
		return rules
	case "web_fetch":
		return []string{"web_fetch(domain:" + arg + ")"}
	case "web_search":
		return []string{name}
	default:
		if strings.HasPrefix(name, "mcp__") {
			return []string{name}
		}
	}
	return nil
}
