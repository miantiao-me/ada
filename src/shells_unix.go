//go:build linux || darwin

package ada

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const errInvalidExecutable = syscall.ENOEXEC

func (env environment) lookPath(name string) (string, error) {
	if env == nil || strings.ContainsRune(name, '/') {
		path, err := exec.LookPath(name)
		if !errors.Is(err, exec.ErrNotFound) {
			return path, err
		}
	}
	reason := exec.ErrNotFound
	for _, dir := range filepath.SplitList(env.get("PATH")) {
		if dir == "" {
			dir = "."
		}
		path, err := exec.LookPath(dir + "/" + name)
		switch {
		case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EISDIR):
			reason = os.ErrPermission
		case err == nil:
			if !filepath.IsAbs(path) {
				return path, &exec.Error{Name: name, Err: exec.ErrDot}
			}
			return path, nil
		}
	}
	return "", &exec.Error{Name: name, Err: reason}
}

func startHookProcess(cmd *exec.Cmd, closePipes func()) (func(), error) {
	configureProcess(cmd)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		defer closePipes()
		return kill()
	}
	return func() {}, cmd.Start()
}

func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
