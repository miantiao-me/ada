package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ada "github.com/miantiao-me/ada/src"
)

const modelRegistry = `{"fixture":{"api":"openai-completions","base_url":"https://example.invalid/v1","models":{"available":{"name":"Available"}}}}`

func isolateModelCommandTest(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ADA_OFFLINE", "")
	t.Setenv("ADA_MOCK_SCRIPT", "")
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keychain.json"))
}

func runModels(t *testing.T, model string, args ...string) (int, string, string) {
	t.Helper()
	var out, stderr strings.Builder
	code := Run(t.Context(), append([]string{"--no-save", "-m", model, "models"}, args...), nil, &out, &stderr)
	return code, out.String(), stderr.String()
}

func TestCLIAttachReportsUnreadableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file permissions and an unprivileged process")
	}
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	const name = "unreadable"
	if err := os.Mkdir(name, 0100); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(name, 0700)
	var out, stderr strings.Builder
	args := []string{"--no-save", "--no-plugins", "-p", "Fixture prompt.", "--file", name}
	if code := Run(t.Context(), args, nil, &out, &stderr); code != 2 || out.Len() != 0 ||
		stderr.String() != "ada: cannot attach unreadable: AccessDenied\n" {
		t.Fatalf("attachment: exit=%d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
}

func TestCLIResolvesStoreAndCatalogThroughParentSymlink(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("ADA_DB", "")
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	anchor := filepath.Join(target, "anchor")
	if err := os.Mkdir(anchor, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(anchor, "alias"); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		t.Fatal(err)
	}
	for root, label := range map[string]string{target: "Linked", workspace: "Other"} {
		store, err := ada.OpenStore(filepath.Join(root, "ada", "ada.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		session, err := store.NewSession(workspace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Append(t.Context(), session.ID, "user", map[string]string{"text": "hello"}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if err := store.Title(session.ID, label+" workspace session"); err != nil {
			t.Fatal(err)
		}
		catalog := strings.ReplaceAll(modelRegistry, "available", strings.ToLower(label))
		if err := os.WriteFile(filepath.Join(root, "ada", "catalog.json"), []byte(catalog), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sep := string(filepath.Separator)
	root := "alias" + sep + ".."
	path := root + sep + "ada" + sep + "ada.db"
	t.Setenv("XDG_DATA_HOME", workspace+sep+root)
	t.Setenv("XDG_CACHE_HOME", workspace+sep+root)
	for _, name := range []string{"--db", "ADA_DB", "XDG_DATA_HOME"} {
		t.Run(name, func(t *testing.T) {
			args := []string{"sessions", "--all"}
			switch name {
			case "--db":
				args = append(args, "--db", path)
			case "ADA_DB":
				t.Setenv("ADA_DB", path)
			}
			var out, stderr strings.Builder
			if code := Run(t.Context(), args, nil, &out, &stderr); code != 0 || !strings.Contains(out.String(), "Linked workspace session") {
				t.Fatalf("sessions: exit %d, stdout %q, stderr %q", code, &out, &stderr)
			}
		})
	}
	if code, out, stderr := runModels(t, ada.DefaultModel, "fixture/", "--all"); code != 0 || !strings.Contains(out, "fixture/linked") {
		t.Fatalf("models: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	t.Run("sessions use the named database", func(t *testing.T) {
		t.Setenv("ADA_DB", "")
		database := filepath.Join(target, "ada", "ada.db")
		name := "saved-session.db"
		if err := os.Symlink(database, filepath.Join(target, name)); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create database symlink: %v", err)
			}
			t.Fatal(err)
		}
		store, err := ada.OpenStore(root + sep + name)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		sessions, err := store.List("", "", 1)
		if err != nil || len(sessions) != 1 || sessions[0].Title != "Linked workspace session" {
			t.Fatalf("sessions from the linked database = %v, %v", sessions, err)
		}
	})
}

func TestCLIPromptRouting(t *testing.T) {
	isolateModelCommandTest(t)
	for _, tc := range []struct {
		args                 []string
		prompt, mode, output string
	}{
		{[]string{"--mode", "ask", "-p", "help", "--json"}, "help", "ask", "json"},
		{[]string{"--read-only", "--", "models", "--all"}, "models --all", "read-only", "text"},
		{[]string{"--mode=auto", "-y", "--print=version"}, "version", "auto", "text"},
		{[]string{"--read-only", "--mode=read-only", "--json", "--output-format=json", "hello"}, "hello", "read-only", "json"},
		{[]string{"--yes=false", "--mode=read-only", "--json=false", "--output-format=text", "hello"}, "hello", "read-only", "text"},
		{[]string{"--no-save=false", "--db", "save.db", "hello"}, "hello", "", "text"},
		{[]string{"write", "tests"}, "write tests", "", "text"},
		{[]string{"hello"}, "hello", "", "text"},
		{[]string{"report", "the", "results"}, "report the results", "", "text"},
	} {
		o, err := parse(tc.args)
		if err != nil || o.command != "" || o.prompt != tc.prompt || o.mode != tc.mode || o.output != tc.output {
			t.Errorf("%v: command %q, prompt %q, mode %q, output %q, err %v", tc.args, o.command, o.prompt, o.mode, o.output, err)
		}
	}
}

func TestCLIManagementOutput(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	for _, tc := range []struct {
		args, message string
		status        int
	}{
		{"--json sessions --all", "", 0},
		{"sessions --live --json", "", 0},
		{"waits --output-format=json", "", 0},
		{"mcp list --json", "", 0},
		{"log --json", "no such session", 1},
		{"mcp resources --json", "usage: ada mcp list [--json]", 2},
		{"checkpoint export s --json", "checkpoint does not support JSON output", 2},
		{"export s html --json", "conflicting output formats", 2},
		{"sessions --output-format=stream-json", "use --json for management commands", 2},
	} {
		var out, stderr strings.Builder
		args := append([]string{"--no-save", "--no-plugins"}, strings.Fields(tc.args)...)
		code := Run(t.Context(), args, nil, &out, &stderr)
		if code != tc.status || code == 0 && !json.Valid([]byte(out.String())) ||
			code != 0 && (out.Len() != 0 || !strings.Contains(stderr.String(), tc.message)) {
			t.Errorf("%s: exit=%d, stdout=%q, stderr=%q", tc.args, code, &out, &stderr)
		}
	}
}

func TestCLIClean(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("ADA_DB", filepath.Join(t.TempDir(), "sessions.db"))
	store, err := ada.OpenStore(ada.DefaultDB())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err = ada.ResolvePath(cwd, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cwd, cwd, t.TempDir()} {
		s, err := store.NewSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Append(t.Context(), s.ID, "user", "private input", 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args string, wantCode, left int) string {
		t.Helper()
		var out, stderr strings.Builder
		code := Run(t.Context(), strings.Fields(args), nil, &out, &stderr)
		rows, err := store.Recent("", 10)
		if code != wantCode || err != nil || len(rows) != left || strings.Contains(out.String(), "private input") {
			t.Fatalf("%s: exit %d, left %d (%v), stdout %q, stderr %q", args, code, len(rows), err, &out, &stderr)
		}
		return out.String()
	}
	for _, args := range []string{"--delete", "--days 0 --delete", "--keep -1", "--days 7 --keep 1 --delete", "--days 999999999 --delete", "--days 0x10 --delete"} {
		run("clean "+args, 2, 3)
	}
	for _, args := range []string{"clean --keep 1", "-y clean --keep 1", "clean --yes --keep 1"} {
		if output := run(args+" --json", 0, 3); !json.Valid([]byte(output)) || !strings.Contains(output, `"preview":true`) {
			t.Fatalf("unexpected preview %q", output)
		}
	}
	for _, flag := range []string{"--days", "--keep"} {
		opt, err := parse([]string{"clean", flag, "010"})
		if err != nil || opt.clean.Days+opt.clean.Keep != 10 {
			t.Fatalf("%s 010: %+v, %v", flag, opt.clean, err)
		}
	}
	run("clean --days 08 --delete", 0, 3)
	run("clean --keep 1 --delete", 0, 2)
	run("clean --keep 1 --all --delete --json", 0, 1)
}

func TestCLIRejectsEmptyOptionValuesBeforeInference(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	dir := t.TempDir()
	script := filepath.Join(dir, "mock.jsonl")
	if err := os.WriteFile(script, []byte(`{"text":"not JSON"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADA_MOCK_SCRIPT", script)
	t.Setenv("ADA_MOCK_RECORD", filepath.Join(dir, "requests"))
	t.Setenv("ADA_DB", filepath.Join(dir, "sessions.db"))
	for _, args := range [][]string{
		{"--file", ".", "--file", ""}, {"--image="}, {"--plugin", ""}, {"--write-root="},
		{"--db", ""}, {"--schema", ""}, {"--profile="}, {"acp", "--schema="}, {"serve", "--profile="},
	} {
		if args[0] == "acp" || args[0] == "serve" {
			if _, err := parse(args); err == nil {
				t.Errorf("accepted %q", args)
			}
			continue
		}
		var out, stderr strings.Builder
		code := Run(t.Context(), append(args, "-p", "Read this"), nil, &out, &stderr)
		flag, _, _ := strings.Cut(args[0], "=")
		if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), flag) {
			t.Errorf("%q: exit=%d, stdout=%q, stderr=%q", args, code, &out, &stderr)
		}
	}
	if _, err := os.Stat(os.Getenv("ADA_MOCK_RECORD")); !os.IsNotExist(err) {
		t.Fatalf("unexpected model request: %v", err)
	}
}

func TestACPTerminalAuthUsesProviderLogin(t *testing.T) {
	o, err := parse([]string{"acp", "login", "codex"})
	if err != nil || o.command != "login" || len(o.args) != 1 || o.args[0] != "codex" {
		t.Fatalf("terminal login: %q %v, %v", o.command, o.args, err)
	}
}

func TestCLITaskFlagsAndSuggestions(t *testing.T) {
	for _, args := range [][]string{{"--profile", "research", "--max-steps", "5", "acp"}, {"serve", "--profile", "research", "--max-steps", "5"}} {
		o, err := parse(args)
		if err != nil || o.task.Profile != "research" || o.task.MaxSteps != 5 {
			t.Errorf("%v: %+v, %v", args, o.task, err)
		}
	}
	for word, want := range map[string]string{"logs": "log", "modles": "models"} {
		if _, err := parse([]string{word}); err == nil || !strings.Contains(err.Error(), "did you mean "+strconv.Quote(want)) {
			t.Errorf("%s: %v", word, err)
		}
	}
}

func TestCLIHandlesArgumentsAndSecretsBeforeProviderValidation(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ada")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{
		"providers":{"fixture":{"api":"invalid-api","base_url":"http://127.0.0.1:9"}}
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	in, err := os.CreateTemp(t.TempDir(), "credential")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if _, err := in.WriteString("fixture-value\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(t.TempDir(), "sessions.db")
	for _, tc := range []struct {
		args []string
		exit int
		out  string
		err  string
	}{
		{[]string{"--read-only", "--yolo", "-p", "write"}, 2, "", "ada: conflicting permission modes \"yolo\" and \"read-only\"\n"},
		{[]string{"--mode", "ask", "--mode", "auto", "-p", "write"}, 2, "", "ada: conflicting permission modes \"ask\" and \"auto\"\n"},
		{[]string{"--mode", "typo", "-p", "write"}, 2, "", "ada: --mode must be ask|auto|yolo|read-only\n"},
		{[]string{"--json", "--output-format", "text", "-p", "ask"}, 2, "", "ada: conflicting output formats\n"},
		{[]string{"-p", "first", "-p", "second"}, 2, "", "ada: provide only one prompt\n"},
		{[]string{"-p"}, 2, "", "ada: flag needs an argument: 'p' in -p\n"},
		{[]string{"-p", "", "--output-format", "json"}, 2, "", "ada: prompt is empty\n"},
		{[]string{"--prompt-file", "-", "-p", ""}, 2, "", "ada: cannot use both -p and --prompt-file\n"},
		{[]string{"-p", "ask", "--prompt-file", "-", "--print", "again"}, 2, "", "ada: cannot use both -p and --prompt-file\n"},
		{[]string{"--prompt-file", "-", "--steer-stdin"}, 2, "", "ada: --steer-stdin requires -p\n"},
		{[]string{"--print", " \t\n"}, 2, "", "ada: prompt is empty\n"},
		{[]string{"--prompt-file", "missing.txt"}, 2, "", "ada: cannot read prompt file missing.txt: FileNotFound\n"},
		{[]string{"secret", "set", "fixture"}, 0, "", "stored fixture in " + os.Getenv("ADA_KEYCHAIN_FILE") + "\n"},
	} {
		var out, stderr strings.Builder
		code := Run(t.Context(), append([]string{"--db", db}, tc.args...), in, &out, &stderr)
		if code != tc.exit || out.String() != tc.out || stderr.String() != tc.err {
			t.Errorf("%v: exit=%d, stdout=%q, stderr=%q", tc.args, code, &out, &stderr)
		}
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"models", "--help"}, {"help", "models"}} {
		var out, stderr strings.Builder
		want := "--mode"
		if len(args) == 2 {
			want = "--refresh"
		}
		if code := Run(t.Context(), append([]string{"--db", db}, args...), in, &out, &stderr); code != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("%q: exit=%d stdout=%q stderr=%q", args, code, &out, &stderr)
		}
		if len(args) == 1 && !strings.Contains(out.String(), "https://ada.agi.li/") {
			t.Errorf("%q: missing Ada website in help", args)
		}
	}
	if value, err := ada.GetSecret("fixture"); value != "fixture-value" || err != nil {
		t.Fatalf("failed to store the fixture credential: %v", err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("commands opened the database before initializing the kernel: %v", err)
	}
	var out, stderr strings.Builder
	args := []string{"--db", db, "sessions"}
	if code := Run(t.Context(), args, nil, &out, &stderr); code != 1 || out.Len() != 0 ||
		!strings.Contains(stderr.String(), `provider fixture: unknown api "invalid-api"`) {
		t.Fatalf("sessions with an invalid provider: exit=%d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatalf("session database was not opened before provider validation: %v", err)
	}
	damaged := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.WriteFile(damaged, []byte("Not a database."), 0600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := Run(t.Context(), []string{"--db", damaged, "sessions"}, nil, &out, &stderr); code != 1 ||
		stderr.String() != "ada: schema: file is not a database\n" {
		t.Fatalf("sessions with an invalid database and provider: exit=%d, stderr=%q", code, &stderr)
	}
}

func TestSessionsFormatsInvalidUTF8AndWideTitles(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := ada.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const cwd = "/workspace"
	invalidTitle, err := store.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), invalidTitle.ID, "user", map[string]string{"text": "old"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Title(invalidTitle.ID, strings.Repeat("\x80", 54)+" invalid title\nnext line"); err != nil {
		t.Fatal(err)
	}
	unicodeTitle, err := store.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), unicodeTitle.ID, "user", map[string]string{"text": "new"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	prefix := strings.Repeat("a", 39)
	if err := store.Title(unicodeTitle.ID, prefix+"猫\nnext line"); err != nil {
		t.Fatal(err)
	}
	var out, stderr strings.Builder
	code := Run(t.Context(), []string{"--db", path, "sessions", "--all"}, nil, &out, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("sessions: exit=%d, stderr=%q", code, stderr.String())
	}
	for _, line := range []string{
		"events  " + strings.Repeat(" ", 40) + "  " + cwd + "\n",
		"events  " + prefix + "   " + cwd + "\n",
	} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("sessions output missing %q:\n%s", line, out.String())
		}
	}
}

func TestSubscriptionCommandsValidateTheirStartupDependencies(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	model := "unavailable-provider/fixture"
	signedOut := "codex  not signed in · `ada login codex` (ChatGPT Plus, Pro, Business, Enterprise or Edu)\n" +
		"grok   not signed in · `ada login grok` (SuperGrok or X Premium)\n" +
		"magpie  not signed in · `ada login magpie` (gateway)\n"
	for _, tc := range []struct {
		args []string
		exit int
		out  string
		err  string
	}{
		{[]string{"login"}, 0, signedOut, ""},
		{[]string{"-m", "grok/grok-4.7", "usage"}, 1, "", "ada: not signed in (`ada login codex` or `ada login grok` or `ada login magpie`)\n"},
	} {
		var out, stderr strings.Builder
		args := append([]string{"--no-save", "-m", model}, tc.args...)
		if code := Run(t.Context(), args, nil, &out, &stderr); code != tc.exit || out.String() != tc.out || stderr.String() != tc.err {
			t.Errorf("%v: exit=%d, stdout=%q, stderr=%q", tc.args, code, &out, &stderr)
		}
	}
	damaged := filepath.Join(t.TempDir(), "sessions.db")
	const content = "This file is not a SQLite database."
	if err := os.WriteFile(damaged, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"sessions"}, {"login"}, {"logout", "codex"}, {"usage"}} {
		var out, stderr strings.Builder
		args := append([]string{"--db", damaged, "-m", model}, command...)
		if code := Run(t.Context(), args, nil, &out, &stderr); code != 1 || out.Len() != 0 ||
			stderr.String() != "ada: schema: file is not a database\n" {
			t.Errorf("%v: exit=%d, stdout=%q, stderr=%q", command, code, &out, &stderr)
		}
	}
	if data, err := os.ReadFile(damaged); string(data) != content || err != nil {
		t.Fatalf("startup modified the damaged database: %v", err)
	}
}

func TestCheckpointExportPaths(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	db := filepath.Join(t.TempDir(), "sessions.db")
	run := func(args ...string) (int, string, string) {
		var out, stderr strings.Builder
		code := Run(t.Context(), append([]string{"--db", db, "checkpoint"}, args...), nil, &out, &stderr)
		return code, out.String(), stderr.String()
	}
	if err := os.WriteFile("checkpoint.json", []byte(`{"format":"ada-checkpoint","version":2,"session":{"id":"s_fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run("import", "checkpoint.json"); code != 0 {
		t.Fatalf("import checkpoint: exit %d, stderr %q", code, stderr)
	}
	if err := os.WriteFile("regular", []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	parentError, emptyError := "NotDir", "FileNotFound"
	if runtime.GOOS == "windows" {
		parentError, emptyError = "FileNotFound", "IsDir"
	}
	for _, tc := range []struct{ path, reason string }{
		{".", "IsDir"}, {filepath.Join("regular", "export.json"), parentError}, {"", emptyError},
	} {
		code, out, stderr := run("export", "s_fixture", tc.path)
		if want := "ada: write failed: " + tc.reason + "\n"; code != 1 || out != "" || stderr != want {
			t.Errorf("export to %q: exit %d, stdout %q, stderr %q, want %q", tc.path, code, out, stderr, want)
		}
	}
	if content, err := os.ReadFile("regular"); err != nil || string(content) != "unchanged" {
		t.Fatalf("failed export changed its destination's parent: %q, %v", content, err)
	}
	if code, stdout, stderr := run("export", "s_fixture", "missing"+string(filepath.Separator)); code != 1 || stdout != "" || !strings.HasPrefix(stderr, "ada: write failed: ") {
		t.Fatalf("export to a missing directory: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if _, err := os.Stat("missing"); !os.IsNotExist(err) {
		t.Fatalf("failed export created its destination as a directory: %v", err)
	}
	t.Run("parent traversal through a symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows normalizes parent components before following links")
		}
		if err := os.MkdirAll("target/child", 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target/child", "alias"); err != nil {
			t.Fatal(err)
		}
		const path = "alias/../nested/export.json"
		if code, _, stderr := run("export", "s_fixture", path); code != 0 {
			t.Fatalf("export to %q: exit %d, stderr %q", path, code, stderr)
		}
		data, err := os.ReadFile("target/nested/export.json")
		if err != nil {
			t.Fatal(err)
		}
		if code, stdout, stderr := run("export", "s_fixture"); code != 0 || string(data) != stdout {
			t.Fatalf("file differs from stdout export: exit %d, stderr %q", code, stderr)
		}
		if _, err := os.Stat("nested"); !os.IsNotExist(err) {
			t.Fatalf("export created a directory at the wrong path: %v", err)
		}
	})
}

func TestOneShotPendingCheckpointReportsOnlyTheResult(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	db := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.WriteFile("fork.json", []byte(`{"format":"ada-checkpoint","version":2,"session":{"id":"s_child","head":"e_inherited"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr strings.Builder
	if code := Run(t.Context(), []string{"--db", db, "checkpoint", "import", "fork.json"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("import checkpoint: exit %d, stderr %q", code, stderr.String())
	}
	out.Reset()
	stderr.Reset()
	if code := Run(t.Context(), []string{"--db", db, "-s", "s_child", "-p", "Continue the fork.", "--output-format", "stream-json"}, nil, &out, &stderr); code != 1 || stderr.Len() != 0 {
		t.Fatalf("prompt before the parent is imported: exit %d, stderr %q", code, stderr.String())
	}
	var result ada.Result
	if err := json.Unmarshal([]byte(out.String()), &result); err != nil || result.Type != "result" || result.Error != "missing parent event: import the parent checkpoint first" || result.Steps != 0 {
		t.Fatalf("expected just the failed result, got %q", out.String())
	}
}

func TestOneShotReportsBusySession(t *testing.T) {
	cwd := t.TempDir()
	mock := filepath.Join(cwd, "mock.jsonl")
	if err := os.WriteFile(mock, []byte(`{"text":"Waiting for the first turn.","delay_ms":60000}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ada.LoadConfigWithEnvironment(cwd, []string{"HOME=" + cwd, "XDG_CONFIG_HOME=" + cwd, "ADA_OFFLINE=1", "ADA_MOCK_SCRIPT=" + mock})
	if err != nil {
		t.Fatal(err)
	}
	k, err := ada.Open(cwd, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	session, err := k.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := k.Start(ctx, session.ID, ada.Prompt{Text: "First turn."}); err != nil {
		t.Fatal(err)
	}
	const message = "a turn is already running on this session"
	for _, format := range []string{"json", "stream-json", "text"} {
		var out, stderr strings.Builder
		code := oneShot(t.Context(), k, session.ID, ada.Prompt{Text: "Second turn."}, options{output: format}, nil, &out, &stderr)
		if code != 1 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", format, code, out.String(), stderr.String())
		}
		if format == "text" {
			if out.Len() != 0 || stderr.String() != "ada: "+message+"\n" {
				t.Errorf("%s: stdout %q, stderr %q", format, out.String(), stderr.String())
			}
			continue
		}
		var result ada.Result
		if err := json.Unmarshal([]byte(out.String()), &result); err != nil || stderr.Len() != 0 || result != (ada.Result{
			Type: "result", Session: session.ID, Model: cfg.Model, Stop: "error", IsError: true, Error: message,
		}) {
			t.Errorf("%s: stdout %q, stderr %q, decoding error %v", format, out.String(), stderr.String(), err)
		}
	}
}

func TestOneShotJSONWritesSmallCostsInDecimal(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("FIXTURE_KEY", "fixture")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"Reply. \b\f\u007f <ok>"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		fmt.Fprint(w, "\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ada", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"model":"fixture/cost","titles":false,"providers":{"fixture":{"api":"openai-completions","base_url":"%s/v1","api_key_env":"FIXTURE_KEY","models":{"cost":{"cost":{"input":0.003,"output":0.005}}}}}}`, server.URL)
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		format string
		events int
	}{{"json", 1}, {"stream-json", 2}} {
		var out, stderr strings.Builder
		code := Run(t.Context(), []string{"--no-save", "--output-format", tc.format, "-p", "hi"}, nil, &out, &stderr)
		if code != 0 || stderr.Len() != 0 || strings.Count(out.String(), `"cost_usd":0.000000008}`) != tc.events {
			t.Errorf("%s: exit=%d, stdout=%q, stderr=%q", tc.format, code, out.String(), stderr.String())
		}
		if strings.Count(out.String(), `Reply. \u0008\u000c\u007f <ok>`) != tc.events {
			t.Errorf("%s: unexpected JSON escaping in %q", tc.format, out.String())
		}
	}
}

type failFirstWrite struct{ calls int }

func (w *failFirstWrite) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestOneShotStreamWriteFailure(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	script := filepath.Join(t.TempDir(), "reply.jsonl")
	if err := os.WriteFile(script, []byte(`{"text":"Reply."}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADA_MOCK_SCRIPT", script)
	var out failFirstWrite
	var stderr strings.Builder
	code := Run(t.Context(), []string{"--no-save", "--output-format", "stream-json", "-p", "hi"}, nil, &out, &stderr)
	if code != 1 || stderr.String() != "error: WriteFailed\n" || out.calls != 1 {
		t.Fatalf("exit=%d, writes=%d, stderr=%q", code, out.calls, stderr.String())
	}
}

func TestOneShotMockScriptValidation(t *testing.T) {
	for _, tc := range []struct {
		name, script, answer, problem string
		unavailableRecord             bool
	}{
		{"use valid fields", `{"text":["stale"],"tool":false,"delay_ms":"ignored","content":[{"type":"text","text":"Carried text."}]}`, "Carried text.", "", false},
		{"use valid content blocks", `{"content":[false,{"type":"text","text":"First."},{"type":"text","text":{}},42,{"type":"text","text":"Last."}]}`, "First.\n\nLast.", "", false},
		{"retain provider error", `{"error":"Fixture refused.","status":418.2}`, "", "HTTP 418: Fixture refused.", false},
		{"retain explicit zero status", `{"error":"Fixture refused.","status":0}`, "", "HTTP 0: Fixture refused.", false},
		{"name invalid line", "// A comment\n\n[]", "", "mock script line 1 is not valid", false},
		{"ignore unavailable recording", `{"text":"Expected reply."}`, "Expected reply.", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateModelCommandTest(t)
			t.Setenv("ADA_OFFLINE", "1")
			dir := t.TempDir()
			script := filepath.Join(dir, "mock.jsonl")
			if err := os.WriteFile(script, []byte(tc.script+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ADA_MOCK_SCRIPT", script)
			t.Setenv("ADA_MOCK_RECORD", "")
			if tc.unavailableRecord {
				t.Setenv("ADA_MOCK_RECORD", filepath.Join(dir, "missing", "requests.jsonl"))
			}
			var out, stderr strings.Builder
			code := Run(t.Context(), []string{"--no-save", "--output-format", "json", "-p", "Fixture prompt."}, nil, &out, &stderr)
			var result ada.Result
			err := json.Unmarshal([]byte(out.String()), &result)
			failed := tc.problem != ""
			wantCode := 0
			if failed {
				wantCode = 1
			}
			if err != nil || stderr.Len() != 0 || code != wantCode || result.Type != "result" || result.IsError != failed || result.Text != tc.answer || result.Error != tc.problem {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q, decode error=%v", code, out.String(), stderr.String(), err)
			}
		})
	}
}

func TestModelsResolvesCurrentModelBeforeListing(t *testing.T) {
	isolateModelCommandTest(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, modelRegistry)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)

	code, out, stderr := runModels(t, "available", "fixture")
	if code != 0 || !strings.Contains(out, "fixture/available") || !strings.Contains(out, "← current") || stderr != "" || requests.Load() != 1 {
		t.Fatalf("exit=%d, requests=%d, stdout=%q, stderr=%q", code, requests.Load(), out, stderr)
	}
	code, out, stderr = runModels(t, "unknown-provider/unavailable", "--refresh", "fixture")
	if code != 1 || out != "" || !strings.Contains(stderr, `unknown model "unknown-provider/unavailable"`) || requests.Load() != 1 {
		t.Fatalf("exit=%d, requests=%d, stdout=%q, stderr=%q", code, requests.Load(), out, stderr)
	}
}

func TestModelsFormatsMultibyteIDsAndLargePrices(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	cache := ada.ModelCatalogPath()
	if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
		t.Fatal(err)
	}
	const registry = `{"fixture":{"api":"openai-completions","base_url":"http://localhost:8123/v1","models":{
		"中文模型":{"context":64000,"max_output":4096,"cost":{"input":0.5,"output":1}},
		"🍜-café":{"cost":{"input":1e48,"output":0.1}}
	}}}`
	if err := os.WriteFile(cache, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runModels(t, "fixture/中文模型", "FIXTURE")
	want := "MODEL                                          API                   CONTEXT  MAX OUT    $/MTok in/out  \n" +
		"fixture/中文模型                               openai-completions      64.0k     4.1k        0.50/1.00   ← current\n" +
		"fixture/🍜-café                                openai-completions     128.0k    16.4k 1" + strings.Repeat("0", 48) + ".00/0.10  \n"
	if code != 0 || out != want || stderr != "" {
		t.Fatalf("models: exit=%d, stdout=%q, stderr=%q, want %q", code, out, stderr, want)
	}
}

func TestModelsCancellationReturnsInterruptedExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"explicit refresh", []string{"models", "--refresh"}},
		{"implicit refresh", []string{"models"}},
		{"startup model", []string{"-m", "fixture/unknown", "models"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateModelCommandTest(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				cancel()
				<-r.Context().Done()
			}))
			defer server.Close()
			t.Setenv("ADA_MODELS_URL", server.URL)
			var out, stderr strings.Builder
			code := Run(ctx, tc.flags, nil, &out, &stderr)
			if code != 130 || out.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("cancelled models: exit=%d, stdout=%q, stderr=%q", code, &out, &stderr)
			}
		})
	}
}

