//go:build darwin || linux

package ada

import (
	"os"
	"syscall"
)

func fileLinkCount(_ *os.File, info os.FileInfo) (uint64, error) {
	return uint64(info.Sys().(*syscall.Stat_t).Nlink), nil
}
