package ada

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func runSandbox(p SandboxPolicy, args []string) error {
	if SandboxAvailable() == "none" {
		if p.Require {
			return errors.New("macOS Seatbelt is unavailable")
		}
		return unix.Exec(args[0], args, os.Environ())
	}
	var profile strings.Builder
	profile.WriteString("(version 1) (allow default) (deny file-write*) (allow file-write* (literal \"/dev/null\")) ")
	for _, root := range p.Roots {
		profile.WriteString("(allow file-write* (subpath " + strconv.Quote(root) + ")) ")
	}
	if !p.Network {
		profile.WriteString("(deny network*)")
	}
	path := "/usr/bin/sandbox-exec"
	return unix.Exec(path, append([]string{path, "-p", profile.String()}, args...), os.Environ())
}
