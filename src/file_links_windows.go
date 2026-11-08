package ada

import (
	"os"

	"golang.org/x/sys/windows"
)

func fileLinkCount(f *os.File, _ os.FileInfo) (uint64, error) {
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	var statErr error
	if err := raw.Control(func(handle uintptr) {
		statErr = windows.GetFileInformationByHandle(windows.Handle(handle), &info)
	}); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), statErr
}
