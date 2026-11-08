//go:build !darwin && !linux && !windows

package plane

import "time"

var clockStart = time.Now()

func monotonicMilliseconds() (float64, error) {
	return float64(time.Since(clockStart)) / float64(time.Millisecond), nil
}
