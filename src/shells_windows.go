package ada

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const errInvalidExecutable = windows.ERROR_BAD_EXE_FORMAT

func (env environment) lookPath(name string) (string, error) {
	if env == nil || name == "" || strings.ContainsAny(name, `:\/`) {
		return exec.LookPath(name)
	}
	// Resolve against the configured environment, including its executable extensions.
	exts := env.get("PATHEXT")
	if exts == "" {
		exts = ".COM;.EXE;.BAT;.CMD"
	}
	var candidates []string
	if filepath.Ext(name) != "" {
		candidates = append(candidates, name)
	}
	for ext := range strings.SplitSeq(exts, ";") {
		if ext != "" {
			candidates = append(candidates, name+"."+strings.TrimPrefix(ext, "."))
		}
	}
	if len(candidates) == 0 {
		candidates = append(candidates, name)
	}
	for _, dir := range filepath.SplitList(env.get("PATH")) {
		if dir == "" {
			continue
		}
		for _, candidate := range candidates {
			path := filepath.Join(dir, candidate)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if !filepath.IsAbs(path) {
					return path, &exec.Error{Name: name, Err: exec.ErrDot}
				}
				return path, nil
			}
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func configureProcess(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if system, err := windows.GetSystemDirectory(); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			stop := exec.CommandContext(ctx, filepath.Join(system, "taskkill.exe"), "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))
			stop.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
			stop.Env = cmd.Env
			// Give taskkill a pipe for status output when there is no console.
			stop.Stdout, stop.Stderr = io.Discard, io.Discard
			if stop.Run() == nil {
				return nil
			}
		}
		return cmd.Process.Kill()
	}
}
