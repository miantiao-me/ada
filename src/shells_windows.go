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
	"unsafe"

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

// taskkill /T needs a live root process. Put the hook in a job before its
// shell can spawn a child, so cancellation still works after the shell exits.
func startHookProcess(cmd *exec.Cmd, closePipes func()) (func(), error) {
	configureProcess(cmd)
	kill := cmd.Cancel
	job, err := windows.CreateJobObject(nil, nil)
	if err == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	}
	// Do not kill detached work when a hook returns normally.
	release := func() {
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
	}
	ready := make(chan struct{})
	assigned := false
	cmd.Cancel = func() error {
		<-ready
		defer closePipes()
		if assigned && windows.TerminateJobObject(job, 1) == nil {
			return nil
		}
		return kill() // The host may disallow nested jobs.
	}
	if err := cmd.Start(); err != nil {
		release()
		return nil, err
	}
	if job != 0 {
		_ = cmd.Process.WithHandle(func(h uintptr) {
			assigned = windows.AssignProcessToJobObject(job, windows.Handle(h)) == nil
		})
		err = resumeHookThread(uint32(cmd.Process.Pid))
	}
	close(ready)
	if job != 0 && err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		release()
		return nil, err
	}
	return release, nil
}

// Go closes the initial thread handle in StartProcess. A newly created
// suspended process has just its initial thread.
func resumeHookThread(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(thread)
		_, err = windows.ResumeThread(thread)
		return err
	}
	return err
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