func TestProviderCatalogControlsModelResolutionAndDoctorInventory(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("XAI_API_KEY", "fixture-key")
	t.Setenv("XAI_BASE_URL", "")
	t.Setenv("UNLISTED_BASE_URL", "http://127.0.0.1:9/v1")

	for _, ref := range []string{"xai/fixture", "unlisted/fixture"} {
		code, out, stderr := runModels(t, ref)
		if code != 1 || out != "" || !strings.Contains(stderr, fmt.Sprintf("unknown model %q", ref)) {
			t.Errorf("model %s: exit=%d, stdout=%q, stderr=%q", ref, code, out, stderr)
		}
	}
	checkDoctor := func(ref string, want ...string) string {
		t.Helper()
		var out, stderr strings.Builder
		code := Run(t.Context(), []string{"--no-save", "-m", ref, "doctor"}, nil, &out, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("doctor %s: exit=%d, stderr=%q", ref, code, &stderr)
		}
		for _, line := range want {
			if !strings.Contains(out.String(), line) {
				t.Errorf("doctor %s: missing %q in %q", ref, line, &out)
			}
		}
		return out.String()
	}
	before := checkDoctor(ada.DefaultModel, "catalog     15 models in 11 providers (built-in only;")
	if strings.Contains(before, "xai(XAI_API_KEY)") {
		t.Error("doctor listed the environment key of a provider outside the catalog")
	}

	path := ada.ModelCatalogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const registry = `{"xai":{"api":"openai-responses","env":["XAI_API_KEY"],"models":{"fixture":{"name":"Fixture xAI"}}}}`
	if err := os.WriteFile(path, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	checkDoctor("xai/fixture", "endpoint    https://api.x.ai/v1\n", "credential  XAI_API_KEY\n",
		"catalog     16 models in 12 providers (catalog cache,", "xai(XAI_API_KEY)")
}

func TestModelsReportsFailedRefreshWithoutLosingTheCache(t *testing.T) {
	isolateModelCommandTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/invalid" {
			_, _ = io.WriteString(w, `{"unfinished":`)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	path := ada.ModelCatalogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(modelRegistry), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ path, message string }{
		{"/unavailable", "download failed"},
		{"/invalid", "the registry is not valid JSON"},
	} {
		t.Setenv("ADA_MODELS_URL", server.URL+tc.path)
		code, out, stderr := runModels(t, ada.DefaultModel, "--refresh", "fixture")
		if code != 1 || out != "" || stderr != "ada: could not refresh the model registry: "+tc.message+"\n" {
			t.Fatalf("%s: exit=%d, stdout=%q, stderr=%q", tc.path, code, out, stderr)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != modelRegistry {
			t.Fatalf("%s: cache=%q, err=%v", tc.path, got, err)
		}
	}
}

func TestMagpieDiscoversModelsOnlyAtTheSavedGateway(t *testing.T) {
	isolateModelCommandTest(t)
	cfg := ada.Config{}
	if base, token := cfg.GatewayDefaults("magpie"); base != "http://127.0.0.1:3425/v1" || token != "magpie" {
		t.Fatalf("unexpected Magpie defaults %q %q", base, token)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture-access" {
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, `{"data":[{"id":"vendor/first"}]}`)
		case 2:
			io.WriteString(w, `{"data":[{"id":"group/second"}]}`)
		default:
			io.WriteString(w, `{"data":[]}`)
		}
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL+"/public")
	if err := os.Mkdir(".ada", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".ada/config.json", []byte(fmt.Sprintf(`{"providers":{"magpie":{"base_url":%q}}}`, server.URL+"/project")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ada.SetSecret("login:magpie", fmt.Sprintf(`{"access_token":"fixture-access","base_url":%q}`, server.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vendor/first", "group/second", "group/second"} {
		code, out, stderr := runModels(t, ada.DefaultModel, "magpie")
		if code != 0 || !strings.Contains(out, "magpie/"+want) || (calls.Load() == 3) != strings.Contains(stderr, "no models") {
			t.Fatalf("exit=%d, out=%q, err=%q", code, out, stderr)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("model queries = %d", calls.Load())
	}
}

func TestModelsRefreshesTheNamedSubscriptionWithoutThePublicCatalog(t *testing.T) {
	isolateModelCommandTest(t)
	var publicRequests, accountRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog":
			publicRequests.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/codex/models", "/grok/models":
			accountRequests.Add(1)
			if r.Header.Get("Authorization") != "Bearer fixture-login" {
				t.Error("model list request did not use the saved subscription")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"models":[{"slug":"account-model"}],"data":[{"id":"account-model"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL+"/catalog")
	config := fmt.Sprintf(`{"providers":{"codex":{"base_url":%q},"grok":{"base_url":%q}}}`, server.URL+"/codex", server.URL+"/grok")
	if err := os.Mkdir(".ada", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".ada/config.json", []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"codex", "grok"} {
		t.Run(provider, func(t *testing.T) {
			if err := ada.SetSecret("login:"+provider, `{"access_token":"fixture-login","account_id":"fixture-account"}`); err != nil {
				t.Fatal(err)
			}
			before := accountRequests.Load()
			code, out, stderr := runModels(t, ada.DefaultModel, provider, "--refresh")
			if code != 0 || !strings.Contains(out, provider+"/account-model") || stderr != "" ||
				accountRequests.Load() != before+1 || publicRequests.Load() != 0 {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q, account requests=%d, public requests=%d",
					code, out, stderr, accountRequests.Load()-before, publicRequests.Load())
			}
		})
	}
}

func TestModelsExplicitRefreshLoadsOldCatalogOnlyForModelResolution(t *testing.T) {
	isolateModelCommandTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, modelRegistry)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	path := ada.ModelCatalogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const old = `{"fixture":{"api":"openai-completions","base_url":"http://127.0.0.1:9/v1","models":{"stale":{}}}}`
	for _, tc := range []struct {
		model  string
		merged bool
	}{
		{ada.DefaultModel, false},
		{"fixture/stale", true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
			code, out, stderr := runModels(t, tc.model, "--refresh", "fixture")
			if code != 0 || !strings.Contains(out, "fixture/available") || strings.Contains(out, "fixture/stale") != tc.merged {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestStartupModelErrorsPrecedeMCPConfigErrors(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ada")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "mcp.json"), []byte("{malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	path := ada.ModelCatalogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const registry = `{"fixture":{"api":"unknown-wire","base_url":"https://example.invalid/v1","models":{"unsupported":{}}}}`
	if err := os.WriteFile(path, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()

	for _, args := range [][]string{
		{"-p", "prompt"}, {"acp"},
		{"replay", "unavailable-session"}, {"models"},
	} {
		for _, tt := range []struct{ model, want string }{
			{"missing-provider/unavailable", `unknown model "missing-provider/unavailable"`},
			{"fixture/unsupported", "fixture/unsupported uses an API ada does not speak yet"},
			{"unsupported", "ada: unsupported uses an API ada does not speak yet"},
			{"fixture/unlisted", `unknown model "fixture/unlisted"`},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			var out, stderr strings.Builder
			code := Run(ctx, append([]string{"--no-save", "-m", tt.model}, args...), in, &out, &stderr)
			cancel()
			if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("%s with %s: exit=%d, stdout=%q, stderr=%q", args[0], tt.model, code, out.String(), stderr.String())
			}
		}
	}
}

func TestMCPCommandReportsStdioLaunchFailures(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	isolateModelCommandTest(t)
	if err := os.Mkdir(".ada", 0700); err != nil {
		t.Fatal(err)
	}
	invalid, err := filepath.Abs("invalid.exe")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalid, []byte("Invalid executable fixture.\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		command string
		reason  string
	}{
		{"nonexistent-ada-mcp-fixture", "FileNotFound"},
		{invalid, "InvalidExe"},
	} {
		t.Run(fixture.reason, func(t *testing.T) {
			config := fmt.Sprintf(`{"servers":{"fixture":{"command":%q}}}`, fixture.command)
			if err := os.WriteFile(filepath.Join(".ada", "mcp.json"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			message := fmt.Sprintf("cannot start MCP server fixture (%s): %s", fixture.command, fixture.reason)
			var out, stderr strings.Builder
			if code := Run(t.Context(), []string{"--no-save", "mcp", "resources", "fixture"}, nil, &out, &stderr); code != 1 || out.Len() != 0 || stderr.String() != "ada: "+message+"\n" {
				t.Errorf("mcp resources fixture: exit=%d, stdout=%q, stderr=%q", code, out.String(), stderr.String())
			}
			out.Reset()
			stderr.Reset()
			want := fmt.Sprintf("{\"resources\":[],\"errors\":%q}\n", "fixture: "+message)
			if code := Run(t.Context(), []string{"--no-save", "mcp", "resources"}, nil, &out, &stderr); code != 0 || out.String() != want || stderr.Len() != 0 {
				t.Errorf("mcp resources: exit=%d, stdout=%q, stderr=%q", code, out.String(), stderr.String())
			}
		})
	}
}

func TestMCPCommandAdvertisesClientVersionAndProtocolCapabilities(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	isolateModelCommandTest(t)
	info := map[string]any{"name": "ada", "version": ada.Version}
	elicitation := map[string]any{"form": map[string]any{}, "url": map[string]any{}}
	modernCaps := map[string]any{"elicitation": elicitation, "roots": map[string]any{}, "extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}
	legacyCaps := map[string]any{"elicitation": elicitation, "roots": map[string]any{"listChanged": false}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "server/discover":
			meta, _ := req.Params["_meta"].(map[string]any)
			if !reflect.DeepEqual(meta["io.modelcontextprotocol/clientInfo"], info) || !reflect.DeepEqual(meta["io.modelcontextprotocol/clientCapabilities"], modernCaps) {
				t.Errorf("discover metadata = %#v", meta)
			}
			result = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"resources":{}}}`
			if r.URL.Path == "/legacy" {
				result = `{"supportedVersions":["2025-11-25"]}`
			}
		case "initialize":
			if !reflect.DeepEqual(req.Params["clientInfo"], info) || !reflect.DeepEqual(req.Params["capabilities"], legacyCaps) {
				t.Errorf("initialize parameters = %#v", req.Params)
			}
			result = `{"protocolVersion":"2025-11-25","serverInfo":{"name":"fixture","version":"1"},"capabilities":{"resources":{}}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "resources/list":
			result = `{"resources":[{"uri":"mem://fixture","name":"fixture"}]}`
		case "resources/read":
			result = `{"contents":[{"uri":"mem://fixture","text":"<fixture>\b\f\u007f literal \\b"}]}`
		default:
			t.Errorf("unexpected MCP request %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	defer server.Close()
	if err := os.Mkdir(".ada", 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"servers":{"modern":{"url":%q},"legacy":{"url":%q}}}`, server.URL+"/modern", server.URL+"/legacy")
	if err := os.WriteFile(filepath.Join(".ada", "mcp.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"legacy", "modern"} {
		var out, stderr strings.Builder
		code := Run(t.Context(), []string{"--no-save", "mcp", "resources", name}, nil, &out, &stderr)
		want := fmt.Sprintf("{\"resources\":[{\"server\":%q,\"uri\":\"mem://fixture\",\"name\":\"fixture\",\"description\":\"\",\"mimeType\":\"\"}],\"errors\":\"\"}\n", name)
		if code != 0 || out.String() != want || stderr.Len() != 0 {
			t.Errorf("mcp resources %s: exit=%d, stdout=%q, stderr=%q", name, code, out.String(), stderr.String())
		}
		out.Reset()
		stderr.Reset()
		code = Run(t.Context(), []string{"--no-save", "mcp", "read", name, "mem://fixture"}, nil, &out, &stderr)
		want = `{"content":"<fixture>\u0008\u000c\u007f literal \\b"}` + "\n"
		if code != 0 || out.String() != want || stderr.Len() != 0 {
			t.Errorf("mcp read %s: exit=%d, stdout=%q, stderr=%q, want stdout=%q", name, code, out.String(), stderr.String(), want)
		}
	}
}

func TestDoctorIsolatesBrokenDatabase(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	if err := os.WriteFile("broken.db", []byte("invalid sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, sessions := range []bool{false, true} {
		args := []string{"--db", "broken.db", "doctor", "runtime", "--json"}
		want := 0
		if sessions {
			args = append(args, "sessions")
			want = 1
		}
		var out, stderr strings.Builder
		code := Run(t.Context(), args, nil, &out, &stderr)
		var d ada.Diagnostics
		if err := json.Unmarshal([]byte(out.String()), &d); err != nil || code != want || len(d.Checks) != 1+want || d.Checks[0].Status != "ok" || sessions && (d.Checks[1].Status != "error" || d.Checks[1].Suggestion == "") {
			t.Fatalf("exit=%d out=%q stderr=%q", code, &out, &stderr)
		}
	}
}

func TestDoctorChecksPluginsIndependentlyOfMCP(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	if err := os.MkdirAll(".ada/plugins", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".ada/mcp.json", []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".ada/plugins/broken.js", []byte("function broken("), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr strings.Builder
	code := Run(t.Context(), []string{"--no-save", "doctor", "plugins", "--deep", "--json"}, nil, &out, &stderr)
	if code != 1 || !strings.Contains(out.String(), "1 failed to load") || strings.Contains(out.String(), "mcp.json") {
		t.Fatal(code, out.String(), stderr.String())
	}
}

func TestMCPDiagnosticsHideURLSecrets(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, r.URL.Path, http.StatusBadRequest) }))
	defer server.Close()
	if err := os.Mkdir(".ada", 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"servers":{"fixture":{"url":"%s/mcp/path-secret?key=query-secret#fragment-secret"}}}`, server.URL)
	if err := os.WriteFile(filepath.Join(".ada", "mcp.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"mcp", "list", "--json"}, {"doctor", "mcp", "--json"}, {"doctor", "mcp", "--deep", "--json"}} {
		var out, stderr strings.Builder
		code := Run(t.Context(), append([]string{"--no-save"}, args...), nil, &out, &stderr)
		if !json.Valid([]byte(out.String())) || !strings.Contains(out.String(), server.URL) || strings.Contains(out.String()+stderr.String(), "-secret") {
			t.Errorf("%v: exit=%d out=%q stderr=%q", args, code, &out, &stderr)
		}
	}
}

func TestManagementJSON(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	for _, args := range [][]string{{"doctor", "runtime", "sessions", "--json"}, {"sessions", "--json"}, {"mcp", "list", "--json"}, {"models", "--output-format", "json"}} {
		var out, stderr strings.Builder
		code := Run(t.Context(), append([]string{"--no-save"}, args...), nil, &out, &stderr)
		if code != 0 || !json.Valid([]byte(out.String())) {
			t.Fatalf("%v: exit=%d stdout=%.500q stderr=%q", args, code, out.String(), stderr.String())
		}
		if args[0] == "doctor" {
			var report ada.Diagnostics
			if err := json.Unmarshal([]byte(out.String()), &report); err != nil || len(report.Checks) != 2 || report.Status != "ok" {
				t.Fatal(out.String(), err)
			}
		}
	}
}

func TestDoctorLoadsStartupModelFromTheRegistry(t *testing.T) {
	isolateModelCommandTest(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, modelRegistry)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)

	var out, stderr strings.Builder
	code := Run(t.Context(), []string{"--no-save", "-m", "available", "doctor", "models", "--json"}, nil, &out, &stderr)
	if code != 1 || requests.Load() != 0 || !strings.Contains(out.String(), "unknown model") {
		t.Fatalf("offline: %d %s %s", code, &out, &stderr)
	}
	out.Reset()
	stderr.Reset()
	code = Run(t.Context(), []string{"--no-save", "-m", "available", "doctor", "--deep"}, nil, &out, &stderr)
	if code != 1 || !strings.Contains(out.String(), "credential  missing:") || stderr.Len() != 0 || !strings.Contains(out.String(), "model       fixture/available · openai-completions · effort n/a\n") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, out.String(), stderr.String())
	}
}

func TestDoctorRejectsSandboxAutoAlias(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	var out, stderr strings.Builder
	code := Run(t.Context(), []string{"--no-save", "--sandbox", "auto", "doctor"}, nil, &out, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--sandbox") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, out.String(), stderr.String())
	}
}
