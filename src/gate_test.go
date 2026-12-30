package ada

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestAlwaysApprovalUpdatesLiveRulesAndPreservesSavedProjects(t *testing.T) {
	for _, test := range []struct {
		name, saved string
		wantSaved   bool
	}{
		{"valid entries", `{"unrelated":{"extra":9007199254740993},"unrelated-scalar":9}`, true},
		{"invalid current entry", `{"%s":{"permissions":{"allow":null}}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			k := &Kernel{
				Config: Config{env: environment{"XDG_CONFIG_HOME": filepath.Join(dir, "config")}},
				sinks:  map[string]func(Update){},
			}
			cwd := filepath.Join(dir, "project{fixture}")
			if err := os.Mkdir(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(k.Config.env.configDir(), "projects.json")
			saved := test.saved
			if !test.wantSaved {
				path, err := json.Marshal(cwd)
				if err != nil {
					t.Fatal(err)
				}
				saved = strings.Replace(saved, `"%s"`, string(path), 1)
			}
			writeConfigFixture(t, file, saved)
			var notices []string
			defer k.SubscribeNotices(func(u Update) { notices = append(notices, u.Text) })()
			calls := 0
			s := Scope{
				Session: Session{CWD: cwd},
				Config:  Config{PermissionMode: "ask", env: k.Config.env},
				Approve: func(context.Context, Ask) Answer {
					calls++
					return Always
				},
			}
			target := filepath.Join(cwd, "report.txt")
			for range 2 {
				if err := k.authorize(t.Context(), s, "edit", "report.txt", target, "", true); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 1 || len(notices) != 1 {
				t.Fatalf("wanted one approval and one save notice, got %d and %v", calls, notices)
			}
			// Rules anchored to the first workspace must not match the same name elsewhere.
			s.Session.CWD = filepath.Join(dir, "other")
			s.Approve = nil
			if err := k.authorize(t.Context(), s, "edit", "report.txt", filepath.Join(s.Session.CWD, "report.txt"), "", true); err == nil {
				t.Fatal("the previous workspace's file approval carried over")
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantSaved {
				root := configObject(data)
				project := configObject(root[cwd])
				allow := configArray(configObject(project["permissions"])["allow"])
				if len(allow) != 1 || configString(allow[0]) != "edit(*)" ||
					string(configObject(root["unrelated"])["extra"]) != "9007199254740993" || string(root["unrelated-scalar"]) != "9" ||
					notices[0] != "always allowing edit(*) (saved to "+file+")" {
					t.Fatalf("saved rules = %s, notice = %q", data, notices[0])
				}
			} else if string(data) != saved || notices[0] != "could not save the rule to projects.json: NotAnObject" {
				t.Fatalf("invalid saved config should be preserved, got %s, notice = %q", data, notices[0])
			}
		})
	}
}

func TestShellWritePathsShareOneApproval(t *testing.T) {
	base, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd, temp := filepath.Join(base, "workspace"), filepath.Join(base, "temp")
	output, sibling := filepath.Join(base, "output"), filepath.Join(base, "sibling")
	for _, path := range []string{cwd, temp, output, sibling} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, temp)
	}
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	k := &Kernel{}
	s := Scope{Session: Session{CWD: cwd}, Config: Config{PermissionMode: "ask", Network: true, Sandbox: "off", WriteRoots: []string{cwd}}}
	command := "echo permitted"
	call := wire.Block{Name: "bash", Input: wire.Object{"command": command, "write_paths": []any{output, cwd, temp, output}}}
	var asks []Ask
	s.Approve = func(_ context.Context, ask Ask) Answer {
		asks = append(asks, ask)
		return Always
	}
	if result := k.dispatch(t.Context(), s, call); result.IsError || !strings.Contains(result.Content, "permitted") {
		t.Fatalf("approved command returned %+v", result)
	}
	want := []string{"bash(echo permitted *)", "edit(" + filepath.ToSlash(output) + "/**)"}
	if len(asks) != 1 || asks[0].Summary != command || !slices.Equal(asks[0].Rules, want) || !slices.Equal(asks[0].WritePaths, []string{output}) {
		t.Fatalf("expected one approval for the command and its new write root, got %+v", asks)
	}
	cfg, err := LoadConfig(cwd)
	if err != nil || !slices.Equal(cfg.Permissions.Allow, want) {
		t.Fatalf("saved project rules = %v, err = %v", cfg.Permissions.Allow, err)
	}
	s.Config.Permissions = cfg.Permissions
	if result := k.dispatch(t.Context(), s, call); result.IsError || len(asks) != 1 {
		t.Fatalf("saved rules did not cover the repeated call, result = %+v, asks = %d", result, len(asks))
	}
	s.Config.Permissions.Allow = []string{want[0], "edit(~/output/**)"}
	if result := k.dispatch(t.Context(), s, call); result.IsError || len(asks) != 1 {
		t.Fatalf("home-relative rules did not cover the call, result = %+v, asks = %d", result, len(asks))
	}
	call.Input["write_paths"] = []any{sibling}
	s.Approve = func(_ context.Context, ask Ask) Answer {
		asks = append(asks, ask)
		return Deny
	}
	result := k.dispatch(t.Context(), s, call)
	siblingRule := "edit(" + filepath.ToSlash(sibling) + "/**)"
	if !result.IsError || result.framed("bash") != "permission denied: the user denied this call" ||
		len(asks) != 2 || !slices.Equal(asks[1].Rules, []string{siblingRule}) {
		t.Fatalf("a new directory should require its own approval, result = %+v, asks = %+v", result, asks)
	}
}

func TestShellWritePathsCannotExpandGuardedOrNarrowedRoots(t *testing.T) {
	base, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config")
	t.Setenv("XDG_CONFIG_HOME", config)
	k := &Kernel{}
	s := Scope{Session: Session{CWD: base}, Config: Config{PermissionMode: "yolo", Network: true, Sandbox: "off"}, Approve: func(context.Context, Ask) Answer {
		t.Error("a hard limit must deny before approval")
		return Allow
	}}
	if err := k.authorize(t.Context(), s, "bash", "echo example", "", "", true, config); err == nil || !strings.Contains(err.Error(), "would cover a credential store or ada's own config") {
		t.Fatalf("writing to the configuration parent returned %v", err)
	}
	s.writeRootsNarrowed = true
	if err := k.authorize(t.Context(), s, "bash", "echo example", "", "", true, filepath.Join(base, "outside")); err == nil || !strings.Contains(err.Error(), "outside this agent's write roots") {
		t.Fatalf("expanding a narrowed scope returned %v", err)
	}
}

func TestFileWritePermissionsHonorNarrowedRoots(t *testing.T) {
	root, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(root, "worktree")
	inside := filepath.Join(worktree, "note.txt")
	outside := filepath.Join(root, "note.txt")
	k := &Kernel{}
	s := Scope{
		Session:            Session{CWD: worktree},
		Config:             Config{PermissionMode: "yolo", WriteRoots: []string{worktree}},
		writeRootsNarrowed: true,
	}
	for _, tool := range []string{"write", "edit"} {
		if err := k.authorize(t.Context(), s, tool, inside, inside, "", false); err != nil {
			t.Errorf("%s within the write roots: %v", tool, err)
		}
		want := "permission denied: " + outside + " is outside this agent's write roots"
		if err := k.authorize(t.Context(), s, tool, outside, outside, "", true); err != approvalFailure(want) {
			t.Errorf("%s outside the write roots: got %v, want %q", tool, err, want)
		}
	}
	if err := k.authorize(t.Context(), s, "read", outside, outside, "", false); err != nil {
		t.Errorf("read outside the write roots: %v", err)
	}
}

func TestDirectoryReadDistinguishesApprovedAndHiddenEntries(t *testing.T) {
	_, s := globFixture(t, map[string]string{"src/demo.go": "package demo", "src/project/a.txt": "fixture"})
	k := &Kernel{}
	for _, tc := range []struct {
		name      string
		ask       []string
		approvals int
		want      string
	}{
		{"directory", []string{"read", "read(src/**)"}, 1, "demo.go\nproject/\n"},
		{"children only", []string{"read(src/*)"}, 0, searchNote(2)},
		{"specific child", []string{"read(src/demo.go)", "read"}, 1, "project/\n" + searchNote(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.Config.Permissions.Ask = tc.ask
			var approvals int
			s.Approve = func(context.Context, Ask) Answer {
				approvals++
				return Allow
			}
			r := k.dispatch(t.Context(), s, wire.Block{Name: "read", Input: wire.Object{"path": "src"}})
			if r.IsError || r.Content != tc.want || approvals != tc.approvals {
				t.Fatalf("read = %+v, approvals = %d, want %q and %d approvals", r, approvals, tc.want, tc.approvals)
			}
		})
	}
}

func TestApprovedDirectoryReadKeepsChildRestrictions(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		"src/demo.go":        "package demo",
		"src/project/a.txt":  "fixture",
		"src/review.txt":     "fixture",
		"src/denied.txt":     "fixture",
		"src/.env":           "fixture",
		"outside/secret.txt": "fixture",
	})
	createTestSymlink(t, filepath.Join(dir, "src"), filepath.Join(dir, "alias"))
	createTestSymlink(t, filepath.Join(dir, "outside", "secret.txt"), filepath.Join(dir, "src", "link"))
	s.Config.PermissionMode = "yolo"
	k := &Kernel{}
	for _, tt := range []struct{ path, rule string }{
		{"src", "read"}, {"src", "*"}, {"src", "read(src/**)"}, {"alias", "read(alias/**)"}, {"alias", "read(src/**)"},
	} {
		t.Run(tt.path+"/"+tt.rule, func(t *testing.T) {
			ask := []string{tt.rule, "read(" + tt.path + "/review.txt)", "read(outside/**)"}
			s.Config.Permissions = Rules{Ask: slices.Clone(ask), Deny: []string{"read(src/denied.txt)"}}
			var approvals int
			s.Approve = func(context.Context, Ask) Answer {
				approvals++
				return Allow
			}
			read := func(path string) ToolResult {
				return k.dispatch(t.Context(), s, wire.Block{Name: "read", Input: wire.Object{"path": path}})
			}
			result := read(tt.path)
			if result.IsError || result.Content != "demo.go\nproject/\n"+searchNote(4) || approvals != 1 {
				t.Fatalf("directory read = %+v, approvals = %d", result, approvals)
			}
			if !slices.Equal(s.Config.Permissions.Ask, ask) {
				t.Fatalf("directory read changed configured rules: %v", s.Config.Permissions.Ask)
			}
			if r := read(tt.path + "/demo.go"); r.IsError || approvals != 2 {
				t.Fatalf("file read = %+v, approvals = %d", r, approvals)
			}
		})
	}
}

func TestFilePermissionPatternsAcrossFileTools(t *testing.T) {
	dir, s := globFixture(t, map[string]string{
		"src/direct.txt":     "fixture\n",
		"lib/nested/doc.txt": "fixture\n",
		"src/approval.md":    "fixture\n",
		"outside/public.txt": "fixture\n",
	})
	k := &Kernel{}
	s.Config.PermissionMode = "yolo"
	s.Config.Permissions = Rules{
		Deny: []string{" read( ./{src,lib}/**/*.txt ) "},
		Ask:  []string{"read(src/approval.md)"},
	}
	call := func(tool string, input wire.Object) ToolResult {
		return k.dispatch(t.Context(), s, wire.Block{Name: tool, Input: input})
	}
	if result := call("read", wire.Object{"path": "./src/direct.txt"}); !result.IsError || !strings.Contains(result.Content, "denied by permission rule") {
		t.Fatalf("direct read was not denied: %+v", result)
	}
	if result := call("read", wire.Object{"path": filepath.Join(dir, "src", "approval.md")}); !result.IsError || !strings.Contains(result.Content, "no interactive client is attached") {
		t.Fatalf("ask rule on the absolute target was ignored: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "SRC", "DIRECT.TXT")); err == nil {
		result := call("read", wire.Object{"path": "SRC/DIRECT.TXT"})
		if !result.IsError || !strings.Contains(result.Content, "denied by permission rule") {
			t.Fatalf("alternate case bypassed a deny rule: %+v", result)
		}
	}
	var ask Ask
	s.Approve = func(_ context.Context, pending Ask) Answer {
		ask = pending
		return Allow
	}
	result := call("read", wire.Object{"path": "src/approval.md"})
	if result.IsError || !slices.Equal(ask.Rules, []string{"read(src/**)"}) {
		t.Fatalf("read approval did not offer a directory rule: %+v, %+v", result, ask)
	}
	s.Approve = nil
	for _, tc := range []struct {
		tool string
		args wire.Object
		want string
	}{
		{"glob", wire.Object{"pattern": "**/*.{txt,md}"}, "outside/public.txt\n" + searchNote(3)},
		{"grep", wire.Object{"pattern": "^fixture$"}, "outside/public.txt\n" + searchNote(3)},
	} {
		if result := call(tc.tool, tc.args); result.IsError || result.Content != tc.want {
			t.Errorf("%s returned %q (error=%t), want %q", tc.tool, result.Content, result.IsError, tc.want)
		}
	}
	blocks, notes := mentions(s, "@src/direct.txt @outside/public.txt")
	if len(blocks) != 1 || !strings.Contains(blocks[0].Text, "outside/public.txt") ||
		!strings.Contains(notes, "@src/direct.txt not attached (denied by read( ./{src,lib}/**/*.txt ))") {
		t.Fatalf("attachment permission: %s, %s", wire.JSON(blocks), notes)
	}
}

func TestFilePermissionRulesAnchorAndQuotePaths(t *testing.T) {
	base, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	cwd := filepath.Join(base, "work{one,two}")
	target := filepath.Join(cwd, "reports", "doc.txt")
	t.Run("relative rules stop at workspace boundary", func(t *testing.T) {
		rules := []string{"read(./**/doc.txt)"}
		call := permissionCall{tool: "read", cwd: cwd, path: target}
		if got := call.matchingRule(rules, true); got != rules[0] {
			t.Fatalf("workspace with literal braces: got %q", got)
		}
		call.path = filepath.Join(base, "workone", "reports", "doc.txt")
		if got := call.matchingRule(rules, true); got != "" {
			t.Fatalf("relative rule matched a sibling workspace: %q", got)
		}
	})
	t.Run("tilde resolves to home", func(t *testing.T) {
		call := permissionCall{tool: "read", cwd: cwd, path: filepath.Join(base, "other", "doc.txt")}
		rules := []string{"read(~/other/doc.txt)"}
		if got := call.matchingRule(rules, true); got != rules[0] {
			t.Fatalf("home-relative rule: got %q", got)
		}
	})
	t.Run("an alias can restrict access", func(t *testing.T) {
		call := permissionCall{tool: "edit", arg: "alias.txt", cwd: cwd, path: target}
		rule := []string{"edit(alias.txt)"}
		if got := call.matchingRule(rule, true); got != rule[0] {
			t.Fatalf("alias restriction: got %q", got)
		}
		if got := call.matchingRule(rule, false); got != "" {
			t.Fatalf("alias allow covers a different resolved file: got %q", got)
		}
	})
	t.Run("saved allow selects the literal directory", func(t *testing.T) {
		call := permissionCall{tool: "edit", cwd: cwd, path: filepath.Join(cwd, "{reports,drafts}", "doc.txt")}
		rules := alwaysRules("edit", "", call.path, cwd)
		if len(rules) != 1 || call.matchingRule(rules, false) == "" {
			t.Fatalf("saved allow does not match its path: %v", rules)
		}
		call.path = filepath.Join(cwd, "reports", "doc.txt")
		if got := call.matchingRule(rules, false); got != "" {
			t.Fatalf("saved allow matches a different directory: %q", got)
		}
	})
}
