package ada

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

type ignoreRule struct {
	pattern string
	include bool
	dirOnly bool
	byName  bool
}

func loadIgnore(path string) []ignoreRule {
	// Ada's bounded reads exclude files whose size equals the limit.
	data, err := readFileLimited(path, (1<<20)-1)
	if err != nil {
		return nil
	}
	var rules []ignoreRule
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		for strings.HasSuffix(line, " ") {
			backslashes := 0
			for i := len(line) - 2; i >= 0 && line[i] == '\\'; i-- {
				backslashes++
			}
			if backslashes%2 == 1 {
				break
			}
			line = line[:len(line)-1]
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pattern, include := strings.CutPrefix(line, "!")
		pattern, dirOnly := strings.CutSuffix(pattern, "/")
		pattern, anchored := strings.CutPrefix(pattern, "/")
		if pattern == "" {
			continue
		}
		rules = append(rules, ignoreRule{
			pattern: pattern,
			include: include, dirOnly: dirOnly,
			byName: !anchored && !strings.Contains(pattern, "/"),
		})
	}
	return rules
}

type ignoreFile struct {
	dir   string
	rules []ignoreRule
}

func repoIgnores(root string) []ignoreFile {
	var ancestors []string
	for dir := root; ; dir = filepath.Dir(dir) {
		if dir != root {
			ancestors = append(ancestors, dir)
		}
		git := filepath.Join(dir, ".git")
		if info, err := os.Stat(git); err == nil {
			var ignores []ignoreFile
			if common := gitCommonDir(dir, git, info); common != "" {
				ignores = append(ignores, ignoreFile{dir: dir, rules: loadIgnore(filepath.Join(common, "info", "exclude"))})
			}
			for i := len(ancestors) - 1; i >= 0; i-- {
				dir := ancestors[i]
				ignores = append(ignores, ignoreFile{dir: dir, rules: loadIgnore(filepath.Join(dir, ".gitignore"))})
			}
			return ignores
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func gitCommonDir(repo, marker string, info os.FileInfo) string {
	if info.IsDir() {
		return marker
	}
	if !info.Mode().IsRegular() {
		return ""
	}
	const maxMetadataBytes = (64 << 10) - 1
	text, err := readFileLimited(marker, maxMetadataBytes)
	if err != nil {
		return ""
	}
	path, found := strings.CutPrefix(strings.Trim(string(text), " \t\r\n"), "gitdir:")
	if !found {
		return ""
	}
	gitDir := joinGitPath(repo, strings.Trim(path, " \t"))
	common, err := readFileLimited(filepath.Join(gitDir, "commondir"), maxMetadataBytes)
	if err != nil {
		return gitDir
	}
	return joinGitPath(gitDir, strings.Trim(string(common), " \t\r\n"))
}

func joinGitPath(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func matchGlob(pattern, path string) bool {
	matched, _ := doublestar.Match(pattern, path)
	return matched
}

func ignoredBy(files []ignoreFile, path string, isDir bool) bool {
	ignored := false
	for _, file := range files {
		rel, _ := filepath.Rel(file.dir, path)
		for _, rule := range file.rules {
			if rule.dirOnly && !isDir {
				continue
			}
			subject := filepath.ToSlash(rel)
			if rule.byName {
				subject = filepath.Base(path)
			}
			if matchGlob(rule.pattern, subject) {
				ignored = !rule.include
			}
		}
	}
	return ignored
}
