package cli

import (
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

func reopenTerminal(file *os.File) *os.File {
	var path [unix.PathMax]byte
	var pin runtime.Pinner
	// FcntlInt takes the buffer address as an integer.
	pin.Pin(&path[0])
	defer pin.Unpin()
	if _, err := unix.FcntlInt(file.Fd(), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&path[0])))); err != nil {
		return nil
	}
	tty, _ := os.OpenFile(unix.ByteSliceToString(path[:]), os.O_RDWR|unix.O_NOCTTY, 0)
	return tty
}
