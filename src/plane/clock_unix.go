//go:build darwin || linux

package plane

import "golang.org/x/sys/unix"

func monotonicMilliseconds() (float64, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return 0, err
	}
	return float64(now.Sec)*1000 + float64(now.Nsec)/1e6, nil
}
