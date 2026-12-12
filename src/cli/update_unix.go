//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

func detachUpdater(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func replaceUpdateBinary(staged, exe string) error {
	return os.Rename(staged, exe)
}

func cleanupUpdateBinary() {}
