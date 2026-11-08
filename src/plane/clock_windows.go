package plane

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	performanceKernel  = windows.NewLazySystemDLL("kernel32.dll")
	performanceCounter = performanceKernel.NewProc("QueryPerformanceCounter")
	performanceFreq    = performanceKernel.NewProc("QueryPerformanceFrequency")
	performanceScale   = sync.OnceValues(func() (float64, error) {
		var frequency int64
		if result, _, err := performanceFreq.Call(uintptr(unsafe.Pointer(&frequency))); result == 0 {
			return 0, err
		}
		return float64(frequency) / 1000, nil
	})
)

func monotonicMilliseconds() (float64, error) {
	scale, err := performanceScale()
	if err != nil {
		return 0, err
	}
	var ticks int64
	if result, _, err := performanceCounter.Call(uintptr(unsafe.Pointer(&ticks))); result == 0 {
		return 0, err
	}
	return float64(ticks) / scale, nil
}
