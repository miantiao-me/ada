package ada

import (
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// A nil environment uses the Go process environment. Embedded clients supply a snapshot.
type environment map[string]string

func (env environment) get(name string) string {
	if env == nil {
		return os.Getenv(name)
	}
	value, found := env[name]
	if !found && runtime.GOOS == "windows" {
		for key, v := range env {
			if strings.EqualFold(name, key) {
				return v
			}
		}
	}
	return value
}

func (env environment) entries() []string {
	if env == nil {
		return os.Environ()
	}
	entries := make([]string, 0, len(env))
	for key, value := range env {
		entries = append(entries, key+"="+value)
	}
	slices.Sort(entries)
	return entries
}

func (env environment) home() string {
	if runtime.GOOS == "windows" {
		return cmp.Or(env.get("USERPROFILE"), env.get("HOME"))
	}
	if env == nil {
		home, _ := os.UserHomeDir()
		return home
	}
	return env.get("HOME")
}

func (env environment) homeDir(name string, fallback ...string) string {
	root := env.get(name)
	if root == "" {
		root = env.home()
	} else {
		fallback = []string{"ada"}
	}
	if hasParentComponent(root) {
		if target, err := resolveWriteTarget(root); err == nil {
			root = target
		}
	}
	return filepath.Join(append([]string{root}, fallback...)...)
}

// Preserve the configured spelling so the filesystem follows symlinks before resolving "..".
func joinPathSpelling(dir, name string) string {
	if dir == "" || os.IsPathSeparator(dir[len(dir)-1]) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

func hasParentComponent(path string) bool {
	return strings.Contains("/"+filepath.ToSlash(path)+"/", "/../")
}

func (env environment) configDir() string {
	root := env.get("XDG_CONFIG_HOME")
	if root == "" {
		root = joinPathSpelling(env.home(), ".config")
	}
	return joinPathSpelling(root, "ada")
}

func (env environment) dataDir() string {
	return env.homeDir("XDG_DATA_HOME", ".local", "share", "ada")
}
func (env environment) cacheDir() string { return env.homeDir("XDG_CACHE_HOME", ".cache", "ada") }

func ConfigDir() string { return environment(nil).configDir() }
func DataDir() string   { return environment(nil).dataDir() }

func DefaultDB() string { return (Config{}).DefaultDB() }

func (c Config) DefaultDB() string {
	if path := c.env.get("ADA_DB"); path != "" {
		return path
	}
	return filepath.Join(c.env.dataDir(), "ada.db")
}

func (c Config) HasMockScript() bool { return c.env.get("ADA_MOCK_SCRIPT") != "" }
