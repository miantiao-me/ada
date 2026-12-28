package ada

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type agentWorktree struct {
	path string
	repo string
	base string
	id   string
	env  environment
}

func (env environment) worktreeGit(ctx context.Context, dir string, args ...string) (string, error) {
	path, err := env.lookPath("git")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = env.clean()
	out, err := cmd.Output()
	if err != nil {
		diagnostic := string(out)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			diagnostic += "\n" + string(exit.Stderr)
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(env.redact(diagnostic)))
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

var errAgentWorktreeRepository = errors.New("the working directory is not inside a git repository")

func (env environment) makeAgentWorktree(ctx context.Context, cwd, id string) (agentWorktree, error) {
	repo, err := env.worktreeGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return agentWorktree{}, errAgentWorktreeRepository
	}
	base, err := env.worktreeGit(ctx, repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return agentWorktree{}, errAgentWorktreeRepository
	}
	root := filepath.Join(env.dataDir(), "worktrees", filepath.Base(repo))
	if err = os.MkdirAll(root, 0700); err != nil {
		return agentWorktree{}, err
	}
	p, err := env.resolvePath(cwd, filepath.Join(root, id))
	if err != nil {
		return agentWorktree{}, err
	}
	w := agentWorktree{path: p, repo: repo, base: base, id: id, env: env}
	if _, err = env.worktreeGit(ctx, repo, "worktree", "add", "-q", "-b", "ada/"+id, p, base); err != nil {
		return agentWorktree{}, errors.New("git worktree add failed")
	}
	return w, nil
}

func (w agentWorktree) summary(ctx context.Context) string {
	if w.path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	branch := "ada/" + w.id
	description := "[worktree " + w.path + " (branch " + branch + ")"
	status, statusErr := w.env.worktreeGit(ctx, w.path, "status", "--porcelain", "--untracked-files=all", "--ignored=matching")
	head, headErr := w.env.worktreeGit(ctx, w.path, "rev-parse", "--verify", "HEAD")
	ref, refErr := w.env.worktreeGit(ctx, w.path, "symbolic-ref", "--short", "HEAD")
	if statusErr == nil && headErr == nil && refErr == nil && status == "" && head == w.base && ref == branch {
		if _, err := w.env.worktreeGit(ctx, w.repo, "worktree", "remove", w.path); err == nil {
			if _, err = w.env.worktreeGit(ctx, w.repo, "update-ref", "-d", "refs/heads/"+branch, w.base); err != nil {
				return "[worktree: no changes; removed; branch " + branch + " retained]"
			}
			return "[worktree: no changes; removed]"
		}
	}
	if commits, err := w.env.worktreeGit(ctx, w.path, "log", "--oneline", w.base+"..HEAD"); err == nil && commits != "" {
		description += "\ncommits:\n" + commits
	}
	if stat, err := w.env.worktreeGit(ctx, w.path, "diff", "--stat", w.base, "--"); err == nil && stat != "" {
		description += "\nchanges:\n" + stat
	}
	return description + "]"
}
