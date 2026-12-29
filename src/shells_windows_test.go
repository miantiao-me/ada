package ada

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsOptionalSandboxPreservesShellExitCode(t *testing.T) {
	t.Setenv("ADA_SANDBOX_HELPER", "")
	cwd := t.TempDir()
	for _, tc := range []struct {
		sandbox string
		network bool
		refusal string
	}{
		{"on", true, ""},
		{"require", true, "sandbox=require but no OS sandbox"},
		{"on", false, "cannot disable process network access"},
	} {
		name := tc.sandbox + "/network=" + strconv.FormatBool(tc.network)
		t.Run(name, func(t *testing.T) {
			cfg := Config{Sandbox: tc.sandbox, Network: tc.network}
			cmd, err := sandboxCommand(t.Context(), cfg, cwd, nil, "", "cmd.exe", "/d", "/c", "echo Completed & exit 23")
			if tc.refusal != "" {
				if cmd != nil || err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("expected a process start refusal, got %v, %v", cmd, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.CombinedOutput()
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 23 || strings.TrimSpace(string(out)) != "Completed" {
				t.Fatalf("shell output = %q, exit = %v", out, err)
			}
		})
	}
}

func TestWindowsShellSelection(t *testing.T) {
	root := t.TempDir()
	install := func(relative string) string {
		t.Helper()
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	shim := install("SyStEm32/bash.exe")
	pathBash := install("Shell Search/bash.exe")
	programBash := install("Programs/Git/bin/bash.exe")
	program64Bash := install("Native/Programs/Git/bin/bash.exe")
	localBash := install("Local/Programs/Git/bin/bash.exe")
	custom := install("Custom Shell.EXE")
	const gitBash = "bash (Git for Windows)"

	for _, tc := range []struct {
		test, override, program, native, local, path, executable, label string
	}{
		{"PATH", "", "Programs", "Native", "Local", filepath.Dir(shim) + ";" + filepath.Dir(pathBash), pathBash, gitBash},
		{"ProgramFiles", "", "Programs", "Native", "Local", filepath.Dir(shim), programBash, gitBash},
		{"ProgramW6432", "", "", "Native", "Local", filepath.Dir(shim), program64Bash, gitBash},
		{"LOCALAPPDATA", "", "", "", "Local", filepath.Dir(shim), localBash, gitBash},
		{"PowerShell", "", "", "", "", filepath.Dir(shim), "powershell.exe", "powershell"},
		{"custom", custom, "Programs", "Native", "Local", filepath.Dir(shim), custom, "Custom Shell"},
	} {
		t.Run(tc.test, func(t *testing.T) {
			t.Setenv("ADA_SHELL", tc.override)
			t.Setenv("PATH", tc.path)
			for variable, dir := range map[string]string{
				"ProgramFiles": tc.program, "ProgramW6432": tc.native, "LOCALAPPDATA": tc.local,
			} {
				if dir != "" {
					dir = filepath.Join(root, dir)
				}
				t.Setenv(variable, dir)
			}
			path, args, label := environment(nil).shellLine("echo probe")
			wantArgs := []string{"-c", "echo probe"}
			if tc.test == "PowerShell" {
				wantArgs = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "echo probe"}
			}
			if path != tc.executable || label != tc.label || !slices.Equal(args, wantArgs) {
				t.Fatalf("shell selection = %q %q (%s), want %q %q (%s)", path, args, label, tc.executable, wantArgs, tc.label)
			}
		})
	}

	t.Run("embedded environment", func(t *testing.T) {
		t.Setenv("PATH", filepath.Dir(shim))
		t.Setenv("ProgramFiles", filepath.Join(root, "Programs"))
		env := environment{"Path": filepath.Dir(pathBash)}
		path, args, label := env.shellLine("echo probe")
		if path != pathBash || label != gitBash || !slices.Equal(args, []string{"-c", "echo probe"}) {
			t.Fatalf("shell selection = %q %q (%s), want %q -c echo probe (%s)", path, args, label, pathBash, gitBash)
		}
	})
}

func TestWindowsEmbeddedProcessUsesSnapshotSearchPath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Embedded Programs [Windows]")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(filepath.Join(system, "cmd.exe"))
	if err != nil {
		t.Fatal(err)
	}
	const name = "ada-embedded-command"
	if err := os.WriteFile(filepath.Join(dir, name+".exe"), program, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Sandbox: "off", Network: true, env: environment{
		"Path":       `"` + dir + `"`,
		"PathExt":    ".EXE",
		"SystemRoot": os.Getenv("SystemRoot"),
	}}
	t.Chdir(t.TempDir())
	for _, executable := range []string{name, filepath.Join(filepath.Base(dir), name+".exe")} {
		cmd, err := sandboxCommand(t.Context(), cfg, root, nil, "", executable, "/d", "/c", "echo embedded fixture")
		if err != nil {
			t.Fatalf("start %q: %v", executable, err)
		}
		if output, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(output)) != "embedded fixture" {
			t.Fatalf("embedded command %q output = %q, error = %v", executable, output, err)
		}
	}
}

func TestShellCancellationStopsDescendants(t *testing.T) {
	const role = "ADA_TEST_SHELL_PROCESS"
	command := func(ctx context.Context, mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestShellCancellationStopsDescendants$")
		cmd.Env = append(os.Environ(), role+"="+mode)
		return cmd
	}
	switch os.Getenv(role) {
	case "hook":
		child := command(context.Background(), "orphan")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		return
	case "orphan":
		// Signal readiness only once the hook shell has exited.
		if parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(os.Getppid())); err == nil {
			defer windows.CloseHandle(parent)
			if status, err := windows.WaitForSingleObject(parent, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("hook shell did not exit: %d, %v", status, err)
			}
		}
		fallthrough
	case "child":
		if err := os.WriteFile("child-pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		return
	case "parent":
		if err := command(context.Background(), "child").Run(); err != nil {
			t.Fatal(err)
		}
		return
	}

	for _, mode := range []string{"parent", "hook"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			parent := command(ctx, mode)
			parent.Dir = t.TempDir()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if mode == "hook" {
					_ = runHookCommand(parent, "{}", io.Discard, io.Discard)
				} else {
					configureProcess(parent)
					_ = parent.Run()
				}
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			checkShellChildStopped(t, parent.Dir, cancel)
		})
	}
}

func checkShellChildStopped(t *testing.T, dir string, cancel context.CancelFunc) {
	t.Helper()
	var pid uint64
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && pid == 0 {
		data, _ := os.ReadFile(filepath.Join(dir, "child-pid"))
		pid, _ = strconv.ParseUint(string(data), 10, 32)
		if pid == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if pid == 0 {
		t.Fatal("shell fixture did not start a descendant")
	}
	child, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(child, 1)
		_ = windows.CloseHandle(child)
	})

	cancel()
	if status, err := windows.WaitForSingleObject(child, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant still running after cancellation, wait status %d, error %v", status, err)
	}
}
