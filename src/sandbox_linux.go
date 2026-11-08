package ada

import (
	"fmt"
	"os"

	"github.com/landlock-lsm/go-landlock/landlock"
	"golang.org/x/sys/unix"
)

func runSandbox(p SandboxPolicy, args []string) error {
	var rules []landlock.Rule
	for _, root := range p.Roots {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			rules = append(rules, landlock.RWDirs(root))
		}
	}
	rules = append(rules, landlock.RWFiles("/dev/null"))
	var err error
	if !p.Network {
		err = landlock.V10.RestrictNet()
	}
	if err == nil {
		cfg := landlock.V3
		cfg.HandledAccessFS &^= landlock.AccessFSSet(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR)
		err = cfg.RestrictPaths(rules...)
	}
	if err != nil {
		if p.Require {
			return fmt.Errorf("sandbox unavailable: %w", err)
		}
		fmt.Fprintln(os.Stderr, "ada sandbox: warning:", err)
	}
	return unix.Exec(args[0], args, os.Environ())
}
