package ada

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func globFixture(t *testing.T, files map[string]string) (string, Scope) {
	t.Helper()
	tmp := t.TempDir()
	dir, err := ResolvePath(tmp, tmp)
	if err != nil {
		t.Fatal(err)
	}
	when := time.Unix(172800, 0)
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	return dir, Scope{Session: Session{CWD: dir}}
}

func TestGlobMatchesPatternsAndLiteralDirectories(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		".git/info/exclude": "excluded.txt\n",
		".gitignore":        "ignored/\n{skip,this}.txt\n",
		"a.txt":             "needle\n",
		"é.txt":             "needle\n",
		"].txt":             "",
		"x.txt":             "",
		"{a}.txt":           "",
		"{skip,this}.txt":   "",
		"skip.txt":          "",
		"this.txt":          "",
		"excluded.txt":      "",
		"wrong[.txt":        "",
		"wrong{.txt":        "",
		"src/sub/a.go":      "needle\n",
		"src/sub/hidden.go": "",
		"src/.gitignore":    "hidden.go\n",
		"ignored/file.go":   "",
	})
	for _, tc := range []struct {
		pattern string
		want    string
		failed  bool
	}{
		{"?.txt", "].txt\na.txt\nx.txt\né.txt\n", false},
		{"??.txt", "No files found", false},
		{"[]x].txt", "].txt\nx.txt\n", false},
		{"{a}.txt", "a.txt\n", false},
		{"wrong[.txt", "syntax error in pattern", true},
		{"wrong{.txt", "syntax error in pattern", true},
		{"{src,{lib,test}}/{sub,other}/*.go", "src/sub/a.go\n", false},
		{"{src/{sub,other},test}/**/*.go", "src/sub/a.go\n", false},
		{"./src/sub/*.go", "src/sub/a.go\n", false},
		{filepath.ToSlash(filepath.Join(dir, "src", "**", "*.go")), "src/sub/a.go\n", false},
		{"ignored/*.go", "ignored/file.go\n", false},
		{"**/*.go", "src/sub/a.go\n", false},
		{".git/info/*", ".git/info/exclude\n", false},
		{"**/exclude", "No files found", false},
		{"excluded.txt", "No files found", false},
		{"{skip,this}.txt", "No files found", false},
		{"\\{skip,this}.txt", "{skip,this}.txt\n", false},
		{"missing/**/*.go", "cannot search .: FileNotFound", true},
		{"a.txt/*.go", "cannot search .: NotDir", true},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			result := globTool(t.Context(), s, dir, wire.Object{"pattern": tc.pattern})
			if result.Content != tc.want || result.IsError != tc.failed {
				t.Fatalf("got %q (error=%t), want %q (error=%t)", result.Content, result.IsError, tc.want, tc.failed)
			}
		})
	}
	result := grepTool(t.Context(), s, dir, wire.Object{"pattern": "needle", "glob": "?.txt"})
	if result.IsError || result.Content != "a.txt\né.txt\n" {
		t.Fatalf("grep file filter: %+v", result)
	}
}

