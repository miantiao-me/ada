package cli

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func detachUpdater(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}

func replaceUpdateBinary(staged, exe string) error {
	old := exe + ".old"
	if err := removeUpdateBackup(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Windows allows a running executable to be renamed, but cannot replace it in place.
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(staged, exe); err != nil {
		return errors.Join(err, os.Rename(old, exe))
	}
	return nil
}

func cleanupUpdateBinary() {
	if exe, err := os.Executable(); err == nil {
		_ = removeUpdateBackup(exe + ".old")
	}
}

func removeUpdateBackup(path string) error {
	nativePath := path
	if len(path) >= windows.MAX_PATH && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if share, ok := strings.CutPrefix(path, `\\`); ok {
			nativePath = `\\?\UNC\` + share
		} else {
			nativePath = `\\?\` + path
		}
	}
	// Unlink uses DeleteFileW, so a directory at the backup path is left alone.
	if err := windows.Unlink(nativePath); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}
