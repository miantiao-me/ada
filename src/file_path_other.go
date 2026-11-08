//go:build !darwin

package ada

func canonicalFileSpelling(path string) string { return path }
