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

	"runtime"
	"strings"
	"sync/atomic"
	"testing"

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
	args := []string{"--no-save", "-p", "Fixture prompt.", "--file", name}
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
			args := []string{"sessions"}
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
		{[]string{"--help"}, 0, usage, ""},
		{[]string{"-p"}, 2, "", "ada: -p needs a value\n"},
		{[]string{"-p", "", "--output-format", "json"}, 2, "", "ada: prompt is empty\n"},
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

func TestSessionsListsTitlesFromOlderStores(t *testing.T) {
	isolateModelCommandTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := ada.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const cwd = "/workspace"
	legacy, err := store.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Title(legacy.ID, strings.Repeat("\x80", 54)+" legacy title\nnext line"); err != nil {
		t.Fatal(err)
	}
	unicodeTitle, err := store.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	prefix := strings.Repeat("a", 39)
	if err := store.Title(unicodeTitle.ID, prefix+"猫\nnext line"); err != nil {
		t.Fatal(err)
	}
	var out, stderr strings.Builder
	code := Run(t.Context(), []string{"--db", path, "sessions"}, nil, &out, &stderr)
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
		code := oneShot(t.Context(), k, session.ID, ada.Prompt{Text: "Second turn."}, format, false, nil, &out, &stderr)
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

func TestOneShotMockScriptCompatibility(t *testing.T) {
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

func TestModelsFormatsMultibyteIDsAndLargePricesLikeOi(t *testing.T) {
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
		"fixture/中文模型                           openai-completions      64.0k     4.1k        0.50/1.00   ← current\n" +
		"fixture/🍜-café                             openai-completions     128.0k    16.4k                -  \n"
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
