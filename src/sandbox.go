package ada

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	landlocksys "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

type SandboxPolicy struct {
	Roots   []string `json:"roots"`
	Network bool     `json:"network"`
	Require bool     `json:"require"`
}

func ParseSandboxMode(mode string) string {
	switch mode {
	case "auto":
		return "on"
	case "on", "off", "require":
		return mode
	default:
		return ""
	}
}

func SandboxAvailable() string {
	switch runtime.GOOS {
	case "linux":
		if abi, err := landlocksys.LandlockGetABIVersion(); err == nil && abi >= 3 {
			return "Landlock"
		}
	case "darwin":
		if _, err := os.Stat("/usr/bin/sandbox-exec"); err == nil {
			return "Seatbelt (sandbox-exec)"
		}
	}
	return "none"
}

func SandboxDescription() string {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return "none (unsupported OS)"
	}
	if abi, err := landlocksys.LandlockGetABIVersion(); err == nil && abi >= 3 {
		features := "fs only"
		if abi >= 10 {
			features = "fs + net"
		}
		return fmt.Sprintf("Landlock ABI v%d (%s)", abi, features)
	}
	return SandboxAvailable()
}

func (c Config) sandboxPolicy() (enabled bool, err error) {
	if c.Sandbox == "off" && c.Network {
		return false, nil
	}
	helper := c.env.get("ADA_SANDBOX_HELPER")
	// The embedding host does not implement Ada's __sandbox command.
	if c.hostWorkspaceBase != "" && helper == "" {
		if c.Sandbox == "require" || !c.Network {
			return false, errors.New("embedded sandbox requires ADA_SANDBOX_HELPER to point to an Ada executable")
		}
		return false, nil
	}
	if runtime.GOOS != "windows" || helper != "" {
		return true, nil
	}
	if c.Sandbox == "require" {
		return true, errors.New("sandbox=require but no OS sandbox (or sandbox helper) is available")
	}
	if !c.Network {
		return true, errors.New("cannot disable process network access without an OS sandbox")
	}
	return false, nil
}

var defaultSandboxHelper = sync.OnceValues(func() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := ResolveExistingPath(path); err == nil {
		path = resolved
	}
	return path, nil
})

func (env environment) sandboxHelper() (string, error) {
	if helper := env.get("ADA_SANDBOX_HELPER"); helper != "" {
		return helper, nil
	}
	return defaultSandboxHelper()
}

