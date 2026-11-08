//go:build darwin || linux

package ada

import "path/filepath"

// ResolveExistingPath resolves the links in the path of an existing file.
func ResolveExistingPath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
