package ada

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ResolveExistingPath resolves the links in the path of an existing file.
func ResolveExistingPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		return "", err
	}
	// Some mounted volumes can open the entry even when the name lookup fails.
	resolved, err = finalWindowsFilePath(path)
	if err != nil {
		return "", &os.PathError{Op: "resolve", Path: path, Err: err}
	}
	return resolved, nil
}

func finalWindowsFilePath(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	handle, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var initial [windows.MAX_PATH]uint16
	for buf := initial[:]; ; {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return windowsDOSPath(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n)
	}
}

func windowsDOSPath(path string) string {
	dos, extended := strings.CutPrefix(path, `\\?\`)
	if !extended {
		return path
	}
	if share, ok := strings.CutPrefix(dos, `UNC\`); ok {
		dos = `\\` + share
	}
	if !filepath.IsAbs(dos) {
		return path
	}
	for part := range strings.SplitSeq(dos[len(filepath.VolumeName(dos)):], `\`) {
		if part != "" && (!filepath.IsLocal(part) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ")) {
			return path
		}
	}
	return dos
}