func sandboxCommand(ctx context.Context, c Config, cwd string, extra []string, temp, name string, args ...string) (*exec.Cmd, error) {
	if cwd == "" {
		// An explicit empty workspace must not inherit the host's directory.
		return nil, os.ErrNotExist
	}
	enabled, err := c.sandboxPolicy()
	if err != nil {
		return nil, err
	}
	// Executable lookup happens before the child switches to its workspace.
	if name != "" && !filepath.IsAbs(name) && filepath.Base(name) != name {
		if filepath.VolumeName(name) != "" || os.IsPathSeparator(name[0]) {
			name = c.env.absoluteFilePath(cwd, name)
		} else {
			// Keep parent components so they are resolved after any symbolic links.
			sep := string(filepath.Separator)
			name = strings.TrimSuffix(cwd, sep) + sep + name
		}
	}
	path, err := c.env.lookPath(name)
	if err != nil {
		return nil, err
	}
	if enabled {
		helper, err := c.env.sandboxHelper()
		if err != nil {
			return nil, err
		}
		roots := append(append([]string{}, c.WriteRoots...), extra...)
		if temp == "" {
			roots = append(roots, os.TempDir())
		} else {
			roots = append(roots, temp)
		}
		for i, root := range roots {
			roots[i], err = c.env.resolvePath(cwd, root)
			if err != nil {
				return nil, err
			}
		}
		flags := []string{"__sandbox"}
		for _, root := range roots {
			flags = append(flags, "--write", root)
		}
		network := "off"
		if c.Network {
			network = "on"
		}
		flags = append(flags, "--net", network)
		if c.Sandbox == "require" || !c.Network {
			flags = append(flags, "--require")
		}
		args = append(append(flags, "--", path), args...)
		path = helper
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = cwd
	cmd.Env = c.env.clean()
	if temp != "" {
		cmd.Env = append(cmd.Env, "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp)
	}
	return cmd, nil
}

func processStartReason(err error) error {
	switch {
	case errors.Is(err, exec.ErrNotFound):
		err = os.ErrNotExist
	case errors.Is(err, syscall.EISDIR):
		err = os.ErrPermission
	case errors.Is(err, errInvalidExecutable):
		return errors.New("InvalidExe")
	}
	return FileErrorReason(err)
}

func RunSandbox(args []string) error {
	var p SandboxPolicy
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--":
			argv := args[i+1:]
			if len(argv) == 0 {
				return errors.New("missing sandbox command")
			}
			path, err := exec.LookPath(argv[0])
			if err != nil {
				return err
			}
			return runSandbox(p, append([]string{path}, argv[1:]...))
		case "--require":
			p.Require = true
		case "--write", "--net":
			flag := args[i]
			if i+1 == len(args) {
				return fmt.Errorf("%s needs a value", flag)
			}
			i++
			if flag == "--write" {
				root, err := filepath.Abs(args[i])
				if err != nil {
					return err
				}
				p.Roots = append(p.Roots, root)
			} else {
				if !strings.EqualFold(args[i], "on") && !strings.EqualFold(args[i], "off") {
					return errors.New("sandbox network must be on or off")
				}
				p.Network = strings.EqualFold(args[i], "on")
			}
		default:
			return fmt.Errorf("unknown sandbox option %s", args[i])
		}
	}
	return errors.New("missing sandbox command")
}

func (env environment) shellLine(command string) (path string, args []string, name string) {
	commandArgs := []string{"-c", command}
	if shell := env.get("ADA_SHELL"); shell != "" {
		name := filepath.Base(shell)
		if runtime.GOOS == "windows" && len(name) > 4 && strings.EqualFold(name[len(name)-4:], ".exe") {
			name = name[:len(name)-4]
		}
		return shell, commandArgs, name
	}
	if runtime.GOOS == "windows" {
		if shell := env.findWindowsBash(); shell != "" {
			return shell, commandArgs, "bash (Git for Windows)"
		}
		return "powershell.exe", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", command}, "powershell"
	}
	searchPath := env.get("PATH")
	for _, name := range []string{"bash", "sh"} {
		for dir := range strings.SplitSeq(searchPath, ":") {
			if dir == "" {
				continue
			}
			if shell, err := exec.LookPath(strings.TrimRight(dir, "/") + "/" + name); err == nil {
				return shell, commandArgs, name
			}
		}
		if shell, err := exec.LookPath("/bin/" + name); err == nil {
			return shell, commandArgs, name
		}
	}
	return "sh", commandArgs, "sh"
}

func (env environment) findWindowsBash() string {
	bashIn := func(dir string) string {
		path := filepath.Join(dir, "bash.exe")
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
		return ""
	}
	for dir := range strings.SplitSeq(env.get("PATH"), ";") {
		// The WSL launcher runs commands in a different filesystem.
		if dir == "" || strings.Contains(strings.ToLower(dir), "system32") {
			continue
		}
		if shell := bashIn(dir); shell != "" {
			return shell
		}
	}
	for _, variable := range []string{"ProgramFiles", "ProgramW6432", "LOCALAPPDATA"} {
		root := env.get(variable)
		if root == "" {
			continue
		}
		for _, dir := range []string{filepath.Join(root, "Git", "bin"), filepath.Join(root, "Programs", "Git", "bin")} {
			if shell := bashIn(dir); shell != "" {
				return shell
			}
		}
	}
	return ""
}
