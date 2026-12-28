package ada

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestAgentWorktreeGitSeparatesOutputAndDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git wrapper fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
printf 'Local Git notice\n' >&2
if [ "$1" = 'status' ]; then exit 2; fi
printf 'Fixture repository\n'
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := environment{"PATH": dir}
	out, err := env.worktreeGit(t.Context(), dir, "rev-parse")
	if err != nil || out != "Fixture repository" {
		t.Fatalf("Git result = %q, error = %v", out, err)
	}
	_, err = env.worktreeGit(t.Context(), dir, "status")
	if err == nil || !strings.Contains(err.Error(), "Local Git notice") {
		t.Errorf("Git failure lost its diagnostic: %v", err)
	}
}

func TestAgentWorktreeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the checkout.","isolation":"worktree"}}
{"agent":"general","text":"Inspected."}
{"text":"Done."}
`)
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := environment(nil).worktreeGit(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	repo := filepath.Join(dir, "project")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, message string) {
		t.Helper()
		git(dir, "add", ".")
		git(dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", message)
	}
	write(repo, ".gitignore", "local.txt\n")
	write(repo, "tracked.txt", "base\n")
	commit(repo, "initial")

	s, err := k.NewSession(repo)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := k.Prompt(ctx, s.ID, Prompt{Mode: "yolo", Text: "Review"}); err != nil || r.Text != "Done." {
		t.Fatalf("%#v: %v", r, err)
	}
	children, err := k.Store.List("", s.ID, 10)
	if err != nil || len(children) != 1 {
		t.Fatalf("children: %#v: %v", children, err)
	}
	child := children[0]
	spawn, err := k.Store.ResolveEvent(child.SpawnEvent)
	if err != nil || spawn.Kind != "agent_spawn" || spawn.Session != s.ID {
		t.Fatalf("spawn: %#v: %v", spawn, err)
	}
	info := wire.Parse(string(spawn.Payload))
	if _, hasBase := info["worktree_base"]; filepath.Base(child.CWD) != child.ID || info["child"] != child.ID || info["worktree"] != child.CWD || hasBase {
		t.Fatalf("child: %#v, spawn: %#v", child, info)
	}
	if _, err := os.Stat(child.CWD); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untouched worktree still exists: %v", err)
	}
	if branch := git(repo, "branch", "--list", "ada/"+child.ID); branch != "" {
		t.Fatalf("untouched worktree branch still exists: %s", branch)
	}

	w, err := environment(nil).makeAgentWorktree(ctx, repo, NewID("s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = environment(nil).worktreeGit(ctx, repo, "worktree", "remove", "--force", w.path)
	})
	retained := "[worktree " + w.path + " (branch ada/" + w.id + ")]"
	write(w.path, "draft.txt", "untracked work\n")
	if summary := w.summary(ctx); summary != retained {
		t.Fatalf("untracked worktree report: %q, want %q", summary, retained)
	}
	if err := os.Remove(filepath.Join(w.path, "draft.txt")); err != nil {
		t.Fatal(err)
	}
	write(w.path, "local.txt", "keep local data\n")
	if summary := w.summary(ctx); summary != retained {
		t.Fatalf("worktree with ignored files: %q, want %q", summary, retained)
	}
	if b, err := os.ReadFile(filepath.Join(w.path, "local.txt")); err != nil || string(b) != "keep local data\n" {
		t.Fatalf("ignored file: %q: %v", b, err)
	}
	write(w.path, "tracked.txt", "changed\n")
	commit(w.path, "child change")
	summary := w.summary(ctx)
	if !strings.Contains(summary, "child change") || !strings.Contains(summary, "tracked.txt") {
		t.Fatalf("commit or diffstat missing: %s", summary)
	}
}
