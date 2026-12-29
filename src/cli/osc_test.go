package cli

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ada "github.com/miantiao-me/ada/src"
)

func TestProgramStatus(t *testing.T) {
	var out strings.Builder
	s := programStatus{&out}
	for _, test := range []struct {
		stop string
		err  error
		want string
	}{
		{"end_turn", nil, "done"},
		{"waiting", nil, "blocked"},
		{"error", nil, "error"},
		{"", os.ErrPermission, "error"},
		{"cancelled", nil, "idle"},
		{"", context.Canceled, "idle"},
	} {
		out.Reset()
		s.finish(ada.Result{Stop: test.stop, Text: "private"}, test.err)
		if got := out.String(); got != "\x1b]7501;state="+test.want+":app=ada\x1b\\" {
			t.Errorf("%s, %v: %q", test.stop, test.err, got)
		}
	}
}

func TestResumeToken(t *testing.T) {
	for _, tc := range []struct {
		token string
		valid bool
	}{
		{"", false},
		{strings.Repeat("x", 21), false},
		{"dummy-token-replace-me", true},
		{strings.Repeat("Aa0_", 16), true},
		{strings.Repeat("x", 65), false},
		{"dummy-token-replace-me!", false},
	} {
		t.Setenv("OSC7577_TOKEN", tc.token)
		got := takeResumeToken()
		if _, ok := os.LookupEnv("OSC7577_TOKEN"); ok || tc.valid && got != tc.token || !tc.valid && got != "" {
			t.Errorf("invalid token handling for %q", tc.token)
		}
	}
	// Program Resume Protocol 0.6, valid reports.
	got := resumeSequence(74877, 1795543200, "clear=1", "dummy-token-replace-me")
	const want = "\x1b]7577;pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResumeSession(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("XDG_DATA_HOME", cwd)
	t.Setenv("ADA_DB", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := programResume{out: &out, token: "dummy-token-replace-me"}
	check := func(opt options, mode string, flags ...string) {
		t.Helper()
		out.Reset()
		r.session(opt, cwd, "s_one", mode)
		args := append([]string{exe, "-s", "s_one"}, flags...)
		encode := base64.StdEncoding.EncodeToString
		for i, arg := range args {
			args[i] = encode([]byte(arg))
		}
		want := "argv=" + strings.Join(args, ",") + ":cwd=" + encode([]byte(cwd))
		if r.payload != want || !strings.Contains(out.String(), ":"+want+":mac=") || strings.Contains(out.String(), r.token) {
			t.Errorf("expected only flags %q for mode %q, got %q", flags, mode, out.String())
		}
	}

	opt := options{db: ada.DefaultDB(), defaults: &ada.Config{PermissionMode: "ask", Task: ada.TaskOptions{MaxSteps: 3}}}
	check(opt, "ask")
	check(opt, "auto")
	opt.defaults.PermissionMode = "auto"
	check(opt, "auto")
	check(opt, "ask", "--mode", "ask")
	check(opt, "read-only", "--mode", "read-only")
	opt.mode = "ask"
	check(opt, "ask", "--mode", "ask")
	check(opt, "read-only", "--mode", "read-only")
	check(opt, "yolo", "--mode", "ask")
	opt.mode = "read-only"
	check(opt, "ask", "--mode", "read-only")

	opt, err = parse([]string{
		"--yolo", "--no-net", "--no-plugins", "--sandbox", "require",
		"--timeout-ms", "2000", "--budget-usd", "0.00000012", "--token-budget", "1024", "--max-tools", "4", "--max-steps", "7",
		"--schema", `{"description":"private"}`, "--profile", "private", "--plugin", "private.js",
		"--write-root", "private", "--workspace", "private", "--file", "private", "-p", "private prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	check(opt, "yolo", "--sandbox", "require", "--no-net", "--no-plugins",
		"--max-steps", "7", "--max-tools", "4", "--token-budget", "1024", "--timeout-ms", "2000", "--budget-usd", "0.00000012")
	opt.task = ada.TaskOptions{MaxTools: 2}
	opt.sandbox = "off"
	check(opt, "ask", "--mode", "ask", "--no-net", "--no-plugins", "--max-tools", "2")
}

func TestResumeClearsStaleCommands(t *testing.T) {
	var out strings.Builder
	r := programResume{out: &out}
	cwd := t.TempDir()
	opt := options{db: filepath.Join(cwd, "test.db")}
	r.session(opt, cwd, "s_one", "ask")
	r.token = "dummy-token-replace-me"
	r.session(options{db: ":memory:"}, cwd, "s_one", "ask")
	r.session(options{db: opt.db, noSave: true}, cwd, "s_one", "ask")
	if out.Len() != 0 {
		t.Fatalf("unexpected resume %q", out.String())
	}
	for _, invalid := range []string{"", "-s", "x\n", "x\x80", "x\u009B", strings.Repeat("x", 1600)} {
		r.session(opt, cwd, "s_one", "ask")
		r.session(opt, cwd, invalid, "ask")
		r.clear()
		if strings.Count(out.String(), ":argv=") != 1 || strings.Count(out.String(), ":clear=1:") != 1 {
			t.Errorf("expected one registration and one clear, got %q", out.String())
		}
		out.Reset()
	}
}
