package ada

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

func (c Config) trustedProject(cwd string) bool {
	if c.env.get("ADA_TRUST_PROJECT") == "1" {
		return true
	}
	path, err := ResolveExistingPath(cwd)
	if err != nil {
		return false
	}
	trust, err := readEditableConfig(filepath.Join(c.env.configDir(), "trust.json"))
	return err == nil && trust[path] == true
}

func ManageTrust(cwd string, args []string, out io.Writer) error {
	path := filepath.Join(ConfigDir(), "trust.json")
	if len(args) > 1 || len(args) == 1 && args[0] != "list" && args[0] != "revoke" {
		return fmt.Errorf("usage: ada trust [list|revoke]")
	}
	list := len(args) > 0 && args[0] == "list"
	if !list {
		lock, err := lockConfigFile(path)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	trust, err := readEditableConfig(path)
	if err != nil {
		return err
	}
	if list {
		var roots []string
		for k, v := range trust {
			if v == true {
				roots = append(roots, k)
			}
		}
		slices.Sort(roots)
		for _, k := range roots {
			fmt.Fprintln(out, k)
		}
		return nil
	}
	root, err := ResolveExistingPath(cwd)
	if err != nil {
		return err
	}
	enable := len(args) == 0
	if (trust[root] == true) != enable {
		if enable {
			trust[root] = true
		} else {
			delete(trust, root)
		}
		if err = writeConfigJSON(path, trust); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "Trusted %q: %t\n", root, enable)
	return err
}
func (c Config) ProjectExtensionsSkipped(cwd string) bool {
	if c.trustedProject(cwd) {
		return false
	}
	for _, name := range []string{"plugins", "mcp.json"} {
		if _, err := os.Lstat(filepath.Join(cwd, ".ada", name)); err == nil {
			return true
		}
	}
	return false
}
