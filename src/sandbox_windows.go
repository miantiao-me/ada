package ada

import (
	"errors"
	"os"
	"os/exec"
)

func runSandbox(p SandboxPolicy, args []string) error {
	if p.Require {
		return errors.New("no OS sandbox on Windows")
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
