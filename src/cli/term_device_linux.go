package cli

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func reopenTerminal(file *os.File) *os.File {
	path := "/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10)
	tty, _ := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	return tty
}