func TestGlobLiteralDirectoryUsesFileSystemSpelling(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		".git/info/exclude":   "",
		".gitignore":          "/src/sub/ignored.txt\n",
		"src/sub/ignored.txt": "",
		"src/sub/visible.txt": "",
	})
	if _, err := os.Stat(filepath.Join(dir, "SRC", "SUB")); os.IsNotExist(err) {
		t.Skip("the workspace file system is case-sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	result := globTool(t.Context(), s, dir, wire.Object{"pattern": "SRC/SUB/*.txt"})
	if want := "src/sub/visible.txt\n"; result.IsError || result.Content != want {
		t.Fatalf("glob result = %+v, want %q", result, want)
	}
}

func TestGlobLiteralSymlinkPrefixHonorsPermissions(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		"src/sub/public.txt":    "",
		"src/sub/private.txt":   "",
		"src/denied/more/a.txt": "",
		".ssh/fixture.txt":      "",
	})
	for name, target := range map[string]string{"alias": "src", "deep": "src/denied/more", "credentials": ".ssh"} {
		createTestSymlink(t, filepath.Join(dir, filepath.FromSlash(target)), filepath.Join(dir, name))
	}
	s.Config.Permissions.Deny = []string{"glob(alias/sub/private.txt)", "glob(src/denied)"}
	s.Config.Permissions.Ask = []string{"glob(src/denied/more/*.txt)"}
	for _, tc := range []struct {
		pattern, want string
	}{
		{"alias/sub/*.txt", "src/sub/public.txt\n" + searchNote(1)},
		{"deep/*.txt", "No files found\n" + searchNote(1)},
		{"credentials/*.txt", "No files found"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			result := globTool(t.Context(), s, dir, wire.Object{"pattern": tc.pattern})
			if result.IsError || result.Content != tc.want {
				t.Fatalf("got %q (error=%t), want %q", result.Content, result.IsError, tc.want)
			}
		})
	}
}

func TestSearchCountsOnlyExcludedFileCandidates(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		"targets/directory/child.txt": "needle\n",
		"targets/file.txt":            "needle\n",
	})
	for name, target := range map[string]string{
		"directory-link": "targets/directory",
		"file-link":      "targets/file.txt",
		"missing-link":   "targets/missing.txt",
	} {
		createTestSymlink(t, filepath.Join(dir, filepath.FromSlash(target)), filepath.Join(dir, name))
	}
	for _, deny := range []string{"read(file-link)", "read(targets/file.txt)"} {
		t.Run(deny, func(t *testing.T) {
			s.Config.Permissions.Deny = []string{"read(directory-link)", "read(missing-link)", deny}
			glob := globTool(t.Context(), s, dir, wire.Object{"pattern": "*-link"})
			if want := "No files found\n" + searchNote(1); glob.IsError || glob.Content != want {
				t.Errorf("glob: got %+v, want %q", glob, want)
			}
			grep := grepTool(t.Context(), s, dir, wire.Object{"pattern": "needle", "glob": "*-link"})
			if want := "No matches found\n" + searchNote(1); grep.IsError || grep.Content != want {
				t.Errorf("grep: got %+v, want %q", grep, want)
			}
		})
	}
}

func TestSearchIgnoreReadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		file   string
		prefix string
		limit  int
		other  map[string]string
		atMax  string
	}{
		{"gitignore", ".gitignore", "hidden.txt\n#", 1 << 20, nil, "sub/hidden.txt\nsub/plain.txt\n"},
		{"exclude", ".git/info/exclude", "hidden.txt\n#", 1 << 20, nil, "sub/hidden.txt\nsub/plain.txt\n"},
		{"worktree gitdir", ".git", "gitdir: metadata", 64 << 10, map[string]string{
			"metadata/info/exclude": "hidden.txt\n",
		}, "sub/hidden.txt\nsub/plain.txt\n"},
		{"worktree commondir", "metadata/commondir", "../shared", 64 << 10, map[string]string{
			".git":                  "gitdir: metadata\n",
			"metadata/info/exclude": "plain.txt\n",
			"shared/info/exclude":   "hidden.txt\n",
		}, "sub/hidden.txt\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"sub/hidden.txt": "needle\n", "sub/plain.txt": "needle\n"}
			for path, contents := range tc.other {
				files[path] = contents
			}
			contents := tc.prefix + strings.Repeat(" ", tc.limit-len(tc.prefix))
			files[tc.file] = contents[:tc.limit-1]
			if tc.file == ".gitignore" {
				files[".git/info/exclude"] = ""
			}
			dir, scope := globFixture(t, files)
			root := filepath.Join(dir, "sub")
			check := func(want string) {
				t.Helper()
				glob := globTool(t.Context(), scope, root, wire.Object{"pattern": "*.txt"})
				if glob.IsError || glob.Content != want {
					t.Errorf("glob: got %+v, want %q", glob, want)
				}
				grep := grepTool(t.Context(), scope, root, wire.Object{"pattern": "needle", "glob": "*.txt"})
				if grep.IsError || grep.Content != want {
					t.Errorf("grep: got %+v, want %q", grep, want)
				}
			}
			check("sub/plain.txt\n")
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			check(tc.atMax)
		})
	}
}

func TestSearchUsesRepositoryExcludesFromSubdirectory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{
			"linked worktree",
			map[string]string{
				".git":                                 " \tgitdir:\tmetadata/worktrees/current\r\n",
				"metadata/worktrees/current/commondir": "../../shared\n",
				"metadata/worktrees/current/info/exclude": "kept.txt\n",
				"metadata/shared/info/exclude":            "excluded.txt\n",
			},
		},
		{
			"ordinary repository",
			map[string]string{
				".git/commondir":     "../other\n",
				".git/info/exclude":  "excluded.txt\n",
				"other/info/exclude": "kept.txt\n",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files[".gitignore"] = "/sub/ignored.txt\n"
			tc.files["sub/ignored.txt"] = "needle\n"
			tc.files["sub/excluded.txt"] = "needle\n"
			tc.files["sub/kept.txt"] = "needle\n"
			dir, s := globFixture(t, tc.files)
			root := filepath.Join(dir, "sub")
			glob := globTool(t.Context(), s, root, wire.Object{"pattern": "*.txt"})
			if glob.IsError || glob.Content != "sub/kept.txt\n" {
				t.Fatalf("glob: %+v", glob)
			}
			grep := grepTool(t.Context(), s, root, wire.Object{"pattern": "needle", "glob": "*.txt"})
			if grep.IsError || grep.Content != "sub/kept.txt\n" {
				t.Fatalf("grep: %+v", grep)
			}
		})
	}
}

func TestSearchReportsInvalidRoot(t *testing.T) {
	_, s := globFixture(t, map[string]string{"regular.txt": "needle\n"})
	k := &Kernel{}
	for _, tool := range []string{"glob", "grep"} {
		ancestorError := "NotDir"
		if runtime.GOOS == "windows" || (runtime.GOOS == "darwin" && tool == "grep") {
			ancestorError = "FileNotFound"
		}
		for _, tc := range []struct{ path, diagnostic string }{
			{"missing/sub", "FileNotFound"},
			{"regular.txt/sub", ancestorError},
		} {
			result := k.dispatch(t.Context(), s, wire.Block{
				Name: tool, Input: wire.Object{"pattern": "needle", "path": tc.path},
			})
			want := "cannot search " + tc.path + ": " + tc.diagnostic
			if !result.IsError || result.Content != want {
				t.Fatalf("%s %s: got %+v, want %q", tool, tc.path, result, want)
			}
		}
	}
}

func TestGitIgnoreTrailingSpacesAfterEscapedBackslashes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file names with backslash or trailing space are unavailable on Windows")
	}
	dir, s := globFixture(t, map[string]string{
		".gitignore": "odd\\ \n" + "even\\\\ \n",
		"odd ":       "",
		"odd":        "",
		"even\\":     "",
		"even\\ ":    "",
	})
	result := globTool(t.Context(), s, dir, wire.Object{"pattern": "{odd*,even*}"})
	if result.IsError || result.Content != strings.Join([]string{"even\\ ", "odd", ""}, "\n") {
		t.Fatalf("gitignore matched the wrong file names: %+v", result)
	}
}
