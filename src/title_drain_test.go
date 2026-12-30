package ada

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestDrainTitlesWaitsForExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		work time.Duration
		want time.Duration
	}{
		{"completed", 100 * time.Millisecond, 100 * time.Millisecond},
		{"timed out", 5 * time.Second, 1550 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				k := Kernel{titleCtx: ctx, cancelTitles: cancel}
				start := time.Now()
				k.titleJobs.Go(func() {
					select {
					case <-time.After(tc.work):
					case <-k.titleCtx.Done():
						time.Sleep(50 * time.Millisecond) // Finish cleanup before the store closes.
					}
				})
				k.drainTitles()
				if elapsed := time.Since(start); elapsed != tc.want || ctx.Err() != context.Canceled {
					t.Fatalf("drained in %s, want %s with title context canceled (got %v)", elapsed, tc.want, ctx.Err())
				}
			})
		})
	}
}
