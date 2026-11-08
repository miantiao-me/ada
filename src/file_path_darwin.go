package ada

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

func canonicalFileSpelling(path string) string {
	fd, err := unix.Open(path, unix.O_EVTONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return path
	}
	defer unix.Close(fd)

	var buf [unix.PathMax]byte
	var pin runtime.Pinner
	// FcntlInt receives the buffer address as an integer, outside the GC's view.
	pin.Pin(&buf[0])
	defer pin.Unpin()
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&buf[0])))); err != nil {
		return path
	}
	resolved := unix.ByteSliceToString(buf[:])
	if resolved == path {
		return path
	}
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return path
	}
	if info.Mode&unix.S_IFMT == unix.S_IFREG && info.Nlink > 1 {
		// F_GETPATH can return a different directory entry for a shared inode.
		return hardLinkSpelling(path, info)
	}
	return resolved
}

func hardLinkSpelling(path string, info unix.Stat_t) string {
	dir := canonicalFileSpelling(filepath.Dir(path))
	name := filepath.Base(path)
	spelling := filepath.Join(dir, name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return spelling
	}
	normalized := norm.NFC.String(name)
	var equivalent, folded string
	foldedCount := 0
	for _, entry := range entries {
		actual := entry.Name()
		if actual == name {
			return spelling
		}
		form := norm.NFC.String(actual)
		if !strings.EqualFold(form, normalized) {
			continue
		}
		candidate := filepath.Join(dir, actual)
		var other unix.Stat_t
		if err := unix.Lstat(candidate, &other); err != nil || other.Dev != info.Dev || other.Ino != info.Ino {
			continue
		}
		if form == normalized {
			equivalent = candidate
		} else {
			folded, foldedCount = candidate, foldedCount+1
		}
	}
	if equivalent != "" {
		return equivalent
	}
	if foldedCount == 1 {
		return folded
	}
	return spelling
}
