package ada

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func directoryEntryMode(path string, entry fs.DirEntry) (os.FileMode, error) {
	mode := entry.Type()
	if mode&os.ModeIrregular != 0 {
		// Windows directory enumeration can omit the tag for a reparse point.
		info, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		mode = info.Mode().Type()
	}
	return mode, nil
}

func canonicalFileRoots(cwd string, roots []string) []string {
	var paths []string
	for _, root := range roots {
		if path, err := ResolvePath(cwd, root); err == nil && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}

func fileWriteRisk(roots []string, path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".git" || part == ".ada" {
			return true
		}
	}
	return !slices.ContainsFunc(roots, func(root string) bool { return contained(root, path) })
}

func hardLinkNameKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// Updating an inode changes every hard link to it. Only preserve the links
// when every name can be accounted for within the available write roots.
func findHardLinks(ctx context.Context, path string, info os.FileInfo, roots []string, allowed func(string) bool) []string {
	if !slices.ContainsFunc(roots, func(root string) bool { return contained(root, path) }) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil
	}
	count, err := fileLinkCount(f, opened)
	f.Close()
	if err != nil || count < 2 {
		return nil
	}
	seen := map[string]bool{hardLinkNameKey(path): true}
	var aliases []string
	blocked := false
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(candidate string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			if err != nil || !entry.Type().IsRegular() || seen[hardLinkNameKey(candidate)] {
				return nil
			}
			// Read identity by path. Directory entries may have a different
			// file ID representation than open handles on Windows.
			other, err := os.Lstat(candidate)
			if err != nil || !os.SameFile(opened, other) {
				return nil
			}
			if !allowed(candidate) {
				blocked = true
				return filepath.SkipAll
			}
			seen[hardLinkNameKey(candidate)] = true
			aliases = append(aliases, candidate)
			if uint64(len(seen)) == count {
				return filepath.SkipAll
			}
			return nil
		})
		if blocked || ctx.Err() != nil {
			return nil
		}
		if uint64(len(seen)) == count {
			slices.Sort(aliases)
			return aliases
		}
	}
	return nil
}

func sameFileVersion(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() &&
		before.ModTime().Equal(after.ModTime()) && before.Mode() == after.Mode()
}

func replaceWorkspaceFile(path string, expected os.FileInfo, aliases []string, before, after []byte, loaded bool) error {
	flags := os.O_RDWR
	if loaded {
		flags = os.O_WRONLY
	}
	f, err := os.OpenFile(path, flags, 0)
	if len(aliases) == 0 && !loaded && errors.Is(err, os.ErrPermission) {
		flags = os.O_WRONLY
		f, err = os.OpenFile(path, flags, 0)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !sameFileVersion(expected, opened) {
		return errors.New("file changed before update")
	}
	// Replace the directory entry if updating the inode could affect an unapproved name
	// or if a write-only file cannot be backed up for an in-place update.
	count, err := fileLinkCount(f, opened)
	if len(aliases) == 0 && (err != nil || count != 1 || !loaded && flags == os.O_WRONLY) {
		if err := f.Close(); err != nil {
			return err
		}
		return atomicWrite(path, after, opened.Mode().Perm())
	}
	var backup io.Reader = bytes.NewReader(before)
	switch {
	case !loaded && opened.Size() <= maxFileSnapshot:
		// A writable file can be inside a directory that does not permit creating a backup.
		original := make([]byte, opened.Size())
		if _, err := io.ReadFull(f, original); err != nil {
			return err
		}
		backup = bytes.NewReader(original)
	case !loaded:
		tmp, err := os.CreateTemp("", "ada-overwrite-*")
		if err != nil {
			tmp, err = os.CreateTemp(filepath.Dir(path), ".ada-overwrite-*")
		}
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if _, err := io.Copy(tmp, f); err != nil {
			return err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		backup = tmp
	}
	for _, name := range append([]string{path}, aliases...) {
		resolved, err := ResolvePath("", name)
		other, statErr := os.Lstat(name)
		if err != nil || hardLinkNameKey(resolved) != hardLinkNameKey(name) || statErr != nil || !os.SameFile(opened, other) {
			return errors.New("hard links changed before update")
		}
	}
	current, err := f.Stat()
	if err != nil {
		return err
	}
	if !sameFileVersion(expected, current) {
		return errors.New("file changed before update")
	}
	count, err = fileLinkCount(f, current)
	if err != nil {
		return err
	}
	if count != uint64(len(aliases)+1) {
		return errors.New("hard links changed before update")
	}
	if err := writeInPlace(f, bytes.NewReader(after)); err != nil {
		if rollback := writeInPlace(f, backup); rollback != nil {
			return errors.Join(err, fmt.Errorf("restore before failed write: %w", rollback))
		}
		return err
	}
	return f.Close()
}

func writeInPlace(f *os.File, data io.Reader) error {
	size, err := io.Copy(io.NewOffsetWriter(f, 0), data)
	if err != nil {
		return err
	}
	return f.Truncate(size)
}
